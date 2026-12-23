package qr

import (
	"bufio"
	"context"
	"crypto/sha1"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func stubAppstoreRegister(t *testing.T) func() []string {
	t.Helper()
	// Device setup now has two network steps. Keep both offline for tests
	// that assert only the QR flow, callback or registration count.
	stubMintPCQimei36(t)
	orig := registerAppstoreGUIDFn
	var mu sync.Mutex
	var recorded []string
	registerAppstoreGUIDFn = func(_ context.Context, guid string, _ string, _ appstoreDialOptions) error {
		mu.Lock()
		recorded = append(recorded, guid)
		mu.Unlock()
		return nil
	}
	t.Cleanup(func() { registerAppstoreGUIDFn = orig })
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), recorded...)
	}
}

func TestAppstoreDeviceNormalizationAndResolve(t *testing.T) {
	const (
		validGUID  = "3fe3a92a0f5c32debd8dc2f8df1c2192"
		validQimei = "a1b2c3d4e5f6a1b2c3d4e5f630001b2c3d4e" // PC 3000 型
	)

	gotGUID, err := normalizeAppstoreGUID(" 3FE3A92A-0F5C-32DE-BD8D-C2F8DF1C2192 ")
	if err != nil || gotGUID != validGUID {
		t.Fatalf("normalizeAppstoreGUID() = %q, err=%v", gotGUID, err)
	}
	for _, bad := range []string{"", "zzzz", "0123", strings.Repeat("g", 32)} {
		if _, err := normalizeAppstoreGUID(bad); err == nil {
			t.Fatalf("expected error for malformed guid %q", bad)
		}
	}
	if q := normalizeAppstoreQimei36(strings.ToUpper(validQimei)); q != validQimei {
		t.Fatalf("normalizeAppstoreQimei36() = %q", q)
	}
	if q := normalizeAppstoreQimei36("short"); q != "" {
		t.Fatalf("expected empty for invalid qimei, got %q", q)
	}

	registered := stubAppstoreRegister(t)

	// 1. 新账号每次分配独立 UUIDv4 并登记一次
	dev1, err := resolveAppstoreDevice(context.Background(), "", "", appstoreDialOptions{}, true, false)
	if err != nil {
		t.Fatal(err)
	}
	dev2, err := resolveAppstoreDevice(context.Background(), "", "", appstoreDialOptions{}, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if !hex32RE.MatchString(dev1.GUID) || !hex32RE.MatchString(dev2.GUID) || dev1.GUID == dev2.GUID {
		t.Fatalf("expected distinct 32-hex guids, got %+v and %+v", dev1, dev2)
	}

	// 2. 已绑定设备（不需要重新登记时）直接复用不触发登记请求
	reusedNoPing, err := resolveAppstoreDevice(context.Background(), validGUID, validQimei, appstoreDialOptions{}, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if reusedNoPing.GUID != validGUID || reusedNoPing.Qimei36 != validQimei {
		t.Fatalf("reusedNoPing = %+v", reusedNoPing)
	}
	if got := registered(); len(got) != 2 {
		t.Fatalf("registered count = %d, want 2", len(got))
	}

	// 3. 已绑定设备（需要重登续期时）沿用原 guid 补发一次登记
	reusedWithPing, err := resolveAppstoreDevice(context.Background(), validGUID, validQimei, appstoreDialOptions{}, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if reusedWithPing.GUID != validGUID {
		t.Fatalf("reusedWithPing = %+v, want %s", reusedWithPing, validGUID)
	}
	got := registered()
	if len(got) != 3 || got[2] != validGUID {
		t.Fatalf("registered = %v, want 3rd entry %s", got, validGUID)
	}

	// 4. 非法绑定 guid 直接报错
	if _, err := resolveAppstoreDevice(context.Background(), "not-hex", "", appstoreDialOptions{}, true, false); err == nil {
		t.Fatal("expected error for malformed bound guid")
	}
}

type recordedRegisterFrame struct {
	Opcode byte    `json:"-"`
	GUID   string  `json:"guid"`
	Type   float64 `json:"type"`
	Qimei  string  `json:"qimei36"`
}

func startMockSubscribeWSServer(t *testing.T) (addr string, clientTLS *tls.Config, frames func() []recordedRegisterFrame) {
	t.Helper()
	seed := httptest.NewTLSServer(http.NotFoundHandler())
	cert := seed.Certificate()
	certs := seed.TLS.Certificates
	seed.Close()

	pool := x509.NewCertPool()
	pool.AddCert(cert)
	clientTLS = &tls.Config{
		RootCAs:    pool,
		MinVersion: tls.VersionTLS12,
	}

	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: certs,
		MinVersion:   tls.VersionTLS12,
	})
	if err != nil {
		t.Fatalf("tls.Listen() error = %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var mu sync.Mutex
	var got []recordedRegisterFrame

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(10 * time.Second))
				br := bufio.NewReader(c)
				req, err := http.ReadRequest(br)
				if err != nil {
					return
				}
				if req.URL.Path != "/pcyyb/subscribe" {
					_, _ = io.WriteString(c, "HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\n\r\n")
					return
				}
				key := req.Header.Get("Sec-WebSocket-Key")
				if key == "" {
					_, _ = io.WriteString(c, "HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\n\r\n")
					return
				}
				sum := sha1.Sum([]byte(key + websocketGUID))
				accept := base64.StdEncoding.EncodeToString(sum[:])
				resp := "HTTP/1.1 101 Switching Protocols\r\n" +
					"Upgrade: websocket\r\n" +
					"Connection: Upgrade\r\n" +
					"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
				if _, err := io.WriteString(c, resp); err != nil {
					return
				}
				_ = c.SetDeadline(time.Time{})
				for {
					opcode, payload, err := readMaskedWSFrame(br)
					if err != nil {
						return
					}
					// 回 Pong，模拟官方订阅服务端对控制帧心跳的应答。
					if _, err := c.Write([]byte{0x8a, 0x00}); err != nil {
						return
					}
					mockAckRegister(c, payload)
					var msg recordedRegisterFrame
					if err := json.Unmarshal(payload, &msg); err != nil {
						return
					}
					msg.Opcode = opcode
					mu.Lock()
					got = append(got, msg)
					mu.Unlock()
				}
			}(conn)
		}
	}()

	return ln.Addr().String(), clientTLS, func() []recordedRegisterFrame {
		mu.Lock()
		defer mu.Unlock()
		return append([]recordedRegisterFrame(nil), got...)
	}
}

// mockAckRegister 模拟订阅服务端对 type=1 登记帧的 ack 应答。
func mockAckRegister(c net.Conn, payload []byte) {
	var msg struct {
		Type float64 `json:"type"`
	}
	if json.Unmarshal(payload, &msg) != nil || msg.Type != 1 {
		return
	}
	ack := []byte(`{"Ret":0,"Msg":"ok"}`)
	frame := append([]byte{0x81, byte(len(ack))}, ack...)
	_, _ = c.Write(frame)
}

func readMaskedWSFrame(r io.Reader) (byte, []byte, error) {
	var header [2]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return 0, nil, err
	}
	opcode := header[0] & 0x0f
	masked := header[1]&0x80 != 0
	length := int64(header[1] & 0x7f)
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
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return opcode, payload, nil
}

func startMockHTTPConnectProxy(t *testing.T, wantUser, wantPass string) (addr string, calls func() int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen() error = %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var mu sync.Mutex
	count := 0
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte(wantUser+":"+wantPass))

	go func() {
		for {
			clientConn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(10 * time.Second))
				br := bufio.NewReader(c)
				req, err := http.ReadRequest(br)
				if err != nil || req.Method != http.MethodConnect {
					_, _ = io.WriteString(c, "HTTP/1.1 400 Bad Request\r\n\r\n")
					return
				}
				if wantUser != "" && req.Header.Get("Proxy-Authorization") != wantAuth {
					_, _ = io.WriteString(c, "HTTP/1.1 407 Proxy Authentication Required\r\n\r\n")
					return
				}
				upstream, err := net.DialTimeout("tcp", req.Host, 5*time.Second)
				if err != nil {
					_, _ = io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
					return
				}
				defer upstream.Close()
				mu.Lock()
				count++
				mu.Unlock()
				if _, err := io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
					return
				}
				_ = c.SetDeadline(time.Time{})
				pipeBoth(c, br, upstream)
			}(clientConn)
		}
	}()

	return ln.Addr().String(), func() int {
		mu.Lock()
		defer mu.Unlock()
		return count
	}
}

func startMockSOCKS5Proxy(t *testing.T, wantUser, wantPass string) (addr string, calls func() int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen() error = %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var mu sync.Mutex
	count := 0

	go func() {
		for {
			clientConn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(10 * time.Second))

				var greet [2]byte
				if _, err := io.ReadFull(c, greet[:]); err != nil || greet[0] != 0x05 {
					return
				}
				methods := make([]byte, greet[1])
				if _, err := io.ReadFull(c, methods); err != nil {
					return
				}
				hasUserPass := false
				for _, m := range methods {
					if m == 0x02 {
						hasUserPass = true
					}
				}
				if wantUser != "" {
					if !hasUserPass {
						_, _ = c.Write([]byte{0x05, 0xff})
						return
					}
					_, _ = c.Write([]byte{0x05, 0x02})
					var verLen [2]byte
					if _, err := io.ReadFull(c, verLen[:]); err != nil || verLen[0] != 0x01 {
						return
					}
					user := make([]byte, verLen[1])
					if _, err := io.ReadFull(c, user); err != nil {
						return
					}
					var plen [1]byte
					if _, err := io.ReadFull(c, plen[:]); err != nil {
						return
					}
					pass := make([]byte, plen[0])
					if _, err := io.ReadFull(c, pass); err != nil {
						return
					}
					if string(user) != wantUser || string(pass) != wantPass {
						_, _ = c.Write([]byte{0x01, 0x01})
						return
					}
					_, _ = c.Write([]byte{0x01, 0x00})
				} else {
					_, _ = c.Write([]byte{0x05, 0x00})
				}

				var reqHead [4]byte
				if _, err := io.ReadFull(c, reqHead[:]); err != nil || reqHead[0] != 0x05 || reqHead[1] != 0x01 {
					return
				}
				var host string
				switch reqHead[3] {
				case 0x01:
					var ip [4]byte
					if _, err := io.ReadFull(c, ip[:]); err != nil {
						return
					}
					host = net.IP(ip[:]).String()
				case 0x03:
					var l [1]byte
					if _, err := io.ReadFull(c, l[:]); err != nil {
						return
					}
					b := make([]byte, l[0])
					if _, err := io.ReadFull(c, b); err != nil {
						return
					}
					host = string(b)
				default:
					return
				}
				var portBuf [2]byte
				if _, err := io.ReadFull(c, portBuf[:]); err != nil {
					return
				}
				port := binary.BigEndian.Uint16(portBuf[:])

				upstream, err := net.DialTimeout("tcp", net.JoinHostPort(host, itoaPort(port)), 5*time.Second)
				if err != nil {
					_, _ = c.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
					return
				}
				defer upstream.Close()
				mu.Lock()
				count++
				mu.Unlock()
				if _, err := c.Write([]byte{0x05, 0x00, 0x00, 0x01, 0, 0, 0, 0, 0, 0}); err != nil {
					return
				}
				_ = c.SetDeadline(time.Time{})
				pipeBoth(c, c, upstream)
			}(clientConn)
		}
	}()

	return ln.Addr().String(), func() int {
		mu.Lock()
		defer mu.Unlock()
		return count
	}
}

func itoaPort(p uint16) string {
	if p == 0 {
		return "0"
	}
	var buf [5]byte
	i := len(buf)
	for p > 0 {
		i--
		buf[i] = byte('0' + p%10)
		p /= 10
	}
	return string(buf[i:])
}

func pipeBoth(c net.Conn, clientReader io.Reader, upstream net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(upstream, clientReader)
		if tc, ok := upstream.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(c, upstream)
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
	}()
	wg.Wait()
}

func useMockSubscribeServer(t *testing.T, addr string, tlsCfg *tls.Config) {
	t.Helper()
	origURL := appstoreSubscribeURLVar
	origTLS := appstoreSubscribeTLSConfig
	stopAllAppstoreSubscriptions()
	appstoreSubscribeURLVar = "wss://" + addr + "/pcyyb/subscribe"
	appstoreSubscribeTLSConfig = tlsCfg
	t.Cleanup(func() {
		stopAllAppstoreSubscriptions()
		appstoreSubscribeURLVar = origURL
		appstoreSubscribeTLSConfig = origTLS
	})
}

func TestAppstoreDeviceRegisterDirectAndViaAuthenticatedProxies(t *testing.T) {
	wsAddr, tlsCfg, frames := startMockSubscribeWSServer(t)
	useMockSubscribeServer(t, wsAddr, tlsCfg)
	stubMintPCQimei36(t)

	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	t.Setenv("ALL_PROXY", "")
	t.Setenv("all_proxy", "")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	// 1. 直连生成并登记
	devDirect, err := mintAppstoreDevice(context.Background(), appstoreDialOptions{Timeout: 10 * time.Second})
	if err != nil {
		t.Fatalf("direct register error = %v", err)
	}
	if !hex32RE.MatchString(devDirect.GUID) {
		t.Fatalf("direct device = %+v", devDirect)
	}

	// 2. 账号显式带鉴权 HTTP CONNECT 代理
	httpProxyAddr, httpProxyCalls := startMockHTTPConnectProxy(t, "alice", "s3cr3t")
	devHTTP, err := mintAppstoreDevice(context.Background(), appstoreDialOptions{
		ProxyValue: "http-connect://alice:s3cr3t@" + httpProxyAddr,
		Timeout:    10 * time.Second,
	})
	if err != nil {
		t.Fatalf("authenticated http-connect register error = %v", err)
	}
	if httpProxyCalls() != 1 || !hex32RE.MatchString(devHTTP.GUID) {
		t.Fatalf("http-connect proxy calls=%d dev=%+v", httpProxyCalls(), devHTTP)
	}

	// 3. 账号显式带鉴权 SOCKS5 代理
	socksAddr, socksCalls := startMockSOCKS5Proxy(t, "bob", "pw123")
	devSOCKS, err := mintAppstoreDevice(context.Background(), appstoreDialOptions{
		ProxyValue: "socks5://bob:pw123@" + socksAddr,
		Timeout:    10 * time.Second,
	})
	if err != nil {
		t.Fatalf("authenticated socks5 register error = %v", err)
	}
	if socksCalls() != 1 || !hex32RE.MatchString(devSOCKS.GUID) {
		t.Fatalf("socks5 proxy calls=%d dev=%+v", socksCalls(), devSOCKS)
	}

	// 4. 进程环境变量 HTTPS_PROXY 与 ALL_PROXY=socks5h://
	t.Setenv("HTTPS_PROXY", "http://alice:s3cr3t@"+httpProxyAddr)
	if _, err := mintAppstoreDevice(context.Background(), appstoreDialOptions{Timeout: 10 * time.Second}); err != nil {
		t.Fatalf("env HTTPS_PROXY register error = %v", err)
	}
	if httpProxyCalls() != 2 {
		t.Fatalf("expected env HTTPS_PROXY to use proxy (calls=%d)", httpProxyCalls())
	}

	// 5. NO_PROXY 命中时跳过环境变量代理直连
	t.Setenv("NO_PROXY", "127.0.0.1")
	if _, err := mintAppstoreDevice(context.Background(), appstoreDialOptions{Timeout: 10 * time.Second}); err != nil {
		t.Fatalf("NO_PROXY bypass register error = %v", err)
	}
	if httpProxyCalls() != 2 {
		t.Fatalf("expected NO_PROXY to skip proxy, got calls=%d", httpProxyCalls())
	}

	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("NO_PROXY", "")
	t.Setenv("ALL_PROXY", "socks5h://bob:pw123@"+socksAddr)
	if _, err := mintAppstoreDevice(context.Background(), appstoreDialOptions{Timeout: 10 * time.Second}); err != nil {
		t.Fatalf("env ALL_PROXY socks5h register error = %v", err)
	}
	if socksCalls() != 2 {
		t.Fatalf("expected env ALL_PROXY socks5h to use proxy (calls=%d)", socksCalls())
	}

	var gotFrames []recordedRegisterFrame
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		gotFrames = frames()
		if len(gotFrames) >= 18 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(gotFrames) != 18 {
		t.Fatalf("recorded frame count = %d, want 18 (6 connections x register+ping+attribute)", len(gotFrames))
	}
	for i, f := range gotFrames {
		switch i % 3 {
		case 0:
			// type=1 登记帧。
			if f.Opcode != wsOpcodeText || f.Type != 1 || f.Qimei == "" {
				t.Fatalf("frame[%d] = %+v, want text type=1 register with qimei36", i, f)
			}
		case 1:
			// type=2 心跳帧。
			if f.Opcode != wsOpcodePing || f.Type != 2 {
				t.Fatalf("frame[%d] = %+v, want ping type=2 heartbeat", i, f)
			}
		case 2:
			// type=5 设备属性帧。
			if f.Opcode != wsOpcodeText || f.Type != 5 {
				t.Fatalf("frame[%d] = %+v, want text type=5 attribute", i, f)
			}
		}
		if !hex32RE.MatchString(f.GUID) {
			t.Fatalf("frame[%d] = %+v, want valid guid", i, f)
		}
	}
}

func TestNormalizeEnvSubscribeProxyAndNoProxy(t *testing.T) {
	cases := []struct {
		raw     string
		want    string
		wantErr bool
	}{
		{raw: "127.0.0.1:7890", want: "http-connect://127.0.0.1:7890"},
		{raw: "http://proxy.local", want: "http-connect://proxy.local:80"},
		{raw: "http://u:p@10.0.0.2:8080", want: "http-connect://u:p@10.0.0.2:8080"},
		{raw: "socks5h://bob:pw@127.0.0.1", want: "socks5://bob:pw@127.0.0.1:1080"},
		{raw: "https://proxy.local:8443", wantErr: true},
	}
	for _, tc := range cases {
		got, err := normalizeEnvSubscribeProxy(tc.raw)
		if (err != nil) != tc.wantErr {
			t.Fatalf("normalizeEnvSubscribeProxy(%q) err=%v wantErr=%v", tc.raw, err, tc.wantErr)
		}
		if !tc.wantErr && got != tc.want {
			t.Fatalf("normalizeEnvSubscribeProxy(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	if !hostMatchesNoProxy("yybadaccessuse.3g.qq.com", "foo.com, .3g.qq.com") {
		t.Fatal("expected suffix .3g.qq.com to match")
	}
	if !hostMatchesNoProxy("127.0.0.1", "localhost,127.0.0.1:8080") {
		t.Fatal("expected 127.0.0.1:8080 entry to match host 127.0.0.1")
	}
	if hostMatchesNoProxy("yybadaccessuse.3g.qq.com", "qq.cn,10.0.0.1") {
		t.Fatal("unexpected NO_PROXY match")
	}
}
