package qr

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"yyb_go/internal/protocol"
)

var hex36RE = regexp.MustCompile(`^[0-9a-f]{36}$`)
var hex32RE = regexp.MustCompile(`^[0-9a-f]{32}$`)

func assertCallbackIdentityHeaders(t *testing.T, r *http.Request, wantState string) string {
	t.Helper()
	if ua := r.Header.Get("User-Agent"); !strings.Contains(ua, "YYBAppClient/") {
		t.Fatalf("callback User-Agent = %q, want YYBAppClient/<version>", ua)
	}
	if ref := r.Header.Get("Referer"); ref != appstoreReferer {
		t.Fatalf("callback Referer = %q, want %q", ref, appstoreReferer)
	}
	if gotState := r.URL.Query().Get("state"); gotState != wantState {
		t.Fatalf("callback query state = %q, want %q", gotState, wantState)
	}
	guidCk, err := r.Cookie("guid")
	if err != nil || guidCk.Value != wantState {
		t.Fatalf("callback guid cookie = %v (err=%v), want %q", guidCk, err, wantState)
	}
	qimeiCk, err := r.Cookie("qimei36")
	if err != nil || !hex36RE.MatchString(qimeiCk.Value) {
		t.Fatalf("callback qimei36 cookie = %v (err=%v), want 36-char lowercase hex", qimeiCk, err)
	}
	return qimeiCk.Value
}

func appstoreFixture(t *testing.T, rt roundTripFunc) (*Client, *Session) {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	hc := &http.Client{Jar: jar, Transport: rt}
	return &Client{loginBuffers: protocol.NewLoginBufferClientWithHTTPClient(hc, time.Second)},
		&Session{Product: "appstore", AuthorizeCode: "private-test-code", State: "test-session", HTTPClient: hc, Jar: jar}
}

func TestAppstoreOAuthSessionState(t *testing.T) {
	registered := stubAppstoreRegister(t)
	previous := ""
	for _, product := range []string{"", "appstore"} {
		raw, err := OAuthURL(product)
		if err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		state := u.Query().Get("state")
		if len(state) != 32 || state == previous || u.Query().Get("redirect_uri") != OAuthRedirectURI || !strings.Contains(raw, url.QueryEscape(OAuthRedirectURI)) {
			t.Fatal("invalid state or nested redirect encoding")
		}
		previous = state
	}
	if len(registered()) != 2 {
		t.Fatalf("registered count = %d, want 2", len(registered()))
	}
}

func TestAppstoreCallbackFailureIsFinal(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   string
	}{{0, "网络"}, {403, "HTTP 403"}, {200, "Cookie"}} {
		t.Run(tc.want, func(t *testing.T) {
			calls := 0
			c, s := appstoreFixture(t, func(r *http.Request) (*http.Response, error) {
				calls++
				if tc.status == 0 {
					return nil, context.DeadlineExceeded
				}
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader("private-body"))}, nil
			})
			for i := 0; i < 2; i++ {
				_, err := c.GetLoginBuffer(context.Background(), s)
				if err == nil || strings.Contains(err.Error(), "private-") || !strings.Contains(err.Error(), tc.want) {
					t.Error("incorrect or unsafe callback error")
				}
			}
			if calls != 1 || s.Credentials != nil || s.LoginBuffer != "" {
				t.Fatalf("callback attempts=%d or partial login", calls)
			}
			if poll, err := c.PollQRCode(context.Background(), s); !errors.As(err, new(*AppstoreCallbackError)) || poll.Code != "" || calls != 1 {
				t.Fatal("failed callback still reported as authorized")
			}
		})
	}
}

func TestQuickAppstoreTicketTimeoutAfterExchange(t *testing.T) {
	stubAppstoreRegister(t)
	callbacks, tickets := 0, 0
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			callbacks++
			return &http.Response{StatusCode: 200, Header: http.Header{"Set-Cookie": {"openid=test-id; Path=/", "accesstoken=test-token; Path=/"}}, Body: http.NoBody}, nil
		}
		tickets++
		if tickets == 1 {
			return nil, context.DeadlineExceeded
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"code":0,"ext_info":{"list_s":{"login_buffer":{"value":["test-ticket"]}}}}`))}, nil
	})
	c, _ := appstoreFixture(t, rt)
	c.transport = rt
	result, err := c.GetLoginBufferFromCode(context.Background(), "test-code", "test-state")
	if err != nil || result.LoginBuffer != "test-ticket" || callbacks != 1 || tickets != 2 {
		t.Fatalf("quick login: callbacks=%d tickets=%d err=%v", callbacks, tickets, err)
	}
}

func TestAppstoreRedirectedForbiddenIsNotReplayed(t *testing.T) {
	calls := 0
	c, s := appstoreFixture(t, func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return &http.Response{Request: r, StatusCode: 302, Header: http.Header{"Location": {"/finish?private-redirect"}}, Body: http.NoBody}, nil
		}
		return &http.Response{Request: r, StatusCode: 403, Body: http.NoBody}, nil
	})
	for i := 0; i < 2; i++ {
		_, err := c.GetLoginBuffer(context.Background(), s)
		var callback *AppstoreCallbackError
		if !errors.As(err, &callback) || !callback.Redirected || callback.Status != 403 || strings.Contains(err.Error(), "private-") {
			t.Fatal("expected sanitized rejection after redirect")
		}
	}
	if calls != 2 || s.Credentials != nil {
		t.Fatal("unexpected replay or partial save")
	}
}

func TestAppstoreBufferRetryDoesNotRepeatCallback(t *testing.T) {
	callbacks, tickets := 0, 0
	c, s := appstoreFixture(t, func(r *http.Request) (*http.Response, error) {
		if r.Method == "GET" {
			if r.URL.Query().Get("state") != "test-session" {
				t.Fatal("callback lost session state")
			}
			callbacks++
			return &http.Response{StatusCode: 200, Header: http.Header{"Set-Cookie": {"openid=test-id; Path=/", "accesstoken=test-token; Path=/"}}, Body: http.NoBody}, nil
		}
		tickets++
		if tickets == 1 {
			return &http.Response{StatusCode: 503, Body: http.NoBody}, nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"code":0,"ext_info":{"list_s":{"login_buffer":{"value":["test-ticket"]}}}}`))}, nil
	})
	if _, err := c.GetLoginBuffer(context.Background(), s); err == nil {
		t.Fatal("accepted failed ticket")
	}
	for i := 0; i < 2; i++ {
		result, err := c.GetLoginBuffer(context.Background(), s)
		if err != nil || result.LoginBuffer != "test-ticket" {
			t.Fatal("ticket recovery failed", err)
		}
	}
	if callbacks != 1 || tickets != 2 {
		t.Fatalf("callbacks=%d tickets=%d", callbacks, tickets)
	}
}

func TestAppstoreCallbackSendsClientIdentityHeadersAndCookies(t *testing.T) {
	seenGUIDs := map[string]bool{}
	seenQimeis := map[string]bool{}

	for i := 0; i < 2; i++ {
		state, err := randomHex(16)
		if err != nil {
			t.Fatal(err)
		}
		jar, err := cookiejar.New(nil)
		if err != nil {
			t.Fatal(err)
		}
		var rt roundTripFunc
		rt = func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/pc_yyb/pcyyb_oauth":
				qimei := assertCallbackIdentityHeaders(t, r, state)
				// guid 每会话独立，qimei36 要求非空。
				if seenGUIDs[state] {
					t.Fatalf("expected distinct guid per session: guid=%s", state)
				}
				if qimei == "" {
					t.Fatalf("expected non-empty qimei36 cookie")
				}
				seenGUIDs[state] = true
				seenQimeis[qimei] = true
				return &http.Response{
					Request:    r,
					StatusCode: http.StatusFound,
					Header: http.Header{
						"Location": {"https://static.pc.yyb.qq.com/login/login_result.html"},
						"Set-Cookie": {
							"openid=test-openid; Domain=.qq.com; Path=/",
							"accesstoken=test-access; Domain=.qq.com; Path=/",
							"refreshtoken=test-refresh; Domain=.qq.com; Path=/",
							"expires_in=7200; Domain=.qq.com; Path=/",
							"logintype=WX; Domain=.qq.com; Path=/",
						},
					},
					Body: http.NoBody,
				}, nil
			case "/login/login_result.html":
				if ck, _ := r.Cookie("guid"); ck != nil {
					t.Fatalf("unexpected guid cookie leaked on redirect: %v", ck)
				}
				return &http.Response{Request: r, StatusCode: http.StatusOK, Body: http.NoBody}, nil
			case "/pc_yyb_auth/pcyyb_get_wx_login_buffer_auth":
				return &http.Response{
					Request:    r,
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"code":0,"ext_info":{"list_s":{"login_buffer":{"value":["test-ticket"]}}}}`)),
				}, nil
			default:
				t.Fatalf("unexpected request URL: %s", r.URL.String())
				return nil, nil
			}
		}
		hc := &http.Client{Jar: jar, Transport: rt}
		c := &Client{loginBuffers: protocol.NewLoginBufferClientWithHTTPClient(hc, time.Second)}
		s := &Session{Product: "appstore", AuthorizeCode: "test-code", ClientGUID: state, State: state, HTTPClient: hc, Jar: jar}
		res, err := c.GetLoginBuffer(context.Background(), s)
		if err != nil {
			t.Fatalf("GetLoginBuffer() error = %v", err)
		}
		if res.LoginBuffer != "test-ticket" || res.Credentials.OpenID != "test-openid" || res.Credentials.AccessToken != "test-access" || res.Credentials.RefreshToken != "test-refresh" {
			t.Fatalf("unexpected result: %#v", res)
		}
	}
}

func TestCreateAppstoreSessionBindsGUIDAndQimei36(t *testing.T) {
	stubAppstoreRegister(t)
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if ua := r.Header.Get("User-Agent"); !strings.Contains(ua, "YYBAppClient/") {
			t.Fatalf("qrconnect User-Agent = %q, want YYBAppClient/<version>", ua)
		}
		return &http.Response{
			Request:    r,
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`<img src="/connect/qrcode/testuuid123">`)),
		}, nil
	})
	c := &Client{timeout: time.Second, transport: rt}
	sess, err := c.CreateSessionForProduct(context.Background(), "appstore")
	if err != nil {
		t.Fatalf("CreateSessionForProduct() error = %v", err)
	}
	if sess.WXUUID != "testuuid123" {
		t.Fatalf("WXUUID = %q, want testuuid123", sess.WXUUID)
	}
	if !hex32RE.MatchString(sess.State) || sess.ClientGUID != sess.State {
		t.Fatalf("State=%q ClientGUID=%q, want matching 32-char lowercase hex", sess.State, sess.ClientGUID)
	}
	if !hex36RE.MatchString(sess.Qimei36) {
		t.Fatalf("Qimei36=%q, want 36-char lowercase hex", sess.Qimei36)
	}
}

func TestQuickAppstoreLoginSendsRequiredCallbackHeaders(t *testing.T) {
	registered := stubAppstoreRegister(t)
	var gotState, gotGUIDCookie, gotQimei string
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			gotState = r.URL.Query().Get("state")
			if c, err := r.Cookie("guid"); err == nil {
				gotGUIDCookie = c.Value
			}
			gotQimei = assertCallbackIdentityHeaders(t, r, gotState)
			return &http.Response{
				Request:    r,
				StatusCode: http.StatusOK,
				Header:     http.Header{"Set-Cookie": {"openid=test-id; Path=/", "accesstoken=test-token; Path=/"}},
				Body:       http.NoBody,
			}, nil
		}
		return &http.Response{
			Request:    r,
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"code":0,"ext_info":{"list_s":{"login_buffer":{"value":["quick-ticket"]}}}}`)),
		}, nil
	})
	c := &Client{
		timeout:      time.Second,
		transport:    rt,
		loginBuffers: protocol.NewLoginBufferClientWithHTTPClient(&http.Client{Transport: rt}, time.Second),
	}
	res, err := c.GetLoginBufferFromCode(context.Background(), "quick-code", "browser-supplied-state")
	if err != nil {
		t.Fatalf("GetLoginBufferFromCode() error = %v", err)
	}
	if res.LoginBuffer != "quick-ticket" || !hex32RE.MatchString(gotState) || gotState == "browser-supplied-state" || gotGUIDCookie != gotState || !hex36RE.MatchString(gotQimei) {
		t.Fatalf("unexpected result: state=%q cookie=%q qimei=%q", gotState, gotGUIDCookie, gotQimei)
	}
	if res.Credentials.DeviceGUID != gotState {
		t.Fatalf("DeviceGUID = %q, want %q", res.Credentials.DeviceGUID, gotState)
	}

	const (
		bound      = "3fe3a92a0f5c32debd8dc2f8df1c2192"
		boundQimei = "a1b2c3d4e5f6a1b2c3d4e5f630001b2c3d4e" // PC 3000 型
	)
	resBound, err := c.GetLoginBufferFromCodeForProductDevice(context.Background(), "quick-code-2", "appstore", bound, bound, boundQimei)
	if err != nil {
		t.Fatalf("GetLoginBufferFromCodeForProductDevice() error = %v", err)
	}
	if gotState != bound || gotGUIDCookie != bound || resBound.Credentials.DeviceGUID != bound {
		t.Fatalf("bound device not reused: state=%q cookie=%q creds=%q", gotState, gotGUIDCookie, resBound.Credentials.DeviceGUID)
	}
	if len(registered()) != 1 {
		t.Fatalf("expected registration only for unbound quick login, got %d", len(registered()))
	}
}

func TestAppstoreCallback403DistinguishesBusinessCodes(t *testing.T) {
	for _, tc := range []struct {
		name             string
		body             string
		wantCode         int
		wantSubstr       string
		forbidSubstr     string
		wantDeviceReject bool
	}{
		{
			name:             "login risk -105",
			body:             `{"code":-105,"msg":"您的账号存在登录风险，暂时无法登录PC应用宝。","user_info":null,"ext_info":null}`,
			wantCode:         AppstoreCodeLoginRisk,
			wantSubstr:       "官方客户端",
			forbidSubstr:     "设备标识无效或未登记",
			wantDeviceReject: false,
		},
		{
			name:             "device no auth -107",
			body:             `{"code":-107,"msg":"RC_NO_AUTH_ERR","user_info":null,"ext_info":null}`,
			wantCode:         AppstoreCodeNoAuth,
			wantSubstr:       "设备标识无效或未登记",
			wantDeviceReject: true,
		},
		{
			name:             "string code -107",
			body:             `{"code":"-107","msg":"RC_NO_AUTH_ERR"}`,
			wantCode:         AppstoreCodeNoAuth,
			wantSubstr:       "code=-107",
			wantDeviceReject: true,
		},
		{
			name:             "params invalid -109",
			body:             `{"code":-109,"msg":"RC_PARAMS_INVALID"}`,
			wantCode:         AppstoreCodeParamsInvalid,
			wantSubstr:       "回调参数被拒绝",
			forbidSubstr:     "设备标识无效或未登记",
			wantDeviceReject: false,
		},
		{
			name:             "unknown code never leaks raw msg",
			body:             `{"code":-999,"msg":"private-secret-leak"}`,
			wantCode:         -999,
			wantSubstr:       "code=-999",
			forbidSubstr:     "private-",
			wantDeviceReject: false,
		},
		{
			name:             "empty body does not identify a device rejection",
			body:             "",
			wantCode:         0,
			wantSubstr:       "原因未确认",
			forbidSubstr:     "设备标识",
		},
		{
			name:         "oversized response with valid prefix",
			body:         `{"code":-107}` + strings.Repeat(" ", 16<<10),
			wantSubstr:   "原因未确认",
			forbidSubstr: "设备标识",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, s := appstoreFixture(t, func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					Request:    r,
					StatusCode: http.StatusForbidden,
					Body:       io.NopCloser(strings.NewReader(tc.body)),
				}, nil
			})
			_, err := c.GetLoginBuffer(context.Background(), s)
			var cbErr *AppstoreCallbackError
			if !errors.As(err, &cbErr) {
				t.Fatalf("err = %v, want *AppstoreCallbackError", err)
			}
			if cbErr.Status != http.StatusForbidden || cbErr.Code != tc.wantCode {
				t.Fatalf("cbErr = %+v, want Status=403 Code=%d", cbErr, tc.wantCode)
			}
			if cbErr.IsDeviceRejection() != tc.wantDeviceReject {
				t.Fatalf("IsDeviceRejection() = %v, want %v", cbErr.IsDeviceRejection(), tc.wantDeviceReject)
			}
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("err.Error() = %q, want substring %q", err.Error(), tc.wantSubstr)
			}
			if tc.forbidSubstr != "" && strings.Contains(err.Error(), tc.forbidSubstr) {
				t.Fatalf("err.Error() = %q, must not contain %q", err.Error(), tc.forbidSubstr)
			}
			for _, banned := range []string{"换号", "换代理", "其他渠道"} {
				if strings.Contains(err.Error(), banned) {
					t.Fatalf("err.Error() = %q, must not suggest %q", err.Error(), banned)
				}
			}
		})
	}
}

type failingReadCloser struct {
	data []byte
	done bool
}

func (f *failingReadCloser) Read(p []byte) (int, error) {
	if !f.done && len(f.data) > 0 {
		f.done = true
		n := copy(p, f.data)
		return n, errors.New("stream interrupted")
	}
	return 0, errors.New("stream interrupted")
}

func (f *failingReadCloser) Close() error { return nil }

func TestAppstoreCallbackErrorLoggingAndCodeScope(t *testing.T) {
	captureLogs := func(t *testing.T, fn func()) string {
		t.Helper()
		var buf bytes.Buffer
		orig := log.Writer()
		log.SetOutput(&buf)
		t.Cleanup(func() { log.SetOutput(orig) })
		fn()
		return buf.String()
	}

	t.Run("direct 403 logs structured status and code without response body", func(t *testing.T) {
		var gotErr error
		logs := captureLogs(t, func() {
			c, s := appstoreFixture(t, func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					Request:    r,
					StatusCode: http.StatusForbidden,
					Body:       io.NopCloser(strings.NewReader(`{"code":-105,"msg":"private-secret-body"}`)),
				}, nil
			})
			_, gotErr = c.GetLoginBuffer(context.Background(), s)
		})
		var cbErr *AppstoreCallbackError
		if !errors.As(gotErr, &cbErr) || cbErr.Status != http.StatusForbidden || cbErr.Code != AppstoreCodeLoginRisk || cbErr.Redirected {
			t.Fatalf("gotErr = %v, want direct 403 code=-105", gotErr)
		}
		if strings.Contains(logs, "private-") {
			t.Fatalf("logs leaked response body: %s", logs)
		}
		for _, want := range []string{"HTTP 403", "code=-105", "redirected=false"} {
			if !strings.Contains(logs, want) {
				t.Fatalf("logs = %q, want %q", logs, want)
			}
		}
	})

	t.Run("redirected 403 ignores body code and does not log body", func(t *testing.T) {
		var gotErr error
		logs := captureLogs(t, func() {
			calls := 0
			c, s := appstoreFixture(t, func(r *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return &http.Response{
						Request:    r,
						StatusCode: http.StatusFound,
						Header:     http.Header{"Location": {"/finish"}},
						Body:       http.NoBody,
					}, nil
				}
				return &http.Response{
					Request:    r,
					StatusCode: http.StatusForbidden,
					Body:       io.NopCloser(strings.NewReader(`{"code":-105,"msg":"private-redirect-body"}`)),
				}, nil
			})
			_, gotErr = c.GetLoginBuffer(context.Background(), s)
		})
		var cbErr *AppstoreCallbackError
		if !errors.As(gotErr, &cbErr) || cbErr.Status != http.StatusForbidden || !cbErr.Redirected || cbErr.Code != 0 {
			t.Fatalf("gotErr = %v (cbErr=%+v), want redirected 403 with Code=0", gotErr, cbErr)
		}
		if strings.Contains(gotErr.Error(), "code=") || strings.Contains(gotErr.Error(), "private-") {
			t.Fatalf("err.Error() = %q, unexpected code or body leak", gotErr.Error())
		}
		if strings.Contains(logs, "private-") || !strings.Contains(logs, "code=0") || !strings.Contains(logs, "redirected=true") {
			t.Fatalf("unexpected logs: %s", logs)
		}
	})

	t.Run("direct 502 ignores body code and does not log body", func(t *testing.T) {
		var gotErr error
		logs := captureLogs(t, func() {
			c, s := appstoreFixture(t, func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					Request:    r,
					StatusCode: http.StatusBadGateway,
					Body:       io.NopCloser(strings.NewReader(`{"code":-105,"msg":"private-gateway-body"}`)),
				}, nil
			})
			_, gotErr = c.GetLoginBuffer(context.Background(), s)
		})
		var cbErr *AppstoreCallbackError
		if !errors.As(gotErr, &cbErr) || cbErr.Status != http.StatusBadGateway || cbErr.Code != 0 || cbErr.Redirected {
			t.Fatalf("gotErr = %v (cbErr=%+v), want direct 502 with Code=0", gotErr, cbErr)
		}
		if strings.Contains(gotErr.Error(), "code=") || strings.Contains(gotErr.Error(), "private-") {
			t.Fatalf("err.Error() = %q, unexpected code or body leak", gotErr.Error())
		}
		if strings.Contains(logs, "private-") || !strings.Contains(logs, "HTTP 502") || !strings.Contains(logs, "code=0") {
			t.Fatalf("unexpected logs: %s", logs)
		}
	})

	t.Run("direct 403 read error ignores partial body code", func(t *testing.T) {
		var gotErr error
		logs := captureLogs(t, func() {
			c, s := appstoreFixture(t, func(r *http.Request) (*http.Response, error) {
				return &http.Response{
					Request:    r,
					StatusCode: http.StatusForbidden,
					Body:       &failingReadCloser{data: []byte(`{"code":-105,"msg":"private-partial"}`)},
				}, nil
			})
			_, gotErr = c.GetLoginBuffer(context.Background(), s)
		})
		var cbErr *AppstoreCallbackError
		if !errors.As(gotErr, &cbErr) || cbErr.Status != http.StatusForbidden || cbErr.Code != 0 {
			t.Fatalf("gotErr = %v (cbErr=%+v), want direct 403 with Code=0 on read error", gotErr, cbErr)
		}
		if strings.Contains(logs, "private-") || !strings.Contains(logs, "code=0") {
			t.Fatalf("unexpected logs: %s", logs)
		}
	})
}
