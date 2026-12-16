package qr

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"
)

// TestLiveAppstoreSubscriptionMakesMintedGuidPassGateway 用于可选实网联调，
// 默认跳过；设置 YYB_LIVE_APPSTORE=1 时运行。
func TestLiveAppstoreSubscriptionMakesMintedGuidPassGateway(t *testing.T) {
	if os.Getenv("YYB_LIVE_APPSTORE") != "1" {
		t.Skip("set YYB_LIVE_APPSTORE=1 to run live Appstore gateway test")
	}
	t.Cleanup(stopAllAppstoreSubscriptions)

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	dev, err := mintAppstoreDevice(ctx, appstoreDialOptions{Timeout: 10 * time.Second})
	if err != nil {
		t.Fatalf("mintAppstoreDevice: %v", err)
	}
	t.Logf("minted guid=%s", dev.GUID)

	if status, body := liveAppstoreOAuthStatus(t, dev.GUID); status != http.StatusOK {
		t.Fatalf("oauth with live subscription = %d body=%s, want 200", status, body)
	}

	stopAllAppstoreSubscriptions()
	deadline := time.Now().Add(8 * time.Second)
	for {
		status, body := liveAppstoreOAuthStatus(t, dev.GUID)
		if status == http.StatusForbidden {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("oauth after stopping subscription = %d body=%s, want 403", status, body)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func liveAppstoreOAuthStatus(t *testing.T, guid string) (int, string) {
	t.Helper()
	url := fmt.Sprintf("https://yybadaccess.3g.qq.com/pc_yyb/pcyyb_oauth?login_type=WX&code=%s&state=%s", "00000000000000000000000000000000", guid)
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("User-Agent", appstoreUserAgent)
	req.Header.Set("Referer", appstoreReferer)
	req.Header.Set("Cookie", "guid="+guid)
	client := &http.Client{
		Timeout:   15 * time.Second,
		Transport: &http.Transport{Proxy: nil},
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("oauth request: %v", err)
	}
	defer resp.Body.Close()
	body := make([]byte, 200)
	n, _ := resp.Body.Read(body)
	return resp.StatusCode, string(body[:n])
}
