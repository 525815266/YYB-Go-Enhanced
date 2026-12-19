package qr

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"yyb_go/internal/gameassist"
	"yyb_go/internal/protocol"
)

const (
	appstoreSubscribeURL    = "wss://yybadaccessuse.3g.qq.com/pcyyb/subscribe"
	syzsSubscribeURL        = "wss://yybadaccessuse.3g.qq.com/syzs/subscribe"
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
	syzsSubscribeURLVar        = syzsSubscribeURL
	appstoreSubscribeTLSConfig *tls.Config
	registerAppstoreGUIDFn     = registerAppstoreGUID
	registerSyzsGUIDFn         = registerSyzsGUID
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

// derivedQimei36 按 guid 派生备用设备标识。
func derivedQimei36(guid string) string {
	sum := sha1Sum([]byte("yyb:appstore-device:" + guid))
	return hex.EncodeToString(sum[:18])
}

// resolveAppstoreDevice 为当前会话分配或复用已登记的设备 guid：
// - boundGUID 非空时校验并复用账号既有设备标识（必要时为其拉起订阅守护连接）；
// - 为空时生成新的 UUIDv4，并建立常驻订阅连接完成登记。
// 两种路径都保证返回非空 Qimei36，且与登记消息携带的 qimei36 完全一致。
func resolveAppstoreDevice(ctx context.Context, boundGUID, boundQimei string, opts appstoreDialOptions, ensureRegistered, offline bool) (appstoreDevice, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(boundGUID) != "" {
		guid, err := normalizeAppstoreGUID(boundGUID)
		if err != nil {
			return appstoreDevice{}, err
		}
		// 配置了真实设备 qimei36 时：保留账号独立 guid，统一使用该设备的
		// qimei36 与配套灯塔 Cookie（见 appstoreDeviceCookies）。
		if profile := currentAppstoreProfile(); profile.Qimei36 != "" {
			if ensureRegistered && !offline {
				if err := registerExistingAppstoreGUID(ctx, guid, profile.Qimei36, opts); err != nil {
					return appstoreDevice{}, err
				}
			}
			return appstoreDevice{GUID: guid, Qimei36: profile.Qimei36}, nil
		}
		qimei36 := normalizeAppstoreQimei36(boundQimei)
		// 以下情形丢弃旧设备标识，为账号既有 guid 重新签发独立 PC 型 qimei36：
		//   - 缺失或旧共享值（已风控）；
		//   - 非 PC 型（Web/安卓 1000 型，PC 网关直接 403）。
		if qimei36 == "" || IsLegacySharedAppstoreQimei36(qimei36) || !IsPCAppstoreQimei36(qimei36) {
			if offline {
				newGUID, gerr := newAppstoreGUID()
				if gerr != nil {
					return appstoreDevice{}, fmt.Errorf("生成设备 guid 失败: %w", gerr)
				}
				return appstoreDevice{GUID: newGUID, Qimei36: derivedQimei36(newGUID)}, nil
			}
			// 账号 guid 保持不变，仅为该 guid 签发独立的真实 PC 型 qimei36。
			return mintAppstoreDeviceForGUID(ctx, guid, opts)
		}
		if ensureRegistered && !offline {
			if err := registerExistingAppstoreGUID(ctx, guid, qimei36, opts); err != nil {
				return appstoreDevice{}, err
			}
		}
		return appstoreDevice{
			GUID:    guid,
			Qimei36: qimei36,
		}, nil
	}
	if offline {
		guid, err := newAppstoreGUID()
		if err != nil {
			return appstoreDevice{}, fmt.Errorf("生成设备 guid 失败: %w", err)
		}
		return appstoreDevice{GUID: guid, Qimei36: EffectiveAppstoreQimei36(guid, "")}, nil
	}
	return mintAppstoreDeviceForGUID(ctx, "", opts)
}

func registerExistingAppstoreGUID(ctx context.Context, guid, qimei36 string, opts appstoreDialOptions) error {
	if opts.Timeout <= 0 {
		opts.Timeout = appstoreRegisterTimeout
	}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("登记应用宝设备 guid 失败: %w", err)
		}
		if err := registerAppstoreGUIDFn(ctx, guid, qimei36, opts); err == nil {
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

// mintAppstoreDevice 为新账号签发整套设备身份：每账号独立 guid + 真实 PC 型 qimei36。
func mintAppstoreDevice(ctx context.Context, opts appstoreDialOptions) (appstoreDevice, error) {
	return mintAppstoreDeviceForGUID(ctx, "", opts)
}

// mintAppstoreDeviceForGUID 为指定账号 guid 签发独立 qimei36 并完成订阅登记：
//   - qimei36 通过 snowflake cpt=1 注册签发（画像绑定该 guid，服务端按 guid
//     落库，同一 guid 重签稳定返回同一枚 qimei36）；
//   - guid 为空时生成新的独立 UUIDv4（绝不跨账号共享设备身份）；
//   - 签发或登记失败时整体重试；派生假 qimei36 已被网关拒绝（-107），
//     因此签发失败直接返回错误，不再回退。
func mintAppstoreDeviceForGUID(ctx context.Context, guid string, opts appstoreDialOptions) (appstoreDevice, error) {
	if opts.Timeout <= 0 {
		opts.Timeout = appstoreRegisterTimeout
	}
	if guid != "" {
		normalized, err := normalizeAppstoreGUID(guid)
		if err != nil {
			return appstoreDevice{}, err
		}
		guid = normalized
	}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if err := ctx.Err(); err != nil {
			return appstoreDevice{}, fmt.Errorf("签发应用宝设备身份失败: %w", err)
		}
		dev, err := mintAppstoreDeviceAttempt(ctx, guid, opts)
		if err == nil {
			return dev, nil
		}
		lastErr = err
		if attempt == 0 {
			select {
			case <-time.After(300 * time.Millisecond):
			case <-ctx.Done():
				return appstoreDevice{}, fmt.Errorf("签发应用宝设备身份失败: %w", ctx.Err())
			}
		}
	}
	return appstoreDevice{}, fmt.Errorf("签发应用宝设备身份失败: %w", lastErr)
}

func mintAppstoreDeviceAttempt(ctx context.Context, guid string, opts appstoreDialOptions) (appstoreDevice, error) {
	if guid == "" {
		newGUID, err := newAppstoreGUID()
		if err != nil {
			return appstoreDevice{}, fmt.Errorf("生成设备 guid 失败: %w", err)
		}
		guid = newGUID
	}
	// 配置了 YYB_APPSTORE_QIMEI36 时沿用真实设备值（guid 仍保持账号独立）；
	// 未配置时通过 snowflake 为该 guid 签发独立 PC 型 qimei36。
	qimei36 := realAppstoreQimei36()
	if qimei36 == "" {
		minted, err := mintPCQimei36Fn(ctx, guid, qimeiProxyHTTPClient(opts.ProxyValue, opts.Timeout))
		if err != nil {
			return appstoreDevice{}, err
		}
		qimei36 = minted.Qimei36
	}
	if err := registerAppstoreGUIDFn(ctx, guid, qimei36, opts); err != nil {
		return appstoreDevice{}, err
	}
	return appstoreDevice{GUID: guid, Qimei36: qimei36}, nil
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

func wsHandshake(conn net.Conn, u *url.URL, timeout time.Duration, cookies []appstoreDeviceCookie) (*bufio.Reader, error) {
	keyBytes := make([]byte, 16)
	if _, err := rand.Read(keyBytes); err != nil {
		return nil, err
	}
	key := base64.StdEncoding.EncodeToString(keyBytes)

	ua := appstoreUserAgent
	if strings.Contains(u.Path, "/syzs/") {
		ua = gameassist.CefViewUserAgent
	}
	cookieHeader := ""
	if len(cookies) > 0 {
		parts := make([]string, 0, len(cookies))
		for _, c := range cookies {
			parts = append(parts, c.Name+"="+c.Value)
		}
		cookieHeader = "Cookie: " + strings.Join(parts, "; ") + "\r\n"
	}
	req := "GET " + u.RequestURI() + " HTTP/1.1\r\n" +
		"Host: " + u.Host + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + key + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n" +
		"User-Agent: " + ua + "\r\n" +
		cookieHeader + "\r\n"
	if err := conn.SetWriteDeadline(time.Now().Add(timeout)); err != nil {
		return nil, fmt.Errorf("发送握手失败: %w", err)
	}
	if _, err := conn.Write([]byte(req)); err != nil {
		return nil, fmt.Errorf("发送握手失败: %w", err)
	}
	_ = conn.SetWriteDeadline(time.Time{})

	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	br := bufio.NewReader(conn)
	var respHead []byte
	for {
		line, err := br.ReadBytes('\n')
		if err != nil {
			return nil, fmt.Errorf("读取握手响应失败: %w", err)
		}
		respHead = append(respHead, line...)
		if len(respHead) > 8192 {
			return nil, fmt.Errorf("握手响应异常膨胀")
		}
		if bytes.Equal(line, []byte("\r\n")) || bytes.Equal(line, []byte("\n")) {
			break
		}
	}
	_ = conn.SetReadDeadline(time.Time{})
	head := string(respHead)
	if !strings.Contains(head, " 101 ") && !strings.Contains(head, "101\r\n") {
		first := strings.SplitN(head, "\r\n", 2)[0]
		return nil, fmt.Errorf("subscribe 握手被拒: %s", strings.TrimSpace(first))
	}
	want := base64.StdEncoding.EncodeToString(sha1Sum([]byte(key + websocketGUID)))
	if !strings.Contains(strings.ToLower(head), strings.ToLower(want)) {
		return nil, fmt.Errorf("subscribe 握手 Accept 校验失败")
	}
	return br, nil
}

func sha1Sum(data []byte) []byte {
	s := sha1.Sum(data)
	return s[:]
}

const (
	wsOpcodeText  = 0x1
	wsOpcodeClose = 0x8
	wsOpcodePing  = 0x9
	wsOpcodePong  = 0xA
)

func wsSendFrame(conn net.Conn, opcode byte, payload string, timeout time.Duration) error {
	var mask [4]byte
	if _, err := rand.Read(mask[:]); err != nil {
		return err
	}

	frame := []byte{0x80 | opcode}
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

	_ = conn.SetWriteDeadline(time.Now().Add(timeout))
	if _, err := conn.Write(frame); err != nil {
		return fmt.Errorf("发送心跳帧失败: %w", err)
	}
	_ = conn.SetWriteDeadline(time.Time{})
	return nil
}

func wsReadFrame(r io.Reader) (byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	opcode := hdr[0] & 0x0f
	masked := hdr[1]&0x80 != 0
	length := int64(hdr[1] & 0x7f)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		length = int64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		length = int64(binary.BigEndian.Uint64(ext[:]))
	}
	if length < 0 || length > 1<<20 {
		return 0, nil, fmt.Errorf("WebSocket 帧长度异常: %d", length)
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(r, mask[:]); err != nil {
			return 0, nil, err
		}
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	if masked {
		for j := range payload {
			payload[j] ^= mask[j%4]
		}
	}
	return opcode, payload, nil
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
