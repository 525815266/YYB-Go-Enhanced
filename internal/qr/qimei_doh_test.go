package qr

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

// TestMintPCQimei36SurvivesPoisonedLocalDNSViaDoH 复现并验证线上故障修复：
// 当 snowflake 签发请求所在域名在本地 DNS 无法解析（NXDOMAIN / 被路由器 AdGuard 过滤）时，
// 默认签发客户端通过 DoH 回退拿到真实 IP（此处为本地 mock 服务 127.0.0.1）后完成 cpt=1 签发，
// 而不是报 dial tcp 0.0.0.0:443: connect: connection refused。
func TestMintPCQimei36SurvivesPoisonedLocalDNSViaDoH(t *testing.T) {
	_, profileSeen := startMockSnowflakeServer(t, mintedTestGUID, 0)

	mockURL, err := url.Parse(qimeiURL)
	if err != nil || mockURL.Port() == "" {
		t.Fatalf("unexpected mock qimeiURL %q", qimeiURL)
	}
	const fakeHost = "snowflake-mint-doh-regression.invalid"
	prevURL := qimeiURL
	qimeiURL = "http://" + fakeHost + ":" + mockURL.Port() + "/ola/v2"
	t.Cleanup(func() { qimeiURL = prevURL })

	var dohHits atomic.Int32
	dohSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dohHits.Add(1)
		if got := r.URL.Query().Get("name"); got != fakeHost {
			t.Errorf("DoH name = %q, want %q", got, fakeHost)
		}
		w.Header().Set("Content-Type", "application/dns-json")
		_, _ = io.WriteString(w, fmt.Sprintf(`{"Status":0,"Answer":[{"name":%q,"type":1,"TTL":30,"data":"127.0.0.1"}]}`, fakeHost+"."))
	}))
	defer dohSrv.Close()

	t.Setenv("YYB_DOH_FALLBACK", "on")
	t.Setenv("YYB_DOH_ENDPOINTS", dohSrv.URL)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	minted, err := MintPCQimei36(ctx, mintedTestGUID, nil)
	if err != nil {
		t.Fatalf("DoH 回退后仍签发失败: %v", err)
	}
	if minted.Qimei36 != mintedTestQimei36 || !IsPCAppstoreQimei36(minted.Qimei36) {
		t.Fatalf("minted qimei36 = %q, want PC 型 %q", minted.Qimei36, mintedTestQimei36)
	}
	if minted.GUID != mintedTestGUID {
		t.Fatalf("minted guid = %q, want %q", minted.GUID, mintedTestGUID)
	}
	if len(profileSeen()) == 0 {
		t.Fatal("mock snowflake 服务端未收到画像")
	}
	if dohHits.Load() == 0 {
		t.Fatal("本地 DNS 异常后未触发 DoH 查询")
	}
}

func TestQimeiProxyHTTPClientPreservesProxyAndDoHTransport(t *testing.T) {
	c := qimeiProxyHTTPClient("http-connect://127.0.0.1:7890", 5*time.Second)
	if c == nil || c.Timeout != 5*time.Second {
		t.Fatalf("unexpected client: %+v", c)
	}
	tr, ok := c.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("transport type = %T, want *http.Transport", c.Transport)
	}
	if tr.Proxy == nil || tr.DialContext == nil {
		t.Fatalf("proxy or DialContext missing: proxy=%v dial=%v", tr.Proxy != nil, tr.DialContext != nil)
	}

	direct := qimeiProxyHTTPClient("", 0)
	if direct == nil || direct.Timeout != appstoreRegisterTimeout {
		t.Fatalf("direct default client = %+v", direct)
	}
}
