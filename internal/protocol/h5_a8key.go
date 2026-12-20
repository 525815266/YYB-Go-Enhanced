package protocol

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"time"

	xhtml "golang.org/x/net/html"

	"yyb_go/internal/oauth"
)

// Official-account (H5) web OAuth fallback flow via A8Key authorization resolution.

const (
	h5A8KeyCmdID     = 5112
	h5A8KeyUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/122.0.0.0 Safari/537.36 NetType/WIFI MicroMessenger/7.0.20.1781(0x6700143B) WindowsWechat(0x63090c11) XWEB/11581 Flue"
)

var (
	h5A8KeyCGI            = []byte("/ilink/ilinkapp/mm/ilinkgeta8key")
	h5A8KeyAuthURLPattern = regexp.MustCompile(`(?is)var\s+authUrl\s*=\s*"([^"]+)"`)
	h5A8KeyVersionPattern = regexp.MustCompile(`(?is)&version="\s*\+\s*encodeURIComponent\("([^"]+)"\)`)
)

// buildH5A8KeyRequest encodes the A8Key request payload.
func buildH5A8KeyRequest(uin32 uint32, target string, sessDevice []byte) []byte {
	if len(sessDevice) == 0 {
		sessDevice = randomSessDevice()
	}
	out := pbLen(1, sessionInfo(uin32, windowsName, sessDevice))
	out = append(out, pbVar(2, 2)...)
	for _, n := range []int{4, 5, 6} {
		out = append(out, pbLen(n, pbLen(1, nil))...)
	}
	out = append(out, pbLen(7, pbLen(1, []byte(target)))...)
	for _, v := range [][2]uint64{{9, 0}, {10, 1}, {14, 2}, {15, 100}} {
		out = append(out, pbVar(int(v[0]), v[1])...)
	}
	// Existing pbLen/pbVar only encode single-byte tags (fields 1..15).
	out = append(out, 0x80, 0x01, 0, 0x8a, 0x01, 4)
	out = append(out, []byte("WIFI")...)
	out = append(out, 0x90, 0x01, 0, 0x98, 0x01, 0)
	return out
}

// buildH5A8KeyPacket wraps a 5112 request in the shortlink envelope.
func buildH5A8KeyPacket(st AppSession, body []byte) ([]byte, error) {
	enc, err := aesGCMEncryptLayout(st.SendKey, nil, lz4AllLiteral(body))
	if err != nil {
		return nil, err
	}
	inner := buildShortlink(h5A8KeyCmdID, 0, append(sessionWpkgHead(st.UIN, st.F9, st.DeviceID), enc...), defaultVer)
	env := []byte{}
	var b [4]byte
	for _, s := range [][]byte{h5A8KeyCGI, transferHost} {
		binary.BigEndian.PutUint16(b[:2], uint16(len(s)))
		env = append(env, b[:2]...)
		env = append(env, s...)
	}
	binary.BigEndian.PutUint32(b[:], uint32(len(inner)))
	env = append(env, b[:]...)
	env = append(env, inner...)
	binary.BigEndian.PutUint32(b[:], uint32(len(env)))
	return append(b[:], env...), nil
}

// h5A8KeyFullURL validates the A8Key reply and returns the resolved
// authorization or callback URL.
func h5A8KeyFullURL(reply []byte, state, callback string) (string, error) {
	fields, err := parseH5OAuthFields(reply)
	if err != nil {
		return "", fmt.Errorf("h5 a8key: response unparsable: %w", err)
	}
	baseField, ok := fields[1]
	if !ok || baseField.wire != 2 {
		return "", errors.New("h5 a8key: missing base response")
	}
	base, err := parseH5OAuthFields(baseField.b)
	if err != nil {
		return "", errors.New("h5 a8key: base response unparsable")
	}
	ret, ok := base[1]
	if !ok || ret.wire != 0 {
		return "", errors.New("h5 a8key: missing explicit business status")
	}
	if ret.n != 0 {
		return "", &ErrH5OAuthBusinessRejected{Ret: int32(ret.n)}
	}
	full := string(fields[2].b)
	u, err := url.Parse(full)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil {
		if u != nil {
			fmt.Printf("yyb-h5a8key: unexpected auth url scheme=%s host=%s path=%s\n", u.Scheme, u.Host, u.Path)
		}
		return "", errors.New("h5 a8key: unexpected authorization URL")
	}
	if u.Scheme == "https" && u.Host == "open.weixin.qq.com" && u.Path == "/connect/oauth2/authorize" && u.Query().Get("state") == state {
		return full, nil
	}
	if cb, cbErr := url.Parse(callback); cbErr == nil && u.Scheme == cb.Scheme && u.Host == cb.Host && u.Path == cb.Path && u.Query().Get("state") == state && u.Query().Get("code") != "" {
		return full, nil
	}
	keys := make([]string, 0, len(u.Query()))
	for k := range u.Query() {
		keys = append(keys, k)
	}
	fmt.Printf("yyb-h5a8key: unexpected auth url scheme=%s host=%s path=%s state=%q want=%q keys=%v\n", u.Scheme, u.Host, u.Path, u.Query().Get("state"), state, keys)
	return "", errors.New("h5 a8key: unexpected authorization URL")
}

// h5A8KeyReplyURL parses the mobile authorization page and returns the
// confirmation (authorize_reply) URL carrying uuid/uin/key/pass_ticket.
func h5A8KeyReplyURL(page []byte, origin *url.URL, scope string) (*url.URL, error) {
	doc, err := xhtml.Parse(strings.NewReader(string(page)))
	if err != nil {
		return nil, errors.New("h5 a8key: authorization page unparsable")
	}
	fields := map[string]string{}
	var walk func(*xhtml.Node)
	walk = func(n *xhtml.Node) {
		if n.Type == xhtml.ElementNode && n.Data == "input" {
			name, value := "", ""
			for _, a := range n.Attr {
				if a.Key == "name" {
					name = a.Val
				}
				if a.Key == "value" {
					value = a.Val
				}
			}
			if name != "" {
				fields[name] = value
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	if scope != "snsapi_userinfo" && scope != "snsapi_base" {
		return nil, errors.New("h5 a8key: unsupported scope")
	}
	q := url.Values{"allow": {"1"}, scope: {"on"}}
	for _, k := range []string{"uuid", "uin", "key", "pass_ticket", "version"} {
		q.Set(k, fields[k])
	}
	if q.Get("version") == "" {
		if m := h5A8KeyVersionPattern.FindSubmatch(page); len(m) == 2 {
			q.Set("version", html.UnescapeString(string(m[1])))
		}
	}
	if m := h5A8KeyAuthURLPattern.FindSubmatch(page); len(m) == 2 {
		if u, e := url.Parse(html.UnescapeString(string(m[1]))); e == nil {
			u = origin.ResolveReference(u)
			if u.Scheme == "https" && u.Host == "open.weixin.qq.com" && u.Path == "/connect/oauth2/authorize_reply" && u.User == nil && u.Query().Get("pass_ticket") != "" {
				return u, nil
			}
		}
	}
	for _, k := range []string{"uuid", "uin", "key", "pass_ticket"} {
		if q.Get(k) == "" {
			return nil, errors.New("h5 a8key: authorization form incomplete")
		}
	}
	return &url.URL{Scheme: "https", Host: "open.weixin.qq.com", Path: "/connect/oauth2/authorize_reply", RawQuery: q.Encode()}, nil
}

// requestH5OAuthCodeA8Key runs the A8Key 5112 + mobile authorization page
// confirmation flow and returns the validated callback code.
func (p *Pool) requestH5OAuthCodeA8Key(ctx context.Context, st WmpfSession, appID string, auth oauth.Result) (map[string]any, error) {
	callback, err := h5OAuthRedirectRef(auth)
	if err != nil {
		return nil, err
	}
	request := buildH5A8KeyRequest(uint32(st.Session.UIN), auth.URL, st.Device.SessDevice)
	packet, err := buildH5A8KeyPacket(st.Session, request)
	if err != nil {
		return nil, &H5AuthorizationAttemptError{Cause: err}
	}
	_, reply, err := p.sendEnvelopeWithReplay(ctx, st, packet, false)
	if err != nil {
		if IsApplicationRequestRejection(err) {
			return nil, err
		}
		return nil, &H5AuthorizationAttemptError{Cause: wrapTimeoutStage("shortlink_exchange", err)}
	}
	full, err := h5A8KeyFullURL(reply, auth.State, callback)
	if err != nil {
		return nil, &H5AuthorizationAttemptError{Cause: err}
	}
	parsedFull, parseErr := url.Parse(full)
	if parseErr != nil {
		return nil, &H5AuthorizationAttemptError{Cause: errors.New("h5 a8key: authorization URL unparsable")}
	}
	var code string
	if parsedFull.Scheme == "https" && parsedFull.Host == "open.weixin.qq.com" {
		code, err = p.h5A8KeyAuthorizeWeb(ctx, full, auth, callback, st.TCPProxy, st.FallbackDirect)
	} else {
		// Silent authorization: A8Key already resolved the callback with code.
		code, err = h5OAuthCallbackCode(full, callback, auth.State)
	}
	if err != nil {
		return nil, &H5AuthorizationAttemptError{Cause: err}
	}
	return map[string]any{
		"code":         code,
		"appid":        appID,
		"scope":        auth.Scope,
		"state":        auth.State,
		"redirect_uri": callback,
		"mode":         "h5_oauth_a8key",
	}, nil
}

// h5A8KeyAuthorizeWeb opens the A8Key-resolved authorization page and follows
// the confirmation form to the business callback, without following redirects
// automatically so the Location can be validated strictly.
func (p *Pool) h5A8KeyAuthorizeWeb(ctx context.Context, full string, auth oauth.Result, callback, tcpProxy string, fallbackDirect bool) (string, error) {
	origin, err := url.Parse(full)
	if err != nil {
		return "", errors.New("h5 a8key: authorization URL unparsable")
	}
	transport, err := NewHTTPTransport(tcpProxy, fallbackDirect)
	if err != nil {
		return "", fmt.Errorf("h5 a8key: proxy transport invalid: %w", err)
	}
	defer transport.CloseIdleConnections()
	jar, _ := cookiejar.New(nil)
	client := &http.Client{
		Transport: transport,
		Jar:       jar,
		Timeout:   15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	current := origin
	referer := full
	for step := 0; step < 2; step++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, current.String(), nil)
		if err != nil {
			return "", errors.New("h5 a8key: authorization request build failed")
		}
		req.Header.Set("User-Agent", h5A8KeyUserAgent)
		if step > 0 {
			req.Header.Set("Referer", referer)
		}
		response, err := client.Do(req)
		if err != nil {
			return "", errors.New("h5 a8key: authorization request failed")
		}
		body, readErr := io.ReadAll(io.LimitReader(response.Body, (1<<20)+1))
		response.Body.Close()
		if readErr != nil || len(body) > 1<<20 {
			return "", errors.New("h5 a8key: authorization page read failed")
		}
		if response.StatusCode >= 300 && response.StatusCode < 400 {
			return h5OAuthCallbackCode(response.Header.Get("Location"), callback, auth.State)
		}
		if step == 0 && response.StatusCode == 200 {
			next, err := h5A8KeyReplyURL(body, origin, auth.Scope)
			if err == nil {
				current = next
				referer = origin.String()
				continue
			}
			fmt.Printf("yyb-h5a8key: step0 parse failed status=%d len=%d err=%v\n", response.StatusCode, len(body), err)
		} else {
			fmt.Printf("yyb-h5a8key: step%d unexpected status=%d len=%d\n", step, response.StatusCode, len(body))
		}
		return "", errors.New("h5 a8key: authorization not completed")
	}
	return "", errors.New("h5 a8key: authorization not completed")
}
