package qr

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"yyb_go/internal/protocol"
)

const (
	appstoreSubscribeURL    = "wss://yybadaccessuse.3g.qq.com/pcyyb/subscribe"
	appstoreRegisterTimeout = 15 * time.Second
	websocketGUID           = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
)

type appstoreDevice struct {
	GUID    string
	Qimei36 string
}

type appstoreDialOptions struct {
	ProxyValue     string
	FallbackDirect bool
	Timeout        time.Duration
}

var (
	appstoreSubscribeURLVar    = appstoreSubscribeURL
	appstoreSubscribeTLSConfig *tls.Config
	registerAppstoreGUIDFn     = appstoreSubscribePing
)

func normalizeAppstoreGUID(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, "-", "")
	if s == "" {
		return "", fmt.Errorf("设备 guid 为空")
	}
	if len(s) != 32 {
		return "", fmt.Errorf("设备 guid 长度应为 32 位十六进制，实为 %d 位", len(s))
	}
	if _, err := hex.DecodeString(s); err != nil {
		return "", fmt.Errorf("设备 guid 不是十六进制")
	}
	return s, nil
}

func normalizeAppstoreQimei36(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	if len(s) != 36 {
		return ""
	}
	if _, err := hex.DecodeString(s); err != nil {
		return ""
	}
	return s
}

func newAppstoreGUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return hex.EncodeToString(b[:]), nil
}

// resolveAppstoreDevice 为当前会话分配或复用已登记的设备 guid：
// - boundGUID 非空时校验并复用账号既有设备标识（必要时补发心跳登记）；
// - 为空时生成新的 UUIDv4，并通过 subscribe 通道发送心跳帧完成登记。
func resolveAppstoreDevice(ctx context.Context, boundGUID, boundQimei string, opts appstoreDialOptions, ensureRegistered, offline bool) (appstoreDevice, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(boundGUID) != "" {
		guid, err := normalizeAppstoreGUID(boundGUID)
		if err != nil {
			return appstoreDevice{}, err
		}
		if ensureRegistered && !offline {
			if err := registerExistingAppstoreGUID(ctx, guid, opts); err != nil {
				return appstoreDevice{}, err
			}
		}
		return appstoreDevice{
			GUID:    guid,
			Qimei36: normalizeAppstoreQimei36(boundQimei),
		}, nil
	}
	if offline {
		guid, err := newAppstoreGUID()
		if err != nil {
			return appstoreDevice{}, fmt.Errorf("生成设备 guid 失败: %w", err)
		}
		return appstoreDevice{GUID: guid}, nil
	}
	return mintAppstoreDevice(ctx, opts)
}

func registerExistingAppstoreGUID(ctx context.Context, guid string, opts appstoreDialOptions) error {
	if opts.Timeout <= 0 {
		opts.Timeout = appstoreRegisterTimeout
	}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("登记应用宝设备 guid 失败: %w", err)
		}
		if err := registerAppstoreGUIDFn(ctx, guid, opts); err == nil {
			return nil
		} else {
			lastErr = err
		}
		if attempt == 0 {
			select {
			case <-time.After(300 * time.Millisecond):
			case <-ctx.Done():
				return fmt.Errorf("登记应用宝设备 guid 失败: %w", ctx.Err())
			}
		}
	}
	return fmt.Errorf("登记应用宝设备 guid 失败: %w", lastErr)
}

func mintAppstoreDevice(ctx context.Context, opts appstoreDialOptions) (appstoreDevice, error) {
	if opts.Timeout <= 0 {
		opts.Timeout = appstoreRegisterTimeout
	}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if err := ctx.Err(); err != nil {
			return appstoreDevice{}, fmt.Errorf("登记应用宝设备 guid 失败: %w", err)
		}
		guid, err := newAppstoreGUID()
		if err != nil {
			return appstoreDevice{}, fmt.Errorf("生成设备 guid 失败: %w", err)
		}
		if err := registerAppstoreGUIDFn(ctx, guid, opts); err == nil {
			return appstoreDevice{GUID: guid}, nil
		} else {
			lastErr = err
		}
		if attempt == 0 {
			select {
			case <-time.After(300 * time.Millisecond):
			case <-ctx.Done():
				return appstoreDevice{}, fmt.Errorf("登记应用宝设备 guid 失败: %w", ctx.Err())
			}
		}
	}
	return appstoreDevice{}, fmt.Errorf("登记应用宝设备 guid 失败: %w", lastErr)
}

func appstoreSubscribePing(ctx context.Context, guid string, opts appstoreDialOptions) error {
	if opts.Timeout <= 0 {
		opts.Timeout = appstoreRegisterTimeout
	}
	u, err := url.Parse(appstoreSubscribeURLVar)
	if err != nil {
		return err
	}
	conn, err := dialAppstoreSubscribe(ctx, u, opts)
	if err != nil {
		return err
	}
	defer conn.Close()

	if err := wsHandshake(conn, u, opts.Timeout); err != nil {
		return err
	}
	payload, err := json.Marshal(map[string]any{"guid": guid, "type": 2})
	if err != nil {
		return err
	}
	return wsSendText(conn, string(payload), opts.Timeout)
}

func dialAppstoreSubscribe(ctx context.Context, u *url.URL, opts appstoreDialOptions) (net.Conn, error) {
	hostname := u.Hostname()
	if hostname == "" {
		return nil, fmt.Errorf("subscribe URL 缺少主机名: %q", u.String())
	}
	port := 443
	if rawPort := u.Port(); rawPort != "" {
		parsedPort, err := strconv.Atoi(rawPort)
		if err != nil || parsedPort <= 0 || parsedPort > 65535 {
			return nil, fmt.Errorf("subscribe URL 端口无效: %q", rawPort)
		}
		port = parsedPort
	}

	proxyValue := strings.TrimSpace(opts.ProxyValue)
	fallbackDirect := opts.FallbackDirect
	if proxyValue == "" {
		envProxy, err := resolveEnvSubscribeProxy(u)
		if err != nil {
			return nil, err
		}
		proxyValue = envProxy
		fallbackDirect = false
	}

	dialCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	raw, err := protocol.DialTCP(dialCtx, hostname, port, opts.Timeout, proxyValue, fallbackDirect)
	if err != nil {
		return nil, fmt.Errorf("连接 %s 失败: %w", net.JoinHostPort(hostname, strconv.Itoa(port)), err)
	}
	deadline, ok := dialCtx.Deadline()
	if !ok {
		deadline = time.Now().Add(opts.Timeout)
	}
	_ = raw.SetDeadline(deadline)

	var cfg *tls.Config
	if appstoreSubscribeTLSConfig != nil {
		cfg = appstoreSubscribeTLSConfig.Clone()
		if cfg.ServerName == "" {
			cfg.ServerName = hostname
		}
	} else {
		cfg = &tls.Config{ServerName: hostname, MinVersion: tls.VersionTLS12}
	}
	conn := tls.Client(raw, cfg)
	if err := conn.HandshakeContext(dialCtx); err != nil {
		raw.Close()
		return nil, fmt.Errorf("TLS 握手失败: %w", err)
	}
	return conn, nil
}

func wsHandshake(conn net.Conn, u *url.URL, timeout time.Duration) error {
	keyBytes := make([]byte, 16)
	if _, err := rand.Read(keyBytes); err != nil {
		return err
	}
	key := base64.StdEncoding.EncodeToString(keyBytes)

	req := "GET " + u.RequestURI() + " HTTP/1.1\r\n" +
		"Host: " + u.Host + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + key + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n" +
		"User-Agent: " + appstoreUserAgent + "\r\n\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		return fmt.Errorf("发送握手失败: %w", err)
	}

	conn.SetReadDeadline(time.Now().Add(timeout))
	br := bufio.NewReader(conn)
	var respHead []byte
	for {
		line, err := br.ReadBytes('\n')
		if err != nil {
			return fmt.Errorf("读取握手响应失败: %w", err)
		}
		respHead = append(respHead, line...)
		if len(respHead) > 8192 {
			return fmt.Errorf("握手响应异常膨胀")
		}
		if bytes.Equal(line, []byte("\r\n")) || bytes.Equal(line, []byte("\n")) {
			break
		}
	}
	head := string(respHead)
	if !strings.Contains(head, " 101 ") && !strings.Contains(head, "101\r\n") {
		first := strings.SplitN(head, "\r\n", 2)[0]
		return fmt.Errorf("subscribe 握手被拒: %s", strings.TrimSpace(first))
	}
	want := base64.StdEncoding.EncodeToString(sha1Sum([]byte(key + websocketGUID)))
	if !strings.Contains(strings.ToLower(head), strings.ToLower(want)) {
		return fmt.Errorf("subscribe 握手 Accept 校验失败")
	}
	return nil
}

func sha1Sum(data []byte) []byte {
	s := sha1.Sum(data)
	return s[:]
}

func wsSendText(conn net.Conn, payload string, timeout time.Duration) error {
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}

	frame := []byte{0x81}
	n := len(payload)
	switch {
	case n <= 125:
		frame = append(frame, byte(0x80|n))
	case n <= 0xffff:
		frame = append(frame, 0x80|126, byte(n>>8), byte(n))
	default:
		frame = append(frame, 0x80|127)
		var ext [8]byte
		for i := 0; i < 8; i++ {
			ext[i] = byte(uint64(n) >> uint(8*(7-i)))
		}
		frame = append(frame, ext[:]...)
	}
	frame = append(frame, mask[:]...)
	body := []byte(payload)
	for i := range body {
		body[i] ^= mask[i%4]
	}
	frame = append(frame, body...)

	conn.SetWriteDeadline(time.Now().Add(timeout))
	if _, err := conn.Write(frame); err != nil {
		return fmt.Errorf("发送心跳帧失败: %w", err)
	}
	return nil
}

func resolveEnvSubscribeProxy(target *url.URL) (string, error) {
	if target != nil {
		for _, k := range []string{"NO_PROXY", "no_proxy"} {
			if noProxy := strings.TrimSpace(os.Getenv(k)); noProxy != "" && hostMatchesNoProxy(target.Hostname(), noProxy) {
				return "", nil
			}
		}
	}
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return normalizeEnvSubscribeProxy(v)
		}
	}
	return "", nil
}

func normalizeEnvSubscribeProxy(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if !strings.Contains(trimmed, "://") {
		trimmed = "http-connect://" + trimmed
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("代理地址无效: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	var defaultPort string
	switch scheme {
	case "http", "http-connect":
		scheme = "http-connect"
		defaultPort = "80"
	case "socks5", "socks5h":
		scheme = "socks5"
		defaultPort = "1080"
	default:
		return "", fmt.Errorf("不支持的代理协议 %q（仅支持 http / http-connect / socks5 / socks5h）", u.Scheme)
	}
	hostname := u.Hostname()
	if hostname == "" {
		return "", fmt.Errorf("代理地址缺少主机名: %q", raw)
	}
	port := u.Port()
	if port == "" {
		port = defaultPort
	}
	normalized := &url.URL{
		Scheme: scheme,
		User:   u.User,
		Host:   net.JoinHostPort(hostname, port),
	}
	return normalized.String(), nil
}

func hostMatchesNoProxy(host, noProxy string) bool {
	host = strings.ToLower(strings.TrimSpace(strings.Trim(host, "[]")))
	if host == "" {
		return false
	}
	for _, entry := range strings.Split(noProxy, ",") {
		entry = strings.ToLower(strings.TrimSpace(entry))
		if entry == "" {
			continue
		}
		if entry == "*" {
			return true
		}
		if strings.HasPrefix(entry, "[") {
			if end := strings.Index(entry, "]"); end > 0 {
				entry = entry[1:end]
			}
		} else if colon := strings.LastIndex(entry, ":"); colon >= 0 && !strings.Contains(entry[:colon], ":") {
			entry = entry[:colon]
		}
		if entry == "" {
			continue
		}
		if strings.HasPrefix(entry, ".") {
			trimmed := strings.TrimPrefix(entry, ".")
			if host == trimmed || strings.HasSuffix(host, entry) {
				return true
			}
			continue
		}
		if host == entry || strings.HasSuffix(host, "."+entry) {
			return true
		}
	}
	return false
}
