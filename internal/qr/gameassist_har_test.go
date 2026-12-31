package qr

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"yyb_go/internal/gameassist"
)

func TestGameAssistSessionSeedsOfficialQQCookiesAndReferer(t *testing.T) {
	stubMintPCQimei36(t)
	recorded := stubSyzsRegister(t)

	var qrCookies map[string]string
	var gotReferer, gotUA string
	c := NewClientWithTransport(5e9, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotReferer = r.Header.Get("Referer")
		gotUA = r.Header.Get("User-Agent")
		qrCookies = map[string]string{}
		for _, ck := range r.Cookies() {
			qrCookies[ck.Name] = ck.Value
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Request: r,
			Body: io.NopCloser(strings.NewReader(`<img src="/connect/qrcode/test-ga-uuid">`))}, nil
	}))
	c.offlineMint = false

	sess, err := c.CreateSessionForProductWithDevice(context.Background(), "gameassist", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !IsPCAppstoreQimei36(sess.Qimei36) {
		t.Fatalf("expected snowflake-minted PC qimei36, got %q", sess.Qimei36)
	}
	if gotReferer != gameassist.QRReferer || gotUA != gameassist.CefViewUserAgent {
		t.Fatalf("qrconnect headers mismatch: referer=%q ua=%q", gotReferer, gotUA)
	}
	if qrCookies["guid"] != sess.ClientGUID || qrCookies["qimei36"] != sess.Qimei36 {
		t.Fatalf("qrconnect must carry device guid/qimei36 cookies, got %#v", qrCookies)
	}
	if len(qrCookies["yybClient-id"]) != 36 || len(qrCookies["_qimei_uuid42"]) != 42 || len(qrCookies["_qimei_h38"]) != 38 {
		t.Fatalf("missing auxiliary official cookies on qrconnect: %#v", qrCookies)
	}
	// Jar 在回调域（yybadaccess.3g.qq.com）上同样可见同一 qimei36/guid。
	u, _ := http.NewRequest(http.MethodGet, gameassist.OAuthRedirectURI, nil)
	cbCookies := map[string]string{}
	for _, ck := range sess.Jar.Cookies(u.URL) {
		cbCookies[ck.Name] = ck.Value
	}
	if cbCookies["qimei36"] != sess.Qimei36 || cbCookies["guid"] != sess.ClientGUID {
		t.Fatalf("callback jar cookies mismatch: %#v", cbCookies)
	}
	if got := recorded(); len(got) != 1 || got[0] != sess.ClientGUID {
		t.Fatalf("registered guids = %v", got)
	}
}

func TestResolveGameAssistDeviceReplacesFakeQimeiAndPropagatesMintError(t *testing.T) {
	stubSyzsRegister(t)
	stubMintPCQimei36(t)

	const boundGUID = "aaaaaaaa000040008000000000000001"
	fakeQimei := strings.Repeat("b", 36)
	dev, err := resolveGameAssistDevice(context.Background(), boundGUID, fakeQimei, appstoreDialOptions{}, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if dev.GUID != boundGUID || dev.Qimei36 == fakeQimei || !IsPCAppstoreQimei36(dev.Qimei36) {
		t.Fatalf("expected non-PC bound qimei to be replaced by PC mint for same guid: %+v", dev)
	}

	origMint := mintPCQimei36Fn
	mintPCQimei36Fn = func(_ context.Context, _ string, _ *http.Client) (*appstoreMintedQimei, error) {
		return nil, errors.New("synthetic snowflake unreachable")
	}
	t.Cleanup(func() { mintPCQimei36Fn = origMint })

	_, err = resolveGameAssistDevice(context.Background(), "", "", appstoreDialOptions{}, true, false)
	if err == nil || !strings.Contains(err.Error(), "签发手游助手设备 qimei36 失败") {
		t.Fatalf("expected explicit mint failure error without fake fallback, got %v", err)
	}
}

func TestPollQRCodeReturnsCachedGameAssistTerminalErrorWithoutNetwork(t *testing.T) {
	c := NewClientWithTransport(5e9, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		t.Errorf("network must not be called for cached terminal auth error: %s", r.URL)
		return nil, errors.New("unexpected network call")
	}))
	sess := &Session{
		Product:   "gameassist",
		authError: &gameassist.CallbackError{Status: http.StatusForbidden, Code: -107, Reason: "RC_NO_AUTH_ERR"},
	}
	_, err := c.PollQRCode(context.Background(), sess)
	var cbErr *gameassist.CallbackError
	if !errors.As(err, &cbErr) || cbErr.Code != -107 {
		t.Fatalf("expected cached gameassist CallbackError, got %v", err)
	}
}
