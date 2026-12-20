package qr

import (
	"context"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"sync"
	"testing"
)

const (
	testRealQimei36     = "11223344556677889900aabb3000ccddeeff"
	testRealClientID    = "00000000-1111-4222-8333-444444444444"
	testRealUUID42      = "102030405060708090a0b0c0d0e0f0102030405060"
	testRealFingerprint = "00112233445566778899aabbccddeeff"
	testRealH38         = "a0b1c2d3e4f5061728394a5b0200000d310203"
)

func setAppstoreProfileEnv(t *testing.T) {
	t.Helper()
	t.Setenv(envAppstoreQimei36, testRealQimei36)
	t.Setenv(envAppstoreClientID, testRealClientID)
	t.Setenv(envAppstoreQimeiUUID42, testRealUUID42)
	t.Setenv(envAppstoreFingerprint, testRealFingerprint)
	t.Setenv(envAppstoreQimeiH38, testRealH38)
	t.Setenv(envAppstoreQimeiQ36, "")
}

func clearAppstoreProfileEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		envAppstoreQimei36, envAppstoreClientID, envAppstoreQimeiUUID42,
		envAppstoreFingerprint, envAppstoreQimeiH38, envAppstoreQimeiQ36,
	} {
		t.Setenv(k, "")
	}
}

func TestAppstoreDeviceCookiesWithAndWithoutProfile(t *testing.T) {
	clearAppstoreProfileEnv(t)
	const guid = "3fe3a92a0f5c32debd8dc2f8df1c2192"
	base := appstoreDeviceCookies(guid, testRealQimei36)
	if len(base) != 2 || base[0].Name != "guid" || base[0].Value != guid || base[1].Name != "qimei36" || base[1].Value != testRealQimei36 {
		t.Fatalf("base cookies = %+v", base)
	}

	setAppstoreProfileEnv(t)
	full := appstoreDeviceCookies(guid, testRealQimei36)
	want := map[string]string{
		"guid":               guid,
		"qimei36":            testRealQimei36,
		"_qimei_uuid42":      testRealUUID42,
		"_qimei_fingerprint": testRealFingerprint,
		"_qimei_h38":         testRealH38,
		"yybClient-id":       testRealClientID,
	}
	if len(full) != len(want) {
		t.Fatalf("full cookies = %+v, want %d entries", full, len(want))
	}
	for _, c := range full {
		if want[c.Name] != c.Value {
			t.Fatalf("cookie %s = %q, want %q", c.Name, c.Value, want[c.Name])
		}
	}
	// 其它 qimei36 不附带该设备的灯塔 Cookie。
	other := appstoreDeviceCookies(guid, "0123456789abcdef0123456789abcdef0123")
	if len(other) != 2 {
		t.Fatalf("cookies for non-profile qimei = %+v, want 2 entries", other)
	}
}

func TestResolveAppstoreDeviceUsesRealQimeiWithPerAccountGUID(t *testing.T) {
	setAppstoreProfileEnv(t)

	orig := registerAppstoreGUIDFn
	var mu sync.Mutex
	type regCall struct{ guid, qimei string }
	var calls []regCall
	registerAppstoreGUIDFn = func(_ context.Context, guid, qimei string, _ appstoreDialOptions) error {
		mu.Lock()
		calls = append(calls, regCall{guid: guid, qimei: qimei})
		mu.Unlock()
		return nil
	}
	t.Cleanup(func() { registerAppstoreGUIDFn = orig })

	dev1, err := resolveAppstoreDevice(context.Background(), "", "", appstoreDialOptions{}, true, false)
	if err != nil {
		t.Fatal(err)
	}
	dev2, err := resolveAppstoreDevice(context.Background(), "", "", appstoreDialOptions{}, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if !hex32RE.MatchString(dev1.GUID) || !hex32RE.MatchString(dev2.GUID) || dev1.GUID == dev2.GUID {
		t.Fatalf("expected distinct per-account guids, got %+v and %+v", dev1, dev2)
	}
	if dev1.Qimei36 != testRealQimei36 || dev2.Qimei36 != testRealQimei36 {
		t.Fatalf("qimei36 = %q/%q, want %q", dev1.Qimei36, dev2.Qimei36, testRealQimei36)
	}

	// 已绑定账号保留自己的 guid，但 qimei36 切换为配置的真实设备值。
	bound, err := resolveAppstoreDevice(context.Background(), dev1.GUID, "derived-old-value-0123456789abcdef01", appstoreDialOptions{}, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if bound.GUID != dev1.GUID || bound.Qimei36 != testRealQimei36 {
		t.Fatalf("bound device = %+v", bound)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 3 {
		t.Fatalf("register calls = %d, want 3", len(calls))
	}
	for i, c := range calls {
		if c.qimei != testRealQimei36 {
			t.Fatalf("register call %d qimei = %q, want %q", i, c.qimei, testRealQimei36)
		}
	}
	if calls[0].guid != dev1.GUID || calls[1].guid != dev2.GUID || calls[2].guid != dev1.GUID {
		t.Fatalf("register guids = %+v", calls)
	}
}

func TestCurrentAppstoreProfileIgnoresLegacyAndNonPCEnv(t *testing.T) {
	clearAppstoreProfileEnv(t)
	const nonPCQimei36 = "7e352738b42accde0cbc6712100016b1ac0f"
	for _, tc := range []struct {
		name string
		val  string
	}{
		{name: "legacy-shared", val: legacySharedQimei36},
		{name: "non-pc-1000", val: nonPCQimei36},
		{name: "malformed", val: "not-a-valid-qimei"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envAppstoreQimei36, tc.val)
			if got := currentAppstoreProfile(); got.Qimei36 != "" {
				t.Fatalf("currentAppstoreProfile(%q) = %+v, want zero value", tc.val, got)
			}
		})
	}
	setAppstoreProfileEnv(t)
	if got := currentAppstoreProfile(); got.Qimei36 != testRealQimei36 {
		t.Fatalf("valid PC profile qimei36 = %q, want %q", got.Qimei36, testRealQimei36)
	}
}

func TestEffectiveAppstoreQimei36FallsBackWithoutProfile(t *testing.T) {
	clearAppstoreProfileEnv(t)
	const (
		guid         = "3fe3a92a0f5c32debd8dc2f8df1c2192"
		nonPCQimei36 = "7e352738b42accde0cbc6712100016b1ac0f"
	)
	if got := EffectiveAppstoreQimei36(guid, ""); got != DerivedAppstoreQimei36(guid) {
		t.Fatalf("empty bound qimei = %q", got)
	}
	if got := EffectiveAppstoreQimei36(guid, legacySharedQimei36); got != DerivedAppstoreQimei36(guid) {
		t.Fatalf("legacy bound qimei = %q", got)
	}
	if got := EffectiveAppstoreQimei36(guid, nonPCQimei36); got != DerivedAppstoreQimei36(guid) {
		t.Fatalf("non-PC bound qimei = %q", got)
	}
	if got := EffectiveAppstoreQimei36(guid, testRealQimei36); got != testRealQimei36 {
		t.Fatalf("bound qimei = %q", got)
	}
	setAppstoreProfileEnv(t)
	if got := EffectiveAppstoreQimei36(guid, "anything"); got != testRealQimei36 {
		t.Fatalf("profile qimei = %q", got)
	}
}

func TestExchangeAppstoreSendsProfileCookies(t *testing.T) {
	setAppstoreProfileEnv(t)
	const guid = "3fe3a92a0f5c32debd8dc2f8df1c2192"
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	var seen []*http.Cookie
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		seen = r.Cookies()
		if !strings.Contains(r.Header.Get("User-Agent"), "YYBAppClient/5.10.8300.6980") {
			t.Fatalf("User-Agent = %q", r.Header.Get("User-Agent"))
		}
		return &http.Response{
			Request:    r,
			StatusCode: http.StatusOK,
			Header: http.Header{"Set-Cookie": {
				"openid=test-openid; Domain=.qq.com; Path=/",
				"accesstoken=test-access; Domain=.qq.com; Path=/",
				"refreshtoken=test-refresh; Domain=.qq.com; Path=/",
			}},
			Body: http.NoBody,
		}, nil
	})
	hc := &http.Client{Jar: jar, Transport: rt}
	s := &Session{Product: "appstore", AuthorizeCode: "test-code", ClientGUID: guid, State: guid, Qimei36: testRealQimei36, HTTPClient: hc, Jar: jar}
	creds, err := exchangeAppstore(context.Background(), s)
	if err != nil {
		t.Fatalf("exchangeAppstore() error = %v", err)
	}
	if creds.OpenID != "test-openid" || creds.RefreshToken != "test-refresh" {
		t.Fatalf("creds = %+v", creds)
	}
	got := map[string]string{}
	for _, ck := range seen {
		got[ck.Name] = ck.Value
	}
	for name, want := range map[string]string{
		"guid":               guid,
		"qimei36":            testRealQimei36,
		"_qimei_uuid42":      testRealUUID42,
		"_qimei_fingerprint": testRealFingerprint,
		"_qimei_h38":         testRealH38,
		"yybClient-id":       testRealClientID,
	} {
		if got[name] != want {
			t.Fatalf("callback cookie %s = %q, want %q", name, got[name], want)
		}
	}
	if creds.DeviceGUID != guid || creds.DeviceQimei36 != testRealQimei36 {
		t.Fatalf("credential device identity = %q/%q", creds.DeviceGUID, creds.DeviceQimei36)
	}
}
