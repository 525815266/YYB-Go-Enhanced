package protocol

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"yyb_go/internal/oauth"
)

func oauthResultForTest(t *testing.T, appID, redirectURI, scope, state string) oauth.Result {
	t.Helper()
	result, err := oauth.Build(oauth.Request{AppID: appID, RedirectURI: redirectURI, Scope: scope, State: state})
	if err != nil {
		t.Fatalf("oauth build: %v", err)
	}
	return result
}

func TestBuildH5OAuthRequestWire(t *testing.T) {
	request := buildH5OAuthRequest("https://open.weixin.qq.com/connect/oauth2/authorize?appid=wx1234")
	base := pbLen(1, nil)
	base = append(base, pbVar(2, 0)...)
	base = append(base, pbLen(3, nil)...)
	base = append(base, pbVar(4, 0)...)
	base = append(base, pbLen(5, []byte("Windows"))...)
	base = append(base, pbVar(6, 0)...)
	body := pbLen(1, base)
	body = append(body, pbLen(2, []byte("https://open.weixin.qq.com/connect/oauth2/authorize?appid=wx1234"))...)
	body = append(body, pbLen(3, nil)...)
	body = append(body, pbVar(4, 4)...)
	if string(request) != string(body) {
		t.Fatal("oauth_authorize request wire changed")
	}
	fields, err := parseH5OAuthFields(body)
	if err != nil {
		t.Fatalf("self-parsed request rejected: %v", err)
	}
	if got := string(fields[2].b); got != "https://open.weixin.qq.com/connect/oauth2/authorize?appid=wx1234" {
		t.Fatalf("authorize URL field mismatch: %s", got)
	}
}

func TestParseH5OAuthResultCallbackValidation(t *testing.T) {
	callback := "https://example.com/login?tenant=one"
	location := "https://example.com/login?tenant=one&code=issued&state=expected"
	for _, tc := range []struct {
		name, got, state string
		ok               bool
	}{
		{"matching", location, "expected", true},
		{"wrong host", "https://other.example/login?tenant=one&code=x&state=expected", "expected", false},
		{"wrong path", "https://example.com/other?tenant=one&code=x&state=expected", "expected", false},
		{"wrong state", location, "other", false},
		{"duplicate state", callback + "&code=x&state=expected&state=other", "expected", false},
		{"missing code", callback + "&state=expected", "expected", false},
		{"empty code", callback + "&code=&state=expected", "expected", false},
		{"changed callback query", "https://example.com/login?tenant=two&code=x&state=expected", "expected", false},
		{"fragment", callback + "&code=x&state=expected#unexpected", "expected", false},
		{"user info", "https://user@example.com/login?tenant=one&code=x&state=expected", "expected", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, err := h5OAuthCallbackCode(tc.got, callback, tc.state)
			if tc.ok != (err == nil && code == "issued") {
				t.Fatalf("callback validation mismatch: code=%q err=%v", code, err)
			}
		})
	}
}

func TestParseH5OAuthResultRequiresExplicitBusinessStatus(t *testing.T) {
	callback := "https://example.com/login"
	location := "https://example.com/login?code=issued&state=expected"
	encoded := pbLen(6, []byte(location))
	if _, err := parseH5OAuthResult(encoded, callback, "expected", 0); err == nil || !strings.Contains(err.Error(), "business status") {
		t.Fatalf("location without explicit status accepted: %v", err)
	}
	accepted := append(pbLen(1, pbVar(1, 0)), encoded...)
	code, err := parseH5OAuthResult(accepted, callback, "expected", 0)
	if err != nil || code != "issued" {
		t.Fatalf("explicit zero status rejected: code=%q err=%v", code, err)
	}
}

func TestParseH5OAuthResultBusinessRejection(t *testing.T) {
	callback := "https://example.com/login"
	location := "https://example.com/login?code=issued&state=expected"
	payload := pbLen(1, pbVar(1, 10004))
	payload = append(payload, pbLen(6, []byte(location))...)
	code, err := parseH5OAuthResult(payload, callback, "expected", 0)
	var rejected *ErrH5OAuthBusinessRejected
	if code != "" || !errors.As(err, &rejected) || rejected.Ret != 10004 {
		t.Fatalf("expected business rejection 10004, got code=%q err=%v", code, err)
	}
}

func TestParseH5OAuthResultNestedCallback(t *testing.T) {
	callback := "https://example.com/login"
	location := "https://example.com/login?code=nested&state=expected"
	inner := append(pbLen(1, pbVar(1, 0)), pbLen(6, []byte(location))...)
	outer := pbLen(3, inner)
	code, err := parseH5OAuthResult(outer, callback, "expected", 0)
	if err != nil || code != "nested" {
		t.Fatalf("nested callback not found: code=%q err=%v", code, err)
	}
}

func TestParseH5OAuthResultRejectsGarbage(t *testing.T) {
	if _, err := parseH5OAuthResult([]byte{0x0a, 0x20, 0x01}, "https://example.com/login", "expected", 0); err == nil {
		t.Fatal("truncated payload accepted")
	}
	if _, err := parseH5OAuthResult(nil, "https://example.com/login", "expected", 0); err == nil {
		t.Fatal("empty payload accepted")
	}
}

func TestH5OAuthRedirectRef(t *testing.T) {
	result := oauthResultForTest(t, "wx1234567890abcdef", "https://example.com/login?tenant=one", "snsapi_base", "fixed")
	ref, err := h5OAuthRedirectRef(result)
	if err != nil {
		t.Fatalf("redirect ref: %v", err)
	}
	if ref != "https://example.com/login?tenant=one" {
		t.Fatalf("redirect ref mismatch: %s", ref)
	}
}

func TestH5A8KeyFullURLSchemeValidation(t *testing.T) {
	buildReply := func(full string) []byte {
		out := pbLen(1, pbVar(1, 0))
		return append(out, pbLen(2, []byte(full))...)
	}
	for _, tc := range []struct {
		name     string
		full     string
		callback string
		state    string
		wantOK   bool
	}{
		{
			name:     "accepts matching http callback",
			full:     "http://example.com/h5/index?code=abc123&state=STATE",
			callback: "http://example.com/h5/index",
			state:    "STATE",
			wantOK:   true,
		},
		{
			name:     "accepts matching https callback",
			full:     "https://example.com/h5/index?code=abc123&state=STATE",
			callback: "https://example.com/h5/index",
			state:    "STATE",
			wantOK:   true,
		},
		{
			name:     "accepts https weixin authorize",
			full:     "https://open.weixin.qq.com/connect/oauth2/authorize?state=STATE",
			callback: "http://example.com/h5/index",
			state:    "STATE",
			wantOK:   true,
		},
		{
			name:     "rejects http weixin authorize",
			full:     "http://open.weixin.qq.com/connect/oauth2/authorize?state=STATE",
			callback: "http://example.com/h5/index",
			state:    "STATE",
			wantOK:   false,
		},
		{
			name:     "rejects scheme downgrade from https callback",
			full:     "http://example.com/h5/index?code=abc123&state=STATE",
			callback: "https://example.com/h5/index",
			state:    "STATE",
			wantOK:   false,
		},
		{
			name:     "rejects unsupported scheme",
			full:     "ftp://example.com/h5/index?code=abc123&state=STATE",
			callback: "ftp://example.com/h5/index",
			state:    "STATE",
			wantOK:   false,
		},
		{
			name:     "rejects userinfo",
			full:     "http://user@example.com/h5/index?code=abc123&state=STATE",
			callback: "http://example.com/h5/index",
			state:    "STATE",
			wantOK:   false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := h5A8KeyFullURL(buildReply(tc.full), tc.state, tc.callback)
			if tc.wantOK && (err != nil || got != tc.full) {
				t.Fatalf("h5A8KeyFullURL() = (%q, %v), want (%q, nil)", got, err, tc.full)
			}
			if !tc.wantOK && err == nil {
				t.Fatalf("h5A8KeyFullURL() unexpectedly accepted %q", tc.full)
			}
		})
	}
}

func TestH5A8KeyAuthorizeWebUsesAccountProxyAndWindowsUA(t *testing.T) {
	var seenUA atomic.Value
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenUA.Store(r.Header.Get("User-Agent"))
		http.Redirect(w, r, "http://callback.example/h5?code=a8code&state=STATE", http.StatusFound)
	}))
	defer target.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var tunnels atomic.Int32
	go func() {
		for {
			clientConn, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			go func(cc net.Conn) {
				defer cc.Close()
				br := bufio.NewReader(cc)
				reqLine, rerr := br.ReadString('\n')
				if rerr != nil {
					return
				}
				fields := strings.Fields(reqLine)
				if len(fields) < 2 || fields[0] != "CONNECT" {
					return
				}
				for {
					line, lerr := br.ReadString('\n')
					if lerr != nil {
						return
					}
					if line == "\r\n" || line == "\n" {
						break
					}
				}
				upConn, derr := net.Dial("tcp", fields[1])
				if derr != nil {
					_, _ = cc.Write([]byte("HTTP/1.1 502 Bad Gateway\r\n\r\n"))
					return
				}
				defer upConn.Close()
				tunnels.Add(1)
				_, _ = cc.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
				done := make(chan struct{})
				go func() {
					defer close(done)
					buf := make([]byte, 4096)
					for {
						n, err := br.Read(buf)
						if n > 0 {
							if _, werr := upConn.Write(buf[:n]); werr != nil {
								return
							}
						}
						if err != nil {
							return
						}
					}
				}()
				buf := make([]byte, 4096)
				for {
					n, err := upConn.Read(buf)
					if n > 0 {
						if _, werr := cc.Write(buf[:n]); werr != nil {
							break
						}
					}
					if err != nil {
						break
					}
				}
				<-done
			}(clientConn)
		}
	}()

	p := NewPool(DefaultConfig(), nil)
	auth := oauth.Result{Scope: "snsapi_base", State: "STATE"}
	code, err := p.h5A8KeyAuthorizeWeb(context.Background(), target.URL+"/connect/oauth2/authorize?state=STATE", auth, "http://callback.example/h5", "http-connect://"+ln.Addr().String(), false)
	if err != nil {
		t.Fatalf("h5A8KeyAuthorizeWeb() error = %v", err)
	}
	if code != "a8code" {
		t.Fatalf("code = %q, want %q", code, "a8code")
	}
	if tunnels.Load() != 1 {
		t.Fatalf("expected 1 proxy tunnel, got %d", tunnels.Load())
	}
	ua, _ := seenUA.Load().(string)
	if ua != h5A8KeyUserAgent || !strings.Contains(ua, "WindowsWechat") || !strings.Contains(ua, "MicroMessenger") || strings.Contains(ua, "iPhone") {
		t.Fatalf("unexpected User-Agent: %q", ua)
	}

	// Invalid proxy configuration must fail closed without falling back to direct.
	if _, err := p.h5A8KeyAuthorizeWeb(context.Background(), target.URL+"/connect/oauth2/authorize?state=STATE", auth, "http://callback.example/h5", "ftp://127.0.0.1:9999", true); err == nil {
		t.Fatal("invalid proxy scheme unexpectedly succeeded")
	}
	if got := tunnels.Load(); got != 1 {
		t.Fatalf("proxy tunnel count changed on invalid proxy: %d", got)
	}
	if _, err := p.h5A8KeyAuthorizeWeb(context.Background(), target.URL+"/connect/oauth2/authorize?state=STATE", auth, "http://callback.example/h5", fmt.Sprintf("socks5://127.0.0.1:1"), false); err == nil {
		t.Fatal("unreachable proxy unexpectedly fell back to direct")
	}
}

func TestPoolH5A8KeyFallbackSwitch(t *testing.T) {
	defPool := NewPool(DefaultConfig(), nil)
	if !defPool.H5A8KeyFallbackEnabled() {
		t.Fatal("default H5 A8Key fallback should be enabled")
	}
	defPool.SetH5A8KeyFallbackEnabled(false)
	if defPool.H5A8KeyFallbackEnabled() {
		t.Fatal("SetH5A8KeyFallbackEnabled(false) did not disable fallback")
	}
	defPool.SetH5A8KeyFallbackEnabled(true)
	if !defPool.H5A8KeyFallbackEnabled() {
		t.Fatal("SetH5A8KeyFallbackEnabled(true) did not re-enable fallback")
	}
	cfg := DefaultConfig()
	cfg.DisableH5A8KeyFallback = true
	disabledPool := NewPool(cfg, nil)
	if disabledPool.H5A8KeyFallbackEnabled() {
		t.Fatal("DisableH5A8KeyFallback=true should initialize fallback disabled")
	}
}
