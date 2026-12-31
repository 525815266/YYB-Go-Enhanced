package protocol

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

// TestNewHTTPTransportDirectUsesDoHOnPoisonedDomain 验证直连 HTTP 传输（扫码会话与 QQ 浏览器
// kde.qq.com 换 buffer 共用）在本地 DNS 解析失败时自动回退 DoH，且保留请求 Host。
func TestNewHTTPTransportDirectUsesDoHOnPoisonedDomain(t *testing.T) {
	const fakeHost = "kde-buffer-doh-transport-test.invalid"

	seenHost := make(chan string, 1)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenHost <- r.Host
		_, _ = io.WriteString(w, "ok")
	}))
	defer target.Close()

	dohSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, fmt.Sprintf(`{"Status":0,"Answer":[{"name":%q,"type":1,"TTL":30,"data":"127.0.0.1"}]}`, fakeHost+"."))
	}))
	defer dohSrv.Close()

	t.Setenv("YYB_DOH_FALLBACK", "on")
	t.Setenv("YYB_DOH_ENDPOINTS", dohSrv.URL)
	t.Setenv("YYB_FORCE_IPV4", "false")

	tr, err := NewHTTPTransport("", false)
	if err != nil {
		t.Fatalf("NewHTTPTransport: %v", err)
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 10 * time.Second}

	parsedURL, err := url.Parse(target.URL)
	if err != nil {
		t.Fatal(err)
	}
	port := parsedURL.Port()

	resp, err := client.Get("http://" + fakeHost + ":" + port + "/buffer")
	if err != nil {
		t.Fatalf("GET via DoH fallback transport failed: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "ok" {
		t.Fatalf("unexpected response: status=%d body=%q", resp.StatusCode, string(body))
	}
	select {
	case got := <-seenHost:
		if got != fakeHost+":"+port {
			t.Fatalf("Host = %q, want %q", got, fakeHost+":"+port)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for request Host")
	}
}
