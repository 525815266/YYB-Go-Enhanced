package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"yyb_go/internal/eventlog"
	"yyb_go/internal/protocol"
	"yyb_go/internal/store"
)

const offlineNotifyTimeout = 20 * time.Second
const protocolWarning = "protocol_warning"
const renewalFailingStatus = "renewal_failing"

// pushTarget is one notification channel. Token is a secret: it never reaches
// logs, events, error messages or API responses.
type pushTarget struct {
	Channel string
	Token   string
	Topic   string
}

type noticeKind string

const (
	noticeOffline  noticeKind = "offline"
	noticeProtocol noticeKind = "protocol"
	noticeRenewal  noticeKind = "renewal"
)

type noticeKey struct {
	accountID int64
	kind      noticeKind
}

type noticeDelivery struct {
	scannedAt int64
	sending   bool
	delivered map[[32]byte]bool
}

type offlineNotifier struct {
	send func(context.Context, pushTarget, string, string) error

	mu       sync.Mutex
	notified map[noticeKey]*noticeDelivery
	inflight sync.WaitGroup
}

func newOfflineNotifier(timeout time.Duration) *offlineNotifier {
	client := &http.Client{Timeout: timeout}
	return &offlineNotifier{
		send: func(ctx context.Context, t pushTarget, title, content string) error {
			return postPush(ctx, client, t, title, content)
		},
		notified: map[noticeKey]*noticeDelivery{},
	}
}

// Only one worker owns a delivery's target set. A replacement scan gets
// independent state even if the previous sender is still finishing.
func (n *offlineNotifier) claim(key noticeKey, scannedAt int64) *noticeDelivery {
	n.mu.Lock()
	defer n.mu.Unlock()
	d := n.notified[key]
	if d != nil && (d.scannedAt > scannedAt || d.scannedAt == scannedAt && d.sending) {
		return nil
	}
	if d == nil || d.scannedAt != scannedAt {
		d = &noticeDelivery{scannedAt: scannedAt, delivered: make(map[[32]byte]bool)}
		n.notified[key] = d
	}
	d.sending = true
	return d
}

func (n *offlineNotifier) forget(accountID int64) {
	n.forgetKinds(accountID, noticeOffline, noticeProtocol, noticeRenewal)
}

// Recovery of one signal must not re-arm unrelated notices. A zero account
// ID is used only when resetting the global circuit policy.
func (n *offlineNotifier) forgetKinds(accountID int64, kinds ...noticeKind) {
	if n == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, kind := range kinds {
		if accountID != 0 {
			delete(n.notified, noticeKey{accountID, kind})
			continue
		}
		for key := range n.notified {
			if key.kind == kind {
				delete(n.notified, key)
			}
		}
	}
}

func (n *offlineNotifier) wait() {
	if n != nil {
		n.inflight.Wait()
	}
}

// The session circuit warning and a confirmed offline transition are separate
// notices. Only successful deliveries count, independently for each target.
func (a *App) notifyOffline(acc *store.WechatAccount, status string, cause error) {
	if a.notifier == nil || acc == nil {
		return
	}
	scannedAt := protocol.CredentialsFromMap(acc.Credentials).RefreshTokenObservedAt
	kind := noticeOffline
	if status == protocolWarning {
		kind = noticeProtocol
	} else if status == renewalFailingStatus {
		kind = noticeRenewal
	}
	key := noticeKey{acc.ID, kind}
	delivery := a.notifier.claim(key, scannedAt)
	if delivery == nil {
		return
	}
	snapshot := *acc
	rejections := eventRejections(cause)
	at := time.Now()
	a.notifier.inflight.Add(1)
	go func() {
		defer a.notifier.inflight.Done()
		defer func() {
			a.notifier.mu.Lock()
			delivery.sending = false
			a.notifier.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), offlineNotifyTimeout)
		defer cancel()
		targets := a.offlineTargets(ctx, &snapshot)
		if len(targets) == 0 {
			return
		}
		title, content := offlineMessage(&snapshot, status, rejections, at)
		fields := eventlog.ForAccount(&snapshot)
		sent, failed := "account.notified", "account.notify_failed"
		switch key.kind {
		case noticeProtocol:
			sent, failed = "protocol.notified", "protocol.notify_failed"
		case noticeRenewal:
			sent, failed = "renewal.notified", "renewal.notify_failed"
		}
		for _, target := range targets {
			// Track distinct destinations without retaining tokens in the map.
			encoded, _ := json.Marshal(target)
			id := sha256.Sum256(encoded)
			if delivery.delivered[id] {
				continue
			}
			var lastErr error
			for attempt := 0; attempt < 2; attempt++ {
				if attempt > 0 {
					select {
					case <-ctx.Done():
						return
					case <-time.After(250 * time.Millisecond):
					}
				}
				a.notifier.mu.Lock()
				current := a.notifier.notified[key] == delivery
				a.notifier.mu.Unlock()
				if !current || ctx.Err() != nil {
					return
				}
				sendCtx, done := context.WithTimeout(ctx, offlineNotifyTimeout/time.Duration(2*len(targets)))
				err := a.notifier.send(sendCtx, target, title, content)
				done()
				if err == nil {
					delivery.delivered[id] = true
					a.events.Emit(sent, fields)
					break
				}
				lastErr = err
			}
			if !delivery.delivered[id] {
				a.events.Emit(failed, fields)
				log.Printf("notify: account id=%d channel=%s notice failed: %v", snapshot.ID, target.Channel, lastErr)
			}
		}
	}()
}

func (a *App) offlineTargets(ctx context.Context, acc *store.WechatAccount) []pushTarget {
	var targets []pushTarget
	if a.cfg.NotifyChannel != "" {
		targets = append(targets, pushTarget{Channel: a.cfg.NotifyChannel, Token: a.cfg.NotifyToken, Topic: a.cfg.NotifyTopic})
	}
	if a.cfg.DisableAccountPushNotify || a.qinglong == nil || !a.qinglong.configured() {
		return targets
	}
	target, err := a.accountPushTarget(ctx, acc.ID)
	if err != nil {
		log.Printf("notify: account id=%d push setting unavailable: %v", acc.ID, err)
		return targets
	}
	for _, existing := range targets {
		if existing == target {
			return targets
		}
	}
	if target.Channel != "" {
		targets = append(targets, target)
	}
	return targets
}

// accountPushTarget resolves the push channel configured for the account's
// scripts. The secret stays in the panel environment and is read on demand.
func (a *App) accountPushTarget(ctx context.Context, accountID int64) (pushTarget, error) {
	setting, err := a.db.AccountPushSettingOrDefault(ctx, accountID)
	if err != nil || setting.TokenEnvName == "" || !validPushChannel(setting.Channel) {
		return pushTarget{}, err
	}
	token, err := a.namedEnvValue(ctx, setting.TokenEnvName)
	if err != nil || token == "" {
		return pushTarget{}, err
	}
	target := pushTarget{Channel: setting.Channel, Token: token}
	if setting.TopicEnvName != "" {
		if target.Topic, err = a.namedEnvValue(ctx, setting.TopicEnvName); err != nil {
			return pushTarget{}, err
		}
	}
	return target, nil
}

func validPushChannel(channel string) bool {
	return channel == "serverchan" || channel == "pushplus" || channel == "qywx" || channel == "webhook"
}

func validateWebhookURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, " \t\r\n") {
		return nil, errors.New("invalid webhook url")
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, errors.New("invalid webhook url")
	}
	return u, nil
}

func offlineMessage(acc *store.WechatAccount, status string, rejections []eventlog.Rejection, at time.Time) (string, string) {
	name := "#" + strconv.FormatInt(acc.ID, 10)
	for _, label := range []*string{acc.Remark, acc.Nickname} {
		if label != nil && strings.TrimSpace(*label) != "" {
			name += " " + strings.TrimSpace(*label)
			break
		}
	}
	channel := "应用宝"
	switch acc.Credentials["provider"] {
	case "pcmgr":
		channel = "电脑管家"
	case "gameassist":
		channel = "手游助手"
	case "qbbrowser":
		channel = "QQ浏览器"
	case "ldplayer":
		channel = "雷电"
	}
	state := "授权已失效，需要重新扫码"
	if status == store.StatusSessionOnly {
		state = "授权被拒，仅剩缓存会话（需补授权），请尽快重新扫码"
	} else if status == protocolWarning {
		state = "小程序取码连续被拒，已暂停请求。尚不能判定授权失效。"
	} else if status == renewalFailingStatus {
		state = "后台凭据续期连续失败超过 30 分钟。尚不能判定授权失效，请检查网络与代理，并在控制台确认取码是否正常。"
	}
	lines := []string{"账号：" + name, "渠道：" + channel, "状态：" + state, "时间：" + at.Format("2006-01-02 15:04:05")}
	if len(rejections) > 0 {
		parts := make([]string, 0, len(rejections))
		for _, r := range rejections {
			part := fmt.Sprintf("%s %d", r.Stage, r.Code)
			if r.WeChatCode != 0 {
				part += fmt.Sprintf(" / 微信 %d", r.WeChatCode)
			}
			parts = append(parts, part)
		}
		lines = append(lines, "诊断："+strings.Join(parts, "；"))
	}
	if status == protocolWarning {
		lines = append(lines, "请等待冷却结束，以后续正常取码结果确认是否恢复。")
		return "YYB Go 小程序协议异常", strings.Join(lines, "\n")
	}
	if status == renewalFailingStatus {
		lines = append(lines, "若持续失败或取码也开始失败，请打开控制台重新扫码。")
		return "YYB Go 后台续期异常", strings.Join(lines, "\n")
	}
	lines = append(lines, "请打开 YYB Go 控制台重新扫码。")
	return "YYB Go 账号需要重新扫码", strings.Join(lines, "\n")
}

// Server酱³ SendKeys embed the user number used by their push host.
var serverChanV3Key = regexp.MustCompile(`^sctp(\d+)t`)

func newPushRequest(ctx context.Context, target pushTarget, title, content string) (*http.Request, error) {
	switch target.Channel {
	case "serverchan":
		endpoint := "https://sctapi.ftqq.com/" + url.PathEscape(target.Token) + ".send"
		if m := serverChanV3Key.FindStringSubmatch(target.Token); m != nil {
			endpoint = "https://" + m[1] + ".push.ft07.com/send/" + url.PathEscape(target.Token) + ".send"
		}
		// desp is Markdown: a single newline would join the lines.
		form := url.Values{"title": {title}, "desp": {strings.ReplaceAll(content, "\n", "\n\n")}}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
		if err == nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		return req, err
	case "pushplus":
		body := map[string]any{"token": target.Token, "title": title, "content": content, "template": "txt"}
		if target.Topic != "" {
			body["topic"] = target.Topic
		}
		return jsonPushRequest(ctx, "https://www.pushplus.plus/send", body)
	case "qywx":
		body := map[string]any{"msgtype": "text", "text": map[string]string{"content": title + "\n\n" + content}}
		return jsonPushRequest(ctx, "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key="+url.QueryEscape(target.Token), body)
	case "webhook":
		u, err := validateWebhookURL(target.Token)
		if err != nil {
			return nil, err
		}
		body := map[string]any{"title": title, "content": content, "text": title + "\n\n" + content}
		return jsonPushRequest(ctx, u.String(), body)
	}
	return nil, errors.New("unsupported notify channel")
}

func jsonPushRequest(ctx context.Context, endpoint string, body map[string]any) (*http.Request, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err == nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, err
}

type pushResponse struct {
	Code    *int `json:"code"`
	Errno   *int `json:"errno"`
	ErrCode *int `json:"errcode"`
}

func pushAccepted(channel string, r pushResponse) bool {
	switch channel {
	case "serverchan":
		return r.Code != nil && *r.Code == 0 || r.Errno != nil && *r.Errno == 0
	case "pushplus":
		return r.Code != nil && *r.Code == 200
	case "qywx":
		return r.ErrCode != nil && *r.ErrCode == 0
	case "webhook":
		if r.ErrCode != nil && *r.ErrCode != 0 {
			return false
		}
		if r.Errno != nil && *r.Errno != 0 {
			return false
		}
		if r.Code != nil && *r.Code != 0 && *r.Code != 200 {
			return false
		}
		return true
	}
	return false
}

func postPush(ctx context.Context, client *http.Client, target pushTarget, title, content string) error {
	req, err := newPushRequest(ctx, target, title, content)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		// url.Error embeds the request URL, which carries the Server酱,
		// 企业微信 or Webhook secrets. Strip any nested url.Error wrappers
		// and keep only the underlying transport cause.
		var urlErr *url.Error
		for errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return fmt.Errorf("send: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if target.Channel == "webhook" {
		if len(bytes.TrimSpace(raw)) == 0 {
			return nil
		}
		var parsed pushResponse
		if json.Unmarshal(raw, &parsed) == nil && !pushAccepted(target.Channel, parsed) {
			return errors.New("channel rejected the notice")
		}
		return nil
	}
	var parsed pushResponse
	if json.Unmarshal(raw, &parsed) != nil || !pushAccepted(target.Channel, parsed) {
		// Response bodies are not echoed; they may repeat request fields.
		return errors.New("channel rejected the notice")
	}
	return nil
}
