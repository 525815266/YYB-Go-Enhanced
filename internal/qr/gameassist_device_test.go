package qr

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

func stubSyzsRegister(t *testing.T) func() []string {
	t.Helper()
	orig := registerSyzsGUIDFn
	var mu sync.Mutex
	var recorded []string
	registerSyzsGUIDFn = func(_ context.Context, guid, _ string, _ appstoreDialOptions) error {
		mu.Lock()
		recorded = append(recorded, guid)
		mu.Unlock()
		return nil
	}
	t.Cleanup(func() { registerSyzsGUIDFn = orig })
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), recorded...)
	}
}

func TestResolveGameAssistDeviceMintsAndRegistersOnSyzs(t *testing.T) {
	stubMintPCQimei36(t)
	recorded := stubSyzsRegister(t)

	a, err := resolveGameAssistDevice(context.Background(), "", "", appstoreDialOptions{}, true, false)
	if err != nil {
		t.Fatal(err)
	}
	b, err := resolveGameAssistDevice(context.Background(), "", "", appstoreDialOptions{}, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if !hex32RE.MatchString(a.GUID) || !hex32RE.MatchString(b.GUID) || a.GUID == b.GUID {
		t.Fatalf("expected distinct 32-hex guids, got %+v and %+v", a, b)
	}
	if !hex36RE.MatchString(a.Qimei36) || !hex36RE.MatchString(b.Qimei36) {
		t.Fatalf("expected 36-hex qimei36, got %q and %q", a.Qimei36, b.Qimei36)
	}
	if got := recorded(); len(got) != 2 || got[0] != a.GUID || got[1] != b.GUID {
		t.Fatalf("registered = %v, want %s and %s", got, a.GUID, b.GUID)
	}

	if !IsPCAppstoreQimei36(a.Qimei36) || !IsPCAppstoreQimei36(b.Qimei36) {
		t.Fatalf("expected PC 3000 minted qimei36, got %q and %q", a.Qimei36, b.Qimei36)
	}

	// 更新已有账号时复用合法 PC 型绑定设备标识，并为其重新拉起订阅。
	const boundGUID = "aaaaaaaa000040008000000000000001"
	boundQimei := strings.Repeat("b", 24) + "3000" + strings.Repeat("b", 8)
	reused, err := resolveGameAssistDevice(context.Background(), boundGUID, boundQimei, appstoreDialOptions{}, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if reused.GUID != boundGUID || reused.Qimei36 != boundQimei {
		t.Fatalf("reused = %+v", reused)
	}
	if got := recorded(); len(got) != 3 || got[2] != boundGUID {
		t.Fatalf("registered = %v, want bound guid re-registered", got)
	}

	// 离线测试客户端只生成、不登记。
	if _, err := resolveGameAssistDevice(context.Background(), "", "", appstoreDialOptions{}, true, true); err != nil {
		t.Fatal(err)
	}
	if got := recorded(); len(got) != 3 {
		t.Fatalf("offline resolution must not register, recorded = %v", got)
	}
}

func TestGameAssistSessionKeepsNumericStateAndDeviceGUID(t *testing.T) {
	stubMintPCQimei36(t)
	recorded := stubSyzsRegister(t)
	c := NewClientWithTransport(1e9, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`<img src="/connect/qrcode/test-only">`))}, nil
	}))
	c.offlineMint = false
	sess, err := c.CreateSessionForProductWithDevice(context.Background(), "gameassist", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if sess.Product != "gameassist" || !hex32RE.MatchString(sess.ClientGUID) || !hex36RE.MatchString(sess.Qimei36) {
		t.Fatalf("unexpected gameassist session: %+v", sess)
	}
	if sess.State == sess.ClientGUID || !isNumericOAuthState(sess.State) {
		t.Fatalf("gameassist OAuth state must stay numeric, got %q (guid %q)", sess.State, sess.ClientGUID)
	}
	if got := recorded(); len(got) != 1 || got[0] != sess.ClientGUID {
		t.Fatalf("registered = %v, want session guid %s", got, sess.ClientGUID)
	}
}

func isNumericOAuthState(s string) bool {
	if s == "" {
		return false
	}
	dots := 0
	for i, r := range s {
		switch {
		case r >= '0' && r <= '9':
		case r == '.' && dots == 0 && i > 0 && i < len(s)-1:
			dots++
		default:
			return false
		}
	}
	return true
}
