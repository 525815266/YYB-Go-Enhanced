package qr

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	DefaultAppstorePingInterval = 300 * time.Second
	DefaultAppstorePingTimeout  = 15 * time.Second
	MinAppstorePingInterval     = 10 * time.Second
	MaxAppstorePingInterval     = 300 * time.Second
	MinAppstorePingTimeout      = 3 * time.Second
	MaxAppstorePingTimeout      = 120 * time.Second
	appstoreHandshakeTimeout    = 10 * time.Second
	appstoreMaxSubscriptions    = 64
)

var (
	appstoreTimingMu     sync.RWMutex
	appstorePingInterval = DefaultAppstorePingInterval
	appstorePingTimeout  = DefaultAppstorePingTimeout
	appstoreTimingCh     = make(chan struct{})
)

// ConfigureAppstoreSubscription 设置订阅连接的心跳间隔与 Pong 等待超时。
// 非正数回落到默认值，越界值夹到 [Min, Max]；返回实际生效的值并通知活跃订阅切换周期。
func ConfigureAppstoreSubscription(interval, timeout time.Duration) (time.Duration, time.Duration) {
	switch {
	case interval <= 0:
		interval = DefaultAppstorePingInterval
	case interval < MinAppstorePingInterval:
		interval = MinAppstorePingInterval
	case interval > MaxAppstorePingInterval:
		interval = MaxAppstorePingInterval
	}
	switch {
	case timeout <= 0:
		timeout = DefaultAppstorePingTimeout
	case timeout < MinAppstorePingTimeout:
		timeout = MinAppstorePingTimeout
	case timeout > MaxAppstorePingTimeout:
		timeout = MaxAppstorePingTimeout
	}
	appstoreTimingMu.Lock()
	changed := appstorePingInterval != interval || appstorePingTimeout != timeout
	appstorePingInterval = interval
	appstorePingTimeout = timeout
	if changed {
		close(appstoreTimingCh)
		appstoreTimingCh = make(chan struct{})
	}
	appstoreTimingMu.Unlock()
	return interval, timeout
}

func appstoreTiming() (time.Duration, time.Duration) {
	appstoreTimingMu.RLock()
	defer appstoreTimingMu.RUnlock()
	return appstorePingInterval, appstorePingTimeout
}

func appstoreTimingSnapshot() (time.Duration, time.Duration, <-chan struct{}) {
	appstoreTimingMu.RLock()
	defer appstoreTimingMu.RUnlock()
	return appstorePingInterval, appstorePingTimeout, appstoreTimingCh
}

const (
	subscribeChannelAppstore = "pcyyb"
	subscribeChannelSyzs     = "syzs"
)

func subscribeChannelForProduct(product string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(product)) {
	case "", "appstore":
		return subscribeChannelAppstore, true
	case "gameassist":
		return subscribeChannelSyzs, true
	default:
		return "", false
	}
}

// registerAppstoreGUID 为 guid 建立（或复用）常驻订阅连接，并等待首次心跳完成。
func registerAppstoreGUID(ctx context.Context, guid, qimei string, opts appstoreDialOptions) error {
	return appstoreSubscriptions.ensure(ctx, subscribeChannelAppstore, guid, qimei, opts)
}

// registerSyzsGUID 为手游助手 guid 建立（或复用）常驻订阅连接。
func registerSyzsGUID(ctx context.Context, guid, qimei string, opts appstoreDialOptions) error {
	return appstoreSubscriptions.ensure(ctx, subscribeChannelSyzs, guid, qimei, opts)
}

// EnsureAccountDeviceSubscription 为已有账号预热或刷新对应设备订阅连接。
func EnsureAccountDeviceSubscription(ctx context.Context, product, guid, qimei, proxyValue string, fallbackDirect bool) error {
	channel, ok := subscribeChannelForProduct(product)
	if !ok {
		return nil
	}
	normalized, err := normalizeAppstoreGUID(guid)
	if err != nil {
		return err
	}
	opts := appstoreDialOptions{
		ProxyValue:     strings.TrimSpace(proxyValue),
		FallbackDirect: fallbackDirect,
		Timeout:        appstoreRegisterTimeout,
	}
	return appstoreSubscriptions.ensure(ctx, channel, normalized, normalizeAppstoreQimei36(qimei), opts)
}

// DesiredDeviceSubscription 描述对账周期内某个应保持在线的设备订阅。
type DesiredDeviceSubscription struct {
	Product        string
	GUID           string
	Qimei36        string
	ProxyValue     string
	FallbackDirect bool
}

// DeviceSubscriptionKey 返回订阅注册表使用的渠道+设备 key。
func DeviceSubscriptionKey(product, guid string) (string, bool) {
	channel, ok := subscribeChannelForProduct(product)
	if !ok {
		return "", false
	}
	normalized, err := normalizeAppstoreGUID(guid)
	if err != nil {
		return "", false
	}
	return channel + ":" + normalized, true
}

// ReconcileDeviceSubscriptions 将内存中的订阅集合收敛至 desired 与 keepKeys 的并集：
// - desired 中缺失或配置变更的条目会在后台启动/重建，且初次连接失败不会销毁对象（保持退避自愈）；
// - keepKeys 保留尚未落库的在途扫码/快捷登录会话订阅；
// - 不在两者之内的孤儿订阅会被停止并移除。
func ReconcileDeviceSubscriptions(desired []DesiredDeviceSubscription, keepKeys map[string]struct{}) {
	validKeys := make(map[string]struct{}, len(desired)+len(keepKeys))
	for k := range keepKeys {
		validKeys[k] = struct{}{}
	}
	for _, item := range desired {
		channel, ok := subscribeChannelForProduct(item.Product)
		if !ok {
			continue
		}
		normalized, err := normalizeAppstoreGUID(item.GUID)
		if err != nil {
			continue
		}
		key := channel + ":" + normalized
		validKeys[key] = struct{}{}
		opts := appstoreDialOptions{
			ProxyValue:     strings.TrimSpace(item.ProxyValue),
			FallbackDirect: item.FallbackDirect,
			Timeout:        appstoreRegisterTimeout,
		}
		appstoreSubscriptions.acquire(key, channel, normalized, normalizeAppstoreQimei36(item.Qimei36), opts)
	}
	appstoreSubscriptions.mu.Lock()
	var stale []*appstoreSubscription
	for k, s := range appstoreSubscriptions.subs {
		if _, keep := validKeys[k]; !keep {
			delete(appstoreSubscriptions.subs, k)
			stale = append(stale, s)
		}
	}
	appstoreSubscriptions.mu.Unlock()
	for _, s := range stale {
		s.stop()
	}
}

// StopDeviceSubscription 停止并移除指定设备标识对应的订阅守护连接。
func StopDeviceSubscription(product, guid string) {
	channel, ok := subscribeChannelForProduct(product)
	if !ok {
		return
	}
	normalized, err := normalizeAppstoreGUID(guid)
	if err != nil {
		return
	}
	appstoreSubscriptions.remove(channel + ":" + normalized)
}

// StopAllDeviceSubscriptions 关闭全部活跃的订阅守护连接。
func StopAllDeviceSubscriptions() {
	stopAllAppstoreSubscriptions()
}

// SubscriptionStatus 描述单条设备订阅连接的实时心跳状态。
type SubscriptionStatus struct {
	Channel         string
	Connected       bool
	IntervalSeconds int64
	LastPingAt      int64
	NextPingAt      int64
}

// LookupDeviceSubscription 查询指定渠道与设备 guid 当前的订阅心跳状态。
func LookupDeviceSubscription(product, guid string) *SubscriptionStatus {
	channel, ok := subscribeChannelForProduct(product)
	if !ok {
		return nil
	}
	interval, _ := appstoreTiming()
	normalized, err := normalizeAppstoreGUID(guid)
	if err != nil {
		return &SubscriptionStatus{
			Channel:         channel,
			IntervalSeconds: int64(interval / time.Second),
		}
	}
	key := channel + ":" + normalized
	appstoreSubscriptions.mu.Lock()
	sub := appstoreSubscriptions.subs[key]
	appstoreSubscriptions.mu.Unlock()
	if sub == nil {
		return &SubscriptionStatus{
			Channel:         channel,
			IntervalSeconds: int64(interval / time.Second),
		}
	}
	return sub.statusSnapshot(interval)
}

// SubscriptionSummary 汇报当前活跃订阅数、已就绪数及生效心跳参数。
func SubscriptionSummary() (active, connected int, interval, timeout time.Duration) {
	interval, timeout = appstoreTiming()
	appstoreSubscriptions.mu.Lock()
	subs := make([]*appstoreSubscription, 0, len(appstoreSubscriptions.subs))
	for _, s := range appstoreSubscriptions.subs {
		subs = append(subs, s)
	}
	appstoreSubscriptions.mu.Unlock()
	active = len(subs)
	for _, s := range subs {
		if s.isConnected() {
			connected++
		}
	}
	return active, connected, interval, timeout
}

func subscribeURLForChannel(channel string) string {
	if channel == subscribeChannelSyzs {
		if syzsSubscribeURLVar != "" {
			return syzsSubscribeURLVar
		}
		return syzsSubscribeURL
	}
	if appstoreSubscribeURLVar != "" {
		return appstoreSubscribeURLVar
	}
	return appstoreSubscribeURL
}

func subscriptionChannelLabel(channel string) string {
	if channel == subscribeChannelSyzs {
		return "手游助手"
	}
	return "应用宝"
}

type appstoreSubscriptionRegistry struct {
	mu   sync.Mutex
	subs map[string]*appstoreSubscription
}

var appstoreSubscriptions = &appstoreSubscriptionRegistry{subs: make(map[string]*appstoreSubscription)}

func (r *appstoreSubscriptionRegistry) ensure(ctx context.Context, channel, guid, qimei string, opts appstoreDialOptions) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.Timeout <= 0 {
		opts.Timeout = appstoreRegisterTimeout
	}
	key := channel + ":" + guid
	sub, created := r.acquire(key, channel, guid, qimei, opts)

	waitCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()
	if err := sub.waitReady(waitCtx); err != nil {
		if created {
			r.discard(key, sub)
		}
		return err
	}
	return nil
}

func (r *appstoreSubscriptionRegistry) acquire(key, channel, guid, qimei string, opts appstoreDialOptions) (*appstoreSubscription, bool) {
	r.mu.Lock()
	if sub, ok := r.subs[key]; ok {
		needReplace := sub.needsReplacement(qimei, opts)
		if !needReplace {
			sub.touch()
			r.mu.Unlock()
			return sub, false
		}
		delete(r.subs, key)
		r.mu.Unlock()
		sub.stop()
		r.mu.Lock()
		// 并发下若已有其他协程新建同 key，直接复用。
		if raceSub, exists := r.subs[key]; exists {
			raceSub.touch()
			r.mu.Unlock()
			return raceSub, false
		}
	}
	var evicted []*appstoreSubscription
	for len(r.subs) >= appstoreMaxSubscriptions {
		var (
			victimKey string
			victim    *appstoreSubscription
			victimLRU time.Time
			victimCon bool
		)
		for k, s := range r.subs {
			lu, con := s.evictionMeta()
			// 优先淘汰未连接项；同一连接态按 lastUsedAt 最早（LRU）淘汰。
			if victim == nil || (!con && victimCon) || (con == victimCon && lu.Before(victimLRU)) {
				victimKey, victim, victimLRU, victimCon = k, s, lu, con
			}
		}
		if victim == nil {
			break
		}
		delete(r.subs, victimKey)
		evicted = append(evicted, victim)
	}
	now := time.Now()
	runCtx, cancel := context.WithCancel(context.Background())
	sub := &appstoreSubscription{
		channel:    channel,
		guid:       guid,
		qimei:      qimei,
		cookieSig:  appstoreSubscriptionCookieSig(channel, guid, qimei),
		opts:       opts,
		ctx:        runCtx,
		cancel:     cancel,
		createdAt:  now,
		lastUsedAt: now,
		readyCh:    make(chan struct{}),
		done:       make(chan struct{}),
	}
	r.subs[key] = sub
	r.mu.Unlock()

	for _, old := range evicted {
		old.stop()
	}
	go sub.run()
	return sub, true
}

func (r *appstoreSubscriptionRegistry) discard(key string, sub *appstoreSubscription) {
	r.mu.Lock()
	if r.subs[key] == sub {
		delete(r.subs, key)
	}
	r.mu.Unlock()
	sub.stop()
}

func (r *appstoreSubscriptionRegistry) remove(key string) {
	r.mu.Lock()
	sub := r.subs[key]
	if sub != nil {
		delete(r.subs, key)
	}
	r.mu.Unlock()
	if sub != nil {
		sub.stop()
	}
}

func stopAllAppstoreSubscriptions() {
	appstoreSubscriptions.mu.Lock()
	subs := make([]*appstoreSubscription, 0, len(appstoreSubscriptions.subs))
	for k, s := range appstoreSubscriptions.subs {
		delete(appstoreSubscriptions.subs, k)
		subs = append(subs, s)
	}
	appstoreSubscriptions.mu.Unlock()
	for _, s := range subs {
		s.stop()
	}
}

type appstoreSubscription struct {
	channel   string
	guid      string
	qimei     string
	cookieSig string
	opts      appstoreDialOptions
	ctx       context.Context
	cancel    context.CancelFunc
	createdAt time.Time
	done      chan struct{}

	writeMu sync.Mutex

	mu         sync.Mutex
	connected  bool
	conn       net.Conn
	readyCh    chan struct{}
	lastUsedAt time.Time
	lastPingAt time.Time
	nextPingAt time.Time
	interval   time.Duration
	lastErr    string
}

func appstoreSubscriptionCookieSig(channel, guid, qimei string) string {
	if channel == subscribeChannelSyzs {
		return "guid=" + guid + ";qimei36=" + qimei
	}
	cookies := appstoreDeviceCookies(guid, qimei)
	parts := make([]string, 0, len(cookies))
	for _, c := range cookies {
		parts = append(parts, c.Name+"="+c.Value)
	}
	return strings.Join(parts, ";")
}

func (s *appstoreSubscription) needsReplacement(qimei string, opts appstoreDialOptions) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.opts.ProxyValue != opts.ProxyValue || s.opts.FallbackDirect != opts.FallbackDirect {
		return true
	}
	effectiveQimei := qimei
	if effectiveQimei == "" {
		effectiveQimei = s.qimei
	}
	if qimei != "" && s.qimei != qimei {
		return true
	}
	if s.cookieSig != appstoreSubscriptionCookieSig(s.channel, s.guid, effectiveQimei) {
		return true
	}
	return false
}

func (s *appstoreSubscription) touch() {
	s.mu.Lock()
	s.lastUsedAt = time.Now()
	s.mu.Unlock()
}

func (s *appstoreSubscription) evictionMeta() (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastUsedAt, s.connected
}

func (s *appstoreSubscription) isConnected() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.connected
}

func (s *appstoreSubscription) getLastErr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastErr
}

func (s *appstoreSubscription) recordErr(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	s.lastErr = err.Error()
	s.mu.Unlock()
}

func (s *appstoreSubscription) recordPing(now time.Time, interval time.Duration) {
	s.mu.Lock()
	s.lastPingAt = now
	s.nextPingAt = now.Add(interval)
	s.interval = interval
	s.lastErr = ""
	s.mu.Unlock()
}

func (s *appstoreSubscription) statusSnapshot(fallbackInterval time.Duration) *SubscriptionStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	iv := s.interval
	if iv <= 0 {
		iv = fallbackInterval
	}
	out := &SubscriptionStatus{
		Channel:         s.channel,
		Connected:       s.connected,
		IntervalSeconds: int64(iv / time.Second),
	}
	if !s.lastPingAt.IsZero() {
		out.LastPingAt = s.lastPingAt.Unix()
	}
	if s.connected && !s.nextPingAt.IsZero() {
		out.NextPingAt = s.nextPingAt.Unix()
	}
	return out
}

func (s *appstoreSubscription) stop() {
	s.cancel()
	s.mu.Lock()
	if c := s.conn; c != nil {
		_ = c.Close()
	}
	s.mu.Unlock()
}

func (s *appstoreSubscription) waitReady(ctx context.Context) error {
	for {
		s.mu.Lock()
		if s.connected {
			s.mu.Unlock()
			return nil
		}
		ch := s.readyCh
		if ch == nil {
			ch = make(chan struct{})
			s.readyCh = ch
		}
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			if detail := s.getLastErr(); detail != "" {
				return fmt.Errorf("登记%s设备 guid 失败: %w（%s）", subscriptionChannelLabel(s.channel), ctx.Err(), detail)
			}
			return fmt.Errorf("登记%s设备 guid 失败: %w", subscriptionChannelLabel(s.channel), ctx.Err())
		case <-s.done:
			if detail := s.getLastErr(); detail != "" {
				return fmt.Errorf("登记%s设备 guid 失败: %s", subscriptionChannelLabel(s.channel), detail)
			}
			return fmt.Errorf("登记%s设备 guid 失败: 订阅连接已停止", subscriptionChannelLabel(s.channel))
		case <-ch:
		}
	}
}

func (s *appstoreSubscription) markConnected(conn net.Conn) {
	s.mu.Lock()
	s.connected = true
	s.conn = conn
	if s.readyCh != nil {
		close(s.readyCh)
		s.readyCh = nil
	}
	s.mu.Unlock()
}

func (s *appstoreSubscription) clearConnected(conn net.Conn) {
	s.mu.Lock()
	if s.conn == conn || conn == nil {
		s.connected = false
		s.conn = nil
	}
	if s.readyCh == nil {
		s.readyCh = make(chan struct{})
	}
	s.mu.Unlock()
}

func (s *appstoreSubscription) run() {
	defer close(s.done)
	backoff := time.Second
	for {
		if s.ctx.Err() != nil {
			return
		}
		connected := s.session()
		s.clearConnected(nil)
		if s.ctx.Err() != nil {
			return
		}
		if connected {
			backoff = time.Second
		}
		select {
		case <-time.After(backoff):
		case <-s.ctx.Done():
			return
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

func (s *appstoreSubscription) session() (connected bool) {
	u, err := url.Parse(subscribeURLForChannel(s.channel))
	if err != nil {
		s.recordErr(err)
		return false
	}
	conn, err := dialAppstoreSubscribe(s.ctx, u, s.opts)
	if err != nil {
		s.recordErr(err)
		return false
	}
	_ = conn.SetDeadline(time.Time{})

	// wss 握手携带与回调一致的设备身份：guid 每账号独立；
	// 配置了真实设备 qimei36 时同时携带配套灯塔 Cookie 与 yybClient-id。
	handshakeCookies := appstoreDeviceCookies(s.guid, s.qimei)
	if s.channel == subscribeChannelSyzs {
		handshakeCookies = []appstoreDeviceCookie{
			{Name: "guid", Value: s.guid},
			{Name: "qimei36", Value: s.qimei},
		}
	}
	br, err := wsHandshake(conn, u, appstoreHandshakeTimeout, handshakeCookies)
	if err != nil {
		_ = conn.Close()
		s.recordErr(err)
		return false
	}

	pongCh := make(chan struct{}, 1)
	readErrCh := make(chan error, 1)
	ackCh := make(chan string, 4)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			opcode, payload, rerr := wsReadFrame(br)
			if rerr != nil {
				select {
				case readErrCh <- rerr:
				default:
				}
				return
			}
			switch opcode {
			case wsOpcodePong:
				select {
				case pongCh <- struct{}{}:
				default:
				}
			case wsOpcodePing:
				_, writeTimeout := appstoreTiming()
				s.writeMu.Lock()
				_ = wsSendFrame(conn, wsOpcodePong, string(payload), writeTimeout)
				s.writeMu.Unlock()
			case wsOpcodeText:
				// 服务端对登记消息（type=1）回 ack {"Ret":0,"Msg":"ok"}，
				// 并可能下发其他文本推送；统一投递给登记/心跳流程消费。
				select {
				case ackCh <- string(payload):
				default:
				}
			case wsOpcodeClose:
				cerr := fmt.Errorf("subscribe 连接被关闭")
				if len(payload) >= 2 {
					cerr = fmt.Errorf("subscribe 连接被关闭: code=%d", int(binary.BigEndian.Uint16(payload[:2])))
				}
				select {
				case readErrCh <- cerr:
				default:
				}
				return
			}
		}
	}()

	defer func() {
		s.clearConnected(conn)
		_ = conn.Close()
		<-readerDone
	}()

	interval, pongTimeout, timingCh := appstoreTimingSnapshot()
	// 连接建立后先发送设备登记消息，完成登记后再进入周期心跳。
	if err := s.registerConnection(conn, ackCh, readErrCh, pongTimeout); err != nil {
		s.recordErr(err)
		return false
	}
	if err := s.sendPingAndWait(conn, interval, pongTimeout, pongCh, readErrCh); err != nil {
		s.recordErr(err)
		return false
	}
	s.markConnected(conn)
	connected = true

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return connected
		case rerr := <-readErrCh:
			s.recordErr(rerr)
			return connected
		case <-timingCh:
			newInterval, newTimeout, nextCh := appstoreTimingSnapshot()
			interval, pongTimeout, timingCh = newInterval, newTimeout, nextCh
			ticker.Reset(interval)
			s.mu.Lock()
			if s.connected && !s.lastPingAt.IsZero() {
				s.interval = interval
				s.nextPingAt = s.lastPingAt.Add(interval)
			}
			s.mu.Unlock()
		case <-ticker.C:
			if err := s.sendPingAndWait(conn, interval, pongTimeout, pongCh, readErrCh); err != nil {
				s.recordErr(err)
				return connected
			}
		}
	}
}

// registerConnection 在新连接上发送 type=1 登记消息并等待服务端确认。
// qimei36 为空时不携带该字段。
func (s *appstoreSubscription) registerConnection(conn net.Conn, ackCh <-chan string, readErrCh <-chan error, timeout time.Duration) error {
	payload := map[string]any{"guid": s.guid, "type": 1}
	if s.qimei != "" {
		payload["qimei36"] = s.qimei
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	err = wsSendFrame(conn, wsOpcodeText, string(body), timeout)
	s.writeMu.Unlock()
	if err != nil {
		log.Printf("yyb-subscribe: guid=%s 登记消息发送失败: %v", shortGUID(s.guid), err)
		return err
	}
	log.Printf("yyb-subscribe: guid=%s 已发送 type=1 登记消息（qimei36=%s），等待 ack", shortGUID(s.guid), shortID(s.qimei))
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case ack := <-ackCh:
			var reply struct {
				Ret int    `json:"Ret"`
				Msg string `json:"Msg"`
			}
			if jerr := json.Unmarshal([]byte(ack), &reply); jerr != nil {
				// 非登记 ack 的服务端推送，继续等待。
				timer.Reset(timeout)
				continue
			}
			if reply.Ret != 0 {
				log.Printf("yyb-subscribe: guid=%s 登记被拒绝: Ret=%d Msg=%q", shortGUID(s.guid), reply.Ret, reply.Msg)
				return fmt.Errorf("设备登记被拒绝: Ret=%d Msg=%q", reply.Ret, reply.Msg)
			}
			log.Printf("yyb-subscribe: guid=%s 登记成功: Ret=%d Msg=%q", shortGUID(s.guid), reply.Ret, reply.Msg)
			return nil
		case rerr := <-readErrCh:
			return fmt.Errorf("等待设备登记 ack 失败: %w", rerr)
		case <-timer.C:
			// 未收到显式 ack：连接仍在线即保留（部分网关版本不回 ack），
			// 在线保活由后续心跳维持。
			log.Printf("yyb-subscribe: guid=%s 登记 ack 超时（保持连接在线）", shortGUID(s.guid))
			return nil
		case <-s.ctx.Done():
			return s.ctx.Err()
		}
	}
}

func (s *appstoreSubscription) sendPingAndWait(conn net.Conn, interval, pongTimeout time.Duration, pongCh <-chan struct{}, readErrCh <-chan error) error {
	// 清空可能滞留的旧 Pong 信号，确保等待的是本轮心跳应答。
	for {
		select {
		case <-pongCh:
		default:
			goto drained
		}
	}
drained:
	payload, err := json.Marshal(map[string]any{"guid": s.guid, "type": 2})
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	// 发送 WS PING 心跳帧，并在心跳后附带 type=5 设备属性上报帧。
	err = wsSendFrame(conn, wsOpcodePing, string(payload), pongTimeout)
	if err == nil {
		var attr string
		if s.channel == subscribeChannelSyzs {
			attr = syzsAttributePayload(s.guid, s.qimei, time.Now())
		} else {
			attr = appstoreAttributePayload(s.guid, s.qimei, time.Now())
		}
		if attr != "" {
			err = wsSendFrame(conn, wsOpcodeText, attr, pongTimeout)
		}
	}
	s.writeMu.Unlock()
	if err != nil {
		return err
	}

	timer := time.NewTimer(pongTimeout)
	defer timer.Stop()
	select {
	case <-pongCh:
		s.recordPing(time.Now(), interval)
		return nil
	case rerr := <-readErrCh:
		return fmt.Errorf("等待心跳 Pong 失败: %w", rerr)
	case <-timer.C:
		return fmt.Errorf("等待心跳 Pong 超时")
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

// shortGUID / shortID 输出标识前缀用于诊断日志，避免完整设备标识落入日志。
func shortGUID(guid string) string {
	if len(guid) > 8 {
		return guid[:8] + "…"
	}
	return guid
}

func shortID(id string) string {
	if len(id) > 6 {
		return id[:6] + "…"
	}
	return id
}
