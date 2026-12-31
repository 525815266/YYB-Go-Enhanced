package qr

import (
	"bufio"
	"context"
	"crypto/sha1"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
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

func TestSyzsAttributePayloadMatchesOfficialShape(t *testing.T) {
	const guid = "aaaaaaaa000040008000000000000001"
	const qimei = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	ts := time.Unix(1797316438, 0)
	raw := syzsAttributePayload(guid, qimei, ts)
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &top); err != nil {
		t.Fatalf("payload is not JSON: %v", err)
	}
	var wa struct {
		Opcode byte    `json:"-"`
		GUID   string  `json:"guid"`
		Type   float64 `json:"type"`
	}
	if err := json.Unmarshal([]byte(raw), &wa); err != nil {
		t.Fatal(err)
	}
	if wa.GUID != guid || wa.Type != 5 {
		t.Fatalf("top-level = %+v, want guid and type 5", wa)
	}
	var attr struct {
		EnvInfo struct {
			GUID           string `json:"guid"`
			Qimei          string `json:"qimei"`
			AndrowsVersion string `json:"androws_version"`
			YYBOpenTime    int64  `json:"yyb_open_time"`
		} `json:"env_info"`
		ExtInfo struct {
			CmdAttr string `json:"cmd_attr"`
		} `json:"ext_info"`
		Installed []any `json:"installed_game_list"`
		Running   []any `json:"running_game_list"`
	}
	if err := json.Unmarshal(top["attr"], &attr); err != nil {
		t.Fatal(err)
	}
	if attr.EnvInfo.GUID != guid || attr.EnvInfo.Qimei != qimei || attr.EnvInfo.AndrowsVersion != "6.10.7110.578" {
		t.Fatalf("env_info = %+v", attr.EnvInfo)
	}
	if attr.EnvInfo.YYBOpenTime != ts.Unix() || attr.ExtInfo.CmdAttr != `{"window_status":"1"}` {
		t.Fatalf("ext/open time not mirrored: %+v", attr)
	}
	if len(attr.Installed) != 0 || len(attr.Running) != 0 {
		t.Fatalf("game lists must be empty, got %v %v", attr.Installed, attr.Running)
	}
	if _, ok := top["openid"]; ok {
		t.Fatal("pre-login attribute frame must not carry openid")
	}
}

type syzsMockFrame struct {
	Opcode  byte
	Payload []byte
}

func startMockSyzsSubscribeServer(t *testing.T) (addr string, clientTLS *tls.Config, header func() http.Header, frames func() []syzsMockFrame) {
	t.Helper()
	seed := httptest.NewTLSServer(http.NotFoundHandler())
	cert := seed.Certificate()
	certs := seed.TLS.Certificates
	seed.Close()

	pool := x509.NewCertPool()
	pool.AddCert(cert)
	clientTLS = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}

	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: certs, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatalf("tls.Listen() error = %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var (
		mu     sync.Mutex
		got    []syzsMockFrame
		gotHdr http.Header
	)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(5 * time.Second))
				br := bufio.NewReader(c)
				req, err := http.ReadRequest(br)
				if err != nil {
					return
				}
				if req.URL.Path != "/syzs/subscribe" {
					_, _ = io.WriteString(c, "HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\n\r\n")
					return
				}
				mu.Lock()
				gotHdr = req.Header.Clone()
				mu.Unlock()
				key := req.Header.Get("Sec-WebSocket-Key")
				sum := sha1.Sum([]byte(key + websocketGUID))
				resp := "HTTP/1.1 101 Switching Protocols\r\n" +
					"Upgrade: websocket\r\n" +
					"Connection: Upgrade\r\n" +
					"Sec-WebSocket-Accept: " + base64.StdEncoding.EncodeToString(sum[:]) + "\r\n\r\n"
				if _, err := io.WriteString(c, resp); err != nil {
					return
				}
				_ = c.SetDeadline(time.Time{})
				for {
					opcode, payload, err := readMaskedWSFrame(br)
					if err != nil {
						return
					}
					mu.Lock()
					got = append(got, syzsMockFrame{Opcode: opcode, Payload: append([]byte(nil), payload...)})
					mu.Unlock()
					if opcode == wsOpcodePing {
						if _, err := c.Write([]byte{0x8a, 0x00}); err != nil {
							return
						}
					}
					mockAckRegister(c, payload)
				}
			}(conn)
		}
	}()
	return ln.Addr().String(), clientTLS, func() http.Header {
			mu.Lock()
			defer mu.Unlock()
			return gotHdr.Clone()
		}, func() []syzsMockFrame {
			mu.Lock()
			defer mu.Unlock()
			return append([]syzsMockFrame(nil), got...)
		}
}

func TestResolveGameAssistDeviceSendsPingThenAttributeFrame(t *testing.T) {
	wsAddr, tlsCfg, headers, frames := startMockSyzsSubscribeServer(t)
	stopAllAppstoreSubscriptions()
	origURL, origTLS := syzsSubscribeURLVar, appstoreSubscribeTLSConfig
	syzsSubscribeURLVar = "wss://" + wsAddr + "/syzs/subscribe"
	appstoreSubscribeTLSConfig = tlsCfg
	t.Cleanup(func() {
		stopAllAppstoreSubscriptions()
		syzsSubscribeURLVar = origURL
		appstoreSubscribeTLSConfig = origTLS
	})
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	t.Setenv("ALL_PROXY", "")
	t.Setenv("all_proxy", "")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	stubMintPCQimei36(t)
	dev, err := resolveGameAssistDevice(context.Background(), "", "", appstoreDialOptions{Timeout: 3 * time.Second}, true, false)
	if err != nil {
		t.Fatalf("resolveGameAssistDevice() error = %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	var got []syzsMockFrame
	for time.Now().Before(deadline) {
		got = frames()
		if len(got) >= 3 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(got) < 3 {
		t.Fatalf("recorded frames = %d, want register(type=1) + ping(type=2) + attribute text(type=5)", len(got))
	}
	if got[0].Opcode != wsOpcodeText || got[1].Opcode != wsOpcodePing || got[2].Opcode != wsOpcodeText {
		t.Fatalf("opcodes = 0x%x,0x%x,0x%x want 0x1(register),0x9(ping),0x1(attr)", got[0].Opcode, got[1].Opcode, got[2].Opcode)
	}
	var register struct {
		GUID  string  `json:"guid"`
		Type  float64 `json:"type"`
		Qimei string  `json:"qimei36"`
	}
	if err := json.Unmarshal(got[0].Payload, &register); err != nil || register.GUID != dev.GUID || register.Type != 1 {
		t.Fatalf("register payload = %s (err=%v)", got[0].Payload, err)
	}
	if register.Qimei != "" && register.Qimei != dev.Qimei36 {
		t.Fatalf("register qimei36 = %q, want %q (identity must match callback cookie)", register.Qimei, dev.Qimei36)
	}
	var ping struct {
		GUID string  `json:"guid"`
		Type float64 `json:"type"`
	}
	if err := json.Unmarshal(got[1].Payload, &ping); err != nil || ping.GUID != dev.GUID || ping.Type != 2 {
		t.Fatalf("ping payload = %s (err=%v)", got[1].Payload, err)
	}
	var attr struct {
		GUID string  `json:"guid"`
		Type float64 `json:"type"`
		Attr struct {
			EnvInfo struct {
				GUID  string `json:"guid"`
				Qimei string `json:"qimei"`
			} `json:"env_info"`
		} `json:"attr"`
	}
	if err := json.Unmarshal(got[2].Payload, &attr); err != nil || attr.GUID != dev.GUID || attr.Type != 5 {
		t.Fatalf("attribute payload = %s (err=%v)", got[2].Payload, err)
	}
	if attr.Attr.EnvInfo.GUID != dev.GUID || attr.Attr.EnvInfo.Qimei != dev.Qimei36 {
		t.Fatalf("attribute identity mismatch: %+v vs %+v", attr.Attr.EnvInfo, dev)
	}
	if ua := headers().Get("User-Agent"); ua == "" || !strings.Contains(ua, "SYZSAppClient/6.10") {
		t.Fatalf("subscribe handshake UA = %q, want SYZSAppClient CEF UA", ua)
	}
}
