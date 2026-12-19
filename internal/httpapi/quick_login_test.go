package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"yyb_go/internal/protocol"
	"yyb_go/internal/qr"
)

func TestParseQuickAuthorizeRedirect(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    string
		wantErr bool
	}{
		{
			name: "valid",
			raw:  "https://yybadaccess.3g.qq.com/pc_yyb/pcyyb_oauth?login_type=WX&code=desktop-code&state=web",
			want: "desktop-code",
		},
		{
			name:    "wrong host",
			raw:     "https://example.com/pc_yyb/pcyyb_oauth?login_type=WX&code=desktop-code&state=web",
			wantErr: true,
		},
		{
			name:    "wrong state",
			raw:     "https://yybadaccess.3g.qq.com/pc_yyb/pcyyb_oauth?login_type=WX&code=desktop-code&state=other",
			wantErr: true,
		},
		{
			name:    "wrong scheme",
			raw:     "http://yybadaccess.3g.qq.com/pc_yyb/pcyyb_oauth?login_type=WX&code=desktop-code&state=web",
			wantErr: true,
		},
		{
			name:    "unexpected port",
			raw:     "https://yybadaccess.3g.qq.com:443/pc_yyb/pcyyb_oauth?login_type=WX&code=desktop-code&state=web",
			wantErr: true,
		},
		{
			name:    "wrong login type",
			raw:     "https://yybadaccess.3g.qq.com/pc_yyb/pcyyb_oauth?login_type=QQ&code=desktop-code&state=web",
			wantErr: true,
		},
		{
			name:    "missing code",
			raw:     "https://yybadaccess.3g.qq.com/pc_yyb/pcyyb_oauth?login_type=WX&state=web",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseQuickAuthorizeRedirectForProduct(tt.raw, "appstore", "web")
			if (err != nil) != tt.wantErr {
				t.Fatalf("parseQuickAuthorizeRedirect() error = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Fatalf("parseQuickAuthorizeRedirect() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestQuickLoginCreatesAccountAndRejectsReplay(t *testing.T) {
	t.Setenv("GIN_MODE", "test")
	app, err := NewApp(Config{
		ResourceRoot:   t.TempDir(),
		RequestTimeout: time.Second,
		AvatarTimeout:  time.Second,
		SessionTTL:     time.Minute,
		QRSessionTTL:   time.Minute,
		EnablePCLogin:  true,
	})
	if err != nil {
		t.Fatalf("NewApp() error = %v", err)
	}
	defer app.Close()
	app.qr = qr.NewClientWithTransport(time.Second, nil)

	var exchangedCode, exchangedState string
	app.exchangeAuthCode = func(_ context.Context, code, state string) (protocol.LoginBufferResult, error) {
		exchangedState = state
		exchangedCode = code
		return protocol.LoginBufferResult{
			LoginBuffer: "desktop-login-buffer",
			Credentials: protocol.LoginBufferCredentials{
				OpenID:       "desktop-openid",
				AccessToken:  "access-token",
				RefreshToken: "refresh-token",
				LoginType:    "WX",
				Nickname:     "Desktop WeChat",
				ExpiresAt:    time.Now().Add(time.Hour).Unix(),
				ExpiresIn:    3600,
			},
		}, nil
	}
	app.fetchUserInfo = func(_ context.Context, _ protocol.LoginBufferCredentials) (map[string]any, error) {
		return map[string]any{"nick_name": "Desktop WeChat"}, nil
	}
	handler := app.Handler()

	create := httptest.NewRecorder()
	handler.ServeHTTP(create, httptest.NewRequest(http.MethodPost, "/quick-login", nil))
	if create.Code != http.StatusOK {
		t.Fatalf("POST /quick-login status = %d, body = %s", create.Code, create.Body.String())
	}
	var created struct {
		Code int `json:"code"`
		Data struct {
			SessionID   string `json:"session_id"`
			AppID       string `json:"appid"`
			RedirectURI string `json:"redirect_uri"`
			State       string `json:"state"`
		} `json:"data"`
	}
	if err := json.Unmarshal(create.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	if created.Code != 0 || created.Data.SessionID == "" || created.Data.AppID != qr.AppID || created.Data.RedirectURI != qr.OAuthRedirectURI {
		t.Fatalf("POST /quick-login body = %#v", created)
	}

	if len(created.Data.State) != 32 {
		t.Fatal("missing appstore session state")
	}
	confirmPath := "/quick-login/" + created.Data.SessionID + "/confirm"
	const prefix = `{"redirect_url":"https://yybadaccess.3g.qq.com/pc_yyb/pcyyb_oauth?login_type=WX&code=desktop-code&state=`
	wrong := httptest.NewRecorder()
	handler.ServeHTTP(wrong, httptest.NewRequest(http.MethodPost, confirmPath, bytes.NewBufferString(prefix+`web"}`)))
	if wrong.Code != http.StatusBadRequest || exchangedCode != "" {
		t.Fatal("accepted stale desktop callback")
	}
	body := []byte(prefix + created.Data.State + `"}`)
	confirm := httptest.NewRecorder()
	handler.ServeHTTP(confirm, httptest.NewRequest(http.MethodPost, confirmPath, bytes.NewReader(body)))
	if confirm.Code != http.StatusOK {
		t.Fatalf("POST %s status = %d, body = %s", confirmPath, confirm.Code, confirm.Body.String())
	}
	if exchangedCode != "desktop-code" || exchangedState != created.Data.State {
		t.Fatalf("exchanged code = %q", exchangedCode)
	}
	var confirmed struct {
		Code int `json:"code"`
		Data struct {
			OpenID string `json:"openid"`
			Status string `json:"status"`
		} `json:"data"`
	}
	if err := json.Unmarshal(confirm.Body.Bytes(), &confirmed); err != nil {
		t.Fatalf("decode confirm response: %v", err)
	}
	if confirmed.Code != 0 || confirmed.Data.OpenID != "desktop-openid" || confirmed.Data.Status != "alive" {
		t.Fatalf("POST %s body = %#v", confirmPath, confirmed)
	}

	replay := httptest.NewRecorder()
	handler.ServeHTTP(replay, httptest.NewRequest(http.MethodPost, confirmPath, bytes.NewReader(body)))
	if replay.Code != http.StatusNotFound {
		t.Fatalf("replayed POST %s status = %d, want %d", confirmPath, replay.Code, http.StatusNotFound)
	}
}

func TestQuickLoginDisabledByDefault(t *testing.T) {
	t.Setenv("GIN_MODE", "test")
	app, err := NewApp(Config{ResourceRoot: t.TempDir()})
	if err != nil {
		t.Fatalf("NewApp() error = %v", err)
	}
	defer app.Close()
	app.qr = qr.NewClientWithTransport(time.Second, nil)

	response := httptest.NewRecorder()
	app.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/quick-login", nil))
	if response.Code != http.StatusNotFound {
		t.Fatalf("POST /quick-login status = %d, want %d; body=%s", response.Code, http.StatusNotFound, response.Body.String())
	}
}

func TestAppstoreCallbackRefusalStopsPollAndSave(t *testing.T) {
	app, err := NewApp(Config{ResourceRoot: t.TempDir(), QRSessionTTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	app.qr = qr.NewClientWithTransport(time.Second, nil)
	calls := 0
	hc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{Request: r, StatusCode: 403, Body: http.NoBody}, nil
	})}
	app.qrSessions["refused"] = &qrLoginSession{
		Client: app.qr,
		Session: &qr.Session{ID: "refused", CreatedAt: time.Now(), Product: "appstore",
			HTTPClient: hc, State: "private-state", AuthorizeCode: "private-code"},
	}
	handler := app.Handler()
	for _, action := range []string{"confirm", "poll", "confirm"} {
		method := http.MethodPost
		if action == "poll" {
			method = http.MethodGet
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(method, "/qr/refused/"+action, nil))
		var reply struct {
			Data struct {
				Status    int   `json:"upstream_http_status"`
				Retryable *bool `json:"retryable"`
			} `json:"data"`
		}
		if w.Code != 422 || json.Unmarshal(w.Body.Bytes(), &reply) != nil || reply.Data.Status != 403 ||
			reply.Data.Retryable == nil || *reply.Data.Retryable || bytes.Contains(w.Body.Bytes(), []byte("private-")) {
			t.Fatalf("%s: expected a sanitized terminal rejection, HTTP %d", action, w.Code)
		}
	}
	accounts, err := app.db.ListAccounts(context.Background())
	if err != nil || len(accounts) != 0 || calls != 1 {
		t.Fatalf("callbacks=%d accounts=%d err=%v", calls, len(accounts), err)
	}
}

func TestQQQuickCallbackBindsChannelAndSessionState(t *testing.T) {
	const base = "https://go.browser.qq.com/wx-login.html?code=synthetic&state=per-session-state"
	if got, err := parseQuickAuthorizeRedirectForProduct(base, "qbbrowser", "per-session-state"); err != nil || got != "synthetic" {
		t.Fatalf("QQ callback rejected: %v", err)
	}
	for _, raw := range []string{
		base + "&state=other", base + "&code=another", base + "#fragment",
		"https://go.browser.qq.com:443/wx-login.html?code=synthetic&state=per-session-state",
		"https://go.browser.qq.com@evil.example/wx-login.html?code=synthetic&state=per-session-state",
		"https://go.browser.qq.com/wx-login.html?code=synthetic&state=web",
		"https://yybadaccess.3g.qq.com/pc_yyb/pcyyb_oauth?code=synthetic&state=per-session-state&login_type=WX",
	} {
		if _, err := parseQuickAuthorizeRedirectForProduct(raw, "qbbrowser", "per-session-state"); err == nil {
			t.Fatal("unbound QQ callback accepted")
		}
	}
	if _, err := parseQuickAuthorizeRedirectForProduct(base, "appstore", "per-session-state"); err == nil {
		t.Fatal("QQ callback accepted by appstore")
	}
	if _, err := parseQuickAuthorizeRedirectForProduct(base, "qbbrowser", ""); err == nil {
		t.Fatal("missing expected state accepted")
	}
}

func TestQQQuickSessionUsesRuntimeScopeAndRejectsWrongState(t *testing.T) {
	app, err := NewApp(Config{ResourceRoot: t.TempDir(), EnablePCLogin: true, QRSessionTTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	app.qr = qr.NewClientWithTransport(time.Second, nil)
	w := httptest.NewRecorder()
	app.handleQuickLoginRoot(w, httptest.NewRequest("POST", "/quick-login", bytes.NewBufferString(`{"product":"qbbrowser","proxy_mode":"direct"}`)))
	var payload struct {
		Data struct {
			SessionID string `json:"session_id"`
			AppID     string `json:"appid"`
			Scope     string `json:"scope"`
			State     string `json:"state"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil || w.Code != 200 {
		t.Fatal("QQ quick session create failed")
	}
	c := payload.Data
	if c.AppID != "wx0dbc1ae97f156c38" || c.Scope != "snsapi_login,snsapi_runtime_pcsdk" || c.State == "" || c.State == "web" {
		t.Fatal("QQ quick authorization used wrong app or permissions")
	}
	w = httptest.NewRecorder()
	app.handleQuickLogin(w, httptest.NewRequest("POST", "/quick-login/"+c.SessionID+"/confirm", bytes.NewBufferString(`{"redirect_url":"https://go.browser.qq.com/wx-login.html?code=synthetic&state=wrong"}`)))
	if w.Code != 400 {
		t.Fatal("wrong quick state not rejected before exchange")
	}
	session, ok := app.takeQuickSession(c.SessionID)
	if !ok || session.Product != "qbbrowser" || session.State != c.State {
		t.Fatal("invalid callback consumed or changed the session")
	}
	if _, ok := app.takeQuickSession(c.SessionID); ok {
		t.Fatal("QQ quick session consumed twice")
	}
}

func TestQuickLoginAppstoreReusesPreparedDeviceIdentity(t *testing.T) {
	t.Setenv("GIN_MODE", "test")
	// 配置 PC 型设备画像，避免单元测试真实访问 snowflake 签发。
	t.Setenv("YYB_APPSTORE_QIMEI36", "a1b2c3d4e5f6a1b2c3d4e5f630001b2c3d4e")

	app, err := NewApp(Config{
		ResourceRoot:   t.TempDir(),
		RequestTimeout: time.Second,
		AvatarTimeout:  time.Second,
		SessionTTL:     time.Minute,
		QRSessionTTL:   time.Minute,
		EnablePCLogin:  true,
	})
	if err != nil {
		t.Fatalf("NewApp() error = %v", err)
	}
	defer app.Close()

	var callbackState, callbackGUIDCookie string
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/pc_yyb/pcyyb_oauth":
			callbackState = r.URL.Query().Get("state")
			if c, err := r.Cookie("guid"); err == nil {
				callbackGUIDCookie = c.Value
			}
			return &http.Response{
				Request:    r,
				StatusCode: http.StatusOK,
				Header: http.Header{
					"Set-Cookie": {
						"openid=quick-reuse-openid; Path=/",
						"accesstoken=quick-access; Path=/",
						"refreshtoken=quick-refresh; Path=/",
					},
				},
				Body: http.NoBody,
			}, nil
		case strings.Contains(r.URL.Path, "login_buffer"):
			return &http.Response{
				Request:    r,
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"code":0,"ext_info":{"list_s":{"login_buffer":{"value":["quick-reuse-ticket"]}}}}`)),
			}, nil
		default:
			return &http.Response{
				Request:    r,
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"code":0,"user_info":{"nick_name":"Quick Reuse"}}`)),
			}, nil
		}
	})
	mockQR := qr.NewClientWithTransport(time.Second, rt)
	app.qr = mockQR
	app.fetchUserInfo = mockQR.LoginBuffers().FetchUserInfo
	if app.exchangeAuthCode != nil {
		t.Fatal("expected production NewApp.exchangeAuthCode to be nil")
	}

	handler := app.Handler()
	create := httptest.NewRecorder()
	handler.ServeHTTP(create, httptest.NewRequest(http.MethodPost, "/quick-login", bytes.NewBufferString(`{"product":"appstore","mode":"direct"}`)))
	if create.Code != http.StatusOK {
		t.Fatalf("POST /quick-login status = %d, body = %s", create.Code, create.Body.String())
	}
	var created struct {
		Data struct {
			SessionID string `json:"session_id"`
			State     string `json:"state"`
		} `json:"data"`
	}
	if err := json.Unmarshal(create.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	firstState := created.Data.State
	if len(firstState) != 32 {
		t.Fatalf("prepared state = %q, want 32-char device guid", firstState)
	}

	confirmReq := httptest.NewRequest(
		http.MethodPost,
		"/quick-login/"+created.Data.SessionID+"/confirm",
		bytes.NewBufferString(`{"redirect_url":"https://yybadaccess.3g.qq.com/pc_yyb/pcyyb_oauth?login_type=WX&code=quick-code&state=`+firstState+`"}`),
	)
	confirm := httptest.NewRecorder()
	handler.ServeHTTP(confirm, confirmReq)
	if confirm.Code != http.StatusOK {
		t.Fatalf("POST confirm status = %d, body = %s", confirm.Code, confirm.Body.String())
	}
	if callbackState != firstState || callbackGUIDCookie != firstState {
		t.Fatalf("callback identity drifted from prepared session: want %s, got state=%q guid=%q",
			firstState, callbackState, callbackGUIDCookie)
	}

	acc, err := app.db.GetAccountByOpenID(context.Background(), "quick-reuse-openid")
	if err != nil || acc == nil {
		t.Fatalf("GetAccountByOpenID() acc=%v err=%v", acc, err)
	}
	if gotGUID, _ := acc.Credentials["device_guid"].(string); gotGUID != firstState {
		t.Fatalf("persisted device_guid = %q, want %q", gotGUID, firstState)
	}
}

func TestQuickLoginRejectsBadProxyBeforeResolvingDevice(t *testing.T) {
	t.Setenv("GIN_MODE", "test")

	app, err := NewApp(Config{
		ResourceRoot:   t.TempDir(),
		RequestTimeout: time.Second,
		AvatarTimeout:  time.Second,
		SessionTTL:     time.Minute,
		QRSessionTTL:   time.Minute,
		EnablePCLogin:  true,
	})
	if err != nil {
		t.Fatalf("NewApp() error = %v", err)
	}
	defer app.Close()
	app.qr = qr.NewClientWithTransport(time.Second, nil)

	w := httptest.NewRecorder()
	app.Handler().ServeHTTP(w, httptest.NewRequest(
		http.MethodPost,
		"/quick-login",
		bytes.NewBufferString(`{"product":"appstore","mode":"static","static_proxy":"invalid-proxy"}`),
	))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (proxy must fail before device resolution); body=%s", w.Code, w.Body.String())
	}
}
