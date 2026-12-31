package gameassist

import (
	"bytes"
	"context"
	"encoding/hex"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"regexp"
	"strings"
	"testing"
)

func TestDeviceCookiesDeterministicAndShapes(t *testing.T) {
	const guid = "aaaaaaaa000040008000000000000001"
	const qimei = "cccccccccccccccccccccccc3000cccc"

	a := DeviceCookies(guid, qimei)
	b := DeviceCookies(strings.ToUpper(guid), qimei)
	if len(a) != len(b) {
		t.Fatal("cookie count mismatch")
	}
	for k, v := range a {
		if b[k] != v {
			t.Fatalf("cookie %s not deterministic: %q vs %q", k, v, b[k])
		}
	}

	uuidRE := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	if !uuidRE.MatchString(a["yybClient-id"]) || !uuidRE.MatchString(a["nutty_uuid"]) {
		t.Fatalf("expected RFC4122 UUIDv4 values: %q / %q", a["yybClient-id"], a["nutty_uuid"])
	}
	for _, kv := range [][2]interface{}{
		{"_qimei_uuid42", 42},
		{"_qimei_fingerprint", 32},
		{"_qimei_h38", 38},
		{"pgv_pvid", 16},
	} {
		key := kv[0].(string)
		n := kv[1].(int)
		val := a[key]
		if len(val) != n {
			t.Fatalf("%s length = %d, want %d", key, len(val), n)
		}
		if _, err := hex.DecodeString(val); err != nil {
			t.Fatalf("%s not hex: %v", key, err)
		}
	}
	if a["appid"] != OAuthAppID || a["login_method"] != "fast_login" || a["login_from"] != "platform_login" ||
		a["androws_version"] != ClientVersion || a["channel"] != ClientChannel || a["qimei36"] != qimei || a["guid"] != guid {
		t.Fatalf("official fields mismatch: %#v", a)
	}
	other := DeviceCookies("bbbbbbbb000040008000000000000002", qimei)
	if other["yybClient-id"] == a["yybClient-id"] || other["_qimei_uuid42"] == a["_qimei_uuid42"] {
		t.Fatal("different guid must derive distinct auxiliary device cookies")
	}
	if !strings.Contains(CefViewUserAgent, "SYZSAppClient/"+ClientVersion+" ") {
		t.Fatalf("UA version mismatch with ClientVersion %s: %s", ClientVersion, CefViewUserAgent)
	}
}

func TestExchangeCodeWithDeviceSendsFullOfficialHeadersAndCookies(t *testing.T) {
	var gotHeader http.Header
	counts := map[string]int{}
	gotCookies := map[string]string{}
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		gotHeader = r.Header.Clone()
		for _, c := range r.Cookies() {
			counts[c.Name]++
			gotCookies[c.Name] = c.Value
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Request: r,
			Body: io.NopCloser(strings.NewReader(`{"openId":"synthetic","accessToken":"synthetic","scope":"snsapi_runtime_pcsdk"}`))}, nil
	})}

	const guid = "aaaaaaaa000040008000000000000001"
	const qimei = "cccccccccccccccccccccccc3000cccc"
	if _, err := ExchangeCodeWithDevice(context.Background(), client, "code-123", "12.34", guid, qimei); err != nil {
		t.Fatal(err)
	}
	if gotHeader.Get("Referer") != "https://open.weixin.qq.com/" ||
		gotHeader.Get("User-Agent") != CefViewUserAgent ||
		gotHeader.Get("Sec-Fetch-Dest") != "iframe" ||
		gotHeader.Get("Sec-Fetch-Site") != "same-site" ||
		gotHeader.Get("Sec-Fetch-Mode") != "navigate" ||
		gotHeader.Get("Sec-Ch-Ua-Mobile") != "?0" ||
		gotHeader.Get("Upgrade-Insecure-Requests") != "1" {
		t.Fatalf("unexpected callback headers: %#v", gotHeader)
	}
	for _, key := range []string{"yybClient-id", "guid", "qimei36", "nutty_uuid", "_qimei_uuid42", "_qimei_fingerprint", "_qimei_h38", "appid"} {
		if counts[key] != 1 {
			t.Fatalf("cookie %s appeared %d times, want exactly once", key, counts[key])
		}
	}
	if gotCookies["guid"] != guid || gotCookies["qimei36"] != qimei || gotCookies["appid"] != OAuthAppID {
		t.Fatalf("cookie values mismatch: guid=%q qimei=%q appid=%q", gotCookies["guid"], gotCookies["qimei36"], gotCookies["appid"])
	}
}

func TestExchangeCodeWithDeviceDoesNotDuplicateSeededJarCookies(t *testing.T) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	const guid = "aaaaaaaa000040008000000000000001"
	const qimei = "cccccccccccccccccccccccc3000cccc"

	var counts map[string]int
	client := &http.Client{Jar: jar, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		counts = map[string]int{}
		for _, c := range r.Cookies() {
			counts[c.Name]++
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Request: r,
			Body: io.NopCloser(strings.NewReader(`{"openId":"synthetic","accessToken":"synthetic"}`))}, nil
	})}

	// 模拟 CreateSessionForProduct 预置 .qq.com 域 Cookie 后的回调请求。
	base, _ := http.NewRequest(http.MethodGet, "https://yybadaccess.3g.qq.com/", nil)
	var seed []*http.Cookie
	for name, val := range DeviceCookies(guid, qimei) {
		seed = append(seed, &http.Cookie{Name: name, Value: val, Domain: ".qq.com", Path: "/"})
	}
	jar.SetCookies(base.URL, seed)

	if _, err := ExchangeCodeWithDevice(context.Background(), client, "code-xyz", "12.34", guid, qimei); err != nil {
		t.Fatal(err)
	}
	for name, n := range counts {
		if n != 1 {
			t.Fatalf("cookie %q sent %d times with seeded jar, want 1", name, n)
		}
	}
}

func TestExchangeCodeHTTPErrorLogsCodeWithoutLeakingBodyOrOAuthCode(t *testing.T) {
	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(origOut) })

	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 403, Header: http.Header{}, Request: r,
			Body: io.NopCloser(strings.NewReader(`{"code":-107,"msg":"RC_NO_AUTH_ERR","userInfo":null,"secret":"SECRET-BODY-DO-NOT-LOG"}`))}, nil
	})}
	const oauthCode = "OAUTH-CODE-SECRET-98765"
	_, err := ExchangeCodeWithDevice(context.Background(), client, oauthCode, "12.34",
		"aaaaaaaa000040008000000000000001", "cccccccccccccccccccccccc3000cccc")
	if err == nil {
		t.Fatal("expected HTTP 403 error")
	}
	out := logBuf.String()
	if !strings.Contains(out, "gameassist-callback:") || !strings.Contains(out, "HTTP 403") || !strings.Contains(out, "code=-107") {
		t.Fatalf("expected diagnostic status/code log, got %q", out)
	}
	if strings.Contains(out, "SECRET-BODY-DO-NOT-LOG") || strings.Contains(out, oauthCode) {
		t.Fatalf("log leaked sensitive body or OAuth code: %q", out)
	}
}
