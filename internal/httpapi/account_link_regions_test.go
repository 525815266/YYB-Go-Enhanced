package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"yyb_go/internal/protocol"
	"yyb_go/internal/store"
)

func TestAccountLinkRegionalSelectionAndScanOnlyPolicy(t *testing.T) {
	ctx := context.Background()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ip/203.0.113.9":
			fmt.Fprint(w, `{"status":"success","regionName":"山东","city":"济南市","query":"203.0.113.9"}`)
		case "/reverse":
			fmt.Fprint(w, `{"address":{"state":"山东省","city":"潍坊市"}}`)
		case "/provinces":
			fmt.Fprint(w, `{"data":[{"code":"370000","name":"山东省"}]}`)
		case "/cities":
			if r.URL.Query().Get("province") != "370000" {
				http.Error(w, "wrong province", 400)
				return
			}
			fmt.Fprint(w, `{"data":[{"code":"370100","name":"济南市"},{"code":"370700","name":"潍坊市"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	setLocationEndpoints(t, upstream.URL+"/ip/", upstream.URL+"/reverse", upstream.URL+"/provinces", upstream.URL+"/cities?province=")
	app := newLocationTestApp(t)
	defer app.Close()
	base, err := app.db.UpsertAccount(ctx, "base", "buffer", nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	token, hash, err := newAccountLinkToken()
	if err != nil {
		t.Fatal(err)
	}
	link, err := app.db.CreateAccountLinkWithChannels(ctx, hash, "", "add", base.ID, nil, "", time.Now().Add(time.Minute).Unix(), "appstore", false, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path, ip, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/account-link/"+token+path, strings.NewReader(body))
		req.RemoteAddr = ip + ":9000"
		w := httptest.NewRecorder()
		app.handleAccountLink(w, req)
		return w
	}
	if w := request("POST", "/regions", "203.0.113.9", "{}"); w.Code != 404 {
		t.Fatalf("region route without provider = %d", w.Code)
	}
	profile, err := app.db.CreateProxyProviderProfile(ctx, "fixture", "ipzan", "http", "https://example.invalid/extract?token=private-fixture")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.UpsertAccountProxySetting(ctx, base.ID, "api", "http", "", "", &profile.ID, "370100", "山东省", "济南市", 300, nil); err != nil {
		t.Fatal(err)
	}
	if w := request("POST", "/regions", "192.168.0.2", "{}"); w.Code != 502 {
		t.Fatalf("private network result = %d", w.Code)
	}
	if w := request("POST", "/regions", "203.0.113.9", "{}"); w.Code != 200 || !strings.Contains(w.Body.String(), "370100") || strings.Contains(w.Body.String(), "203.0.113.9") || strings.Contains(w.Body.String(), "private-fixture") {
		t.Fatalf("region result = %d %s", w.Code, w.Body.String())
	}
	if w := request("POST", "/qr", "203.0.113.9", `{"region":{"province_code":"370000","city_code":"110100"}}`); w.Code != 422 {
		t.Fatalf("cross-province city should be rejected before extracting a proxy = %d %s", w.Code, w.Body.String())
	}
	chosen, err := app.resolveLinkScanRegion(ctx, linkScanRegion{"370000", "370700"})
	if err != nil || chosen.RegionCity != "潍坊市" || regionalScanExitMatches(proxyExitProbe{City: "济南市", Region: "山东"}, chosen) || !regionalScanExitMatches(proxyExitProbe{City: "潍坊", Region: "山东"}, chosen) {
		t.Fatalf("manual city and exit match = %+v, %v", chosen, err)
	}
	member, err := app.db.SaveAccountLinkScan(ctx, link, nil, nil, "appstore", "new", "buffer", nil, nil, nil, nil, nil, store.AccountLinkScanOptions{ScanOnlyProxy: true})
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := app.db.GetAccountProxySetting(ctx, member.ID)
	if err != nil || fresh.Mode != "direct" || fresh.ProviderProfileID != nil || fresh.RegionCode != "" {
		t.Fatalf("new account policy = %+v, %v", fresh, err)
	}
	original, err := app.db.GetAccountProxySetting(ctx, base.ID)
	if err != nil || original.Mode != "api" || original.RegionCode != "370100" {
		t.Fatalf("original account policy = %+v, %v", original, err)
	}
	creds := protocol.LoginBufferCredentials{OpenID: member.OpenID, AccessToken: "fixture-access", RefreshToken: "fixture-refresh", ExpiresAt: time.Now().Add(-time.Minute).Unix()}
	if _, err := app.db.UpsertAccountProxySetting(ctx, member.ID, "api", "http", "", "", &profile.ID, "370100", "山东省", "济南市", 300, nil); err != nil {
		t.Fatal(err)
	}
	member, err = app.db.SaveAccountLinkScan(ctx, link, member, member, "appstore", member.OpenID, "updated", nil, nil, nil, creds.ToMapForScan(), nil, store.AccountLinkScanOptions{ScanOnlyProxy: true})
	if err != nil {
		t.Fatal(err)
	}
	assertScanKeepAliveDirect(t, app, member)

	// A direct account can create a regional update link without changing its
	// account-level settings or exposing the supplier credentials to the scanner.
	req := httptest.NewRequest("POST", "/api/account-links", strings.NewReader(fmt.Sprintf(`{"kind":"update","ref":"%d","scan_proxy_profile_id":%d}`, member.ID, profile.ID)))
	w := httptest.NewRecorder()
	app.handleAccountLinksAPI(w, req)
	var created struct {
		Data struct {
			ID  int64  `json:"id"`
			URL string `json:"url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); w.Code != 200 || err != nil {
		t.Fatalf("create update link = %d %s", w.Code, w.Body.String())
	}
	update, err := app.db.GetAccountLink(ctx, created.Data.ID)
	if err != nil || update.ScanProxyProfileID == nil || *update.ScanProxyProfileID != profile.ID {
		t.Fatalf("selected profile missing from update link: %v", err)
	}
	token = created.Data.URL[strings.LastIndex(created.Data.URL, "/")+1:]
	if w := request("GET", "/meta", "192.168.0.2", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"regional_proxy_required":true`) || !strings.Contains(w.Body.String(), `"regional_proxy":true`) {
		t.Fatalf("explicit proxy metadata = %d %s", w.Code, w.Body.String())
	}
	if w := request("POST", "/regions", "192.168.0.2", `{"latitude":36.71,"longitude":119.16}`); w.Code != 200 || !strings.Contains(w.Body.String(), "370700") || strings.Contains(w.Body.String(), "119.16") {
		t.Fatalf("mobile city recommendation = %d %s", w.Code, w.Body.String())
	}
	if w := request("POST", "/qr", "192.168.0.2", `{}`); w.Code != 422 {
		t.Fatalf("explicitly configured regional link should require a city = %d", w.Code)
	}
	if _, err := app.db.UpsertAccountProxySetting(ctx, member.ID, "api", "http", "", "", &profile.ID, "370100", "山东省", "济南市", 300, nil); err != nil {
		t.Fatal(err)
	}
	updated, err := app.db.UpdateAccountFromLink(ctx, update, member.OpenID, "new-ticket", nil, nil, nil, creds.ToMapForScan(), true)
	if err != nil || updated.ID != member.ID {
		t.Fatalf("update should retain the same ID: %v", err)
	}
	assertScanKeepAliveDirect(t, app, updated)
}

func assertScanKeepAliveDirect(t *testing.T, app *App, account *store.WechatAccount) {
	t.Helper()
	ctx := context.Background()
	app.cfg.TCPProxy = "http://127.0.0.1:1"
	proxy, fallback, err := app.resolveAccountProxy(ctx, account.ID)
	if proxy != "" || fallback || err != nil || app.keepAliveShouldSkip(ctx, account, time.Now()) {
		t.Fatalf("expected due account to use direct keepalive: proxy set=%t fallback=%t err=%v", proxy != "", fallback, err)
	}
	calls := 0
	app.refreshCredentials = func(_ context.Context, creds protocol.LoginBufferCredentials) (protocol.LoginBufferCredentials, error) {
		calls++
		creds.ExpiresAt = time.Now().Add(2 * time.Hour).Unix()
		return creds, nil
	}
	if _, renewed, err := app.refreshAccount(ctx, account, false); err != nil || !renewed || calls != 1 {
		t.Fatalf("direct refresh calls=%d renewed=%t err=%v", calls, renewed, err)
	}
}

func TestAddAccountLinkSingleChannelSelection(t *testing.T) {
	ctx := context.Background()
	app := newLocationTestApp(t)
	defer app.Close()

	base, err := app.db.UpsertAccount(ctx, "base", "buffer", nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/account-links", strings.NewReader(
		fmt.Sprintf(`{"kind":"add","ref":"%d","allow_multi_channel":false,"product":"gameassist"}`, base.ID),
	))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	app.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("create add link = %d %s", w.Code, w.Body.String())
	}
	var created struct {
		Data struct {
			Product string `json:"product"`
			URL     string `json:"url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created link: %v", err)
	}
	if created.Data.Product != "gameassist" {
		t.Fatalf("created product = %q, want gameassist", created.Data.Product)
	}
	token := created.Data.URL[strings.LastIndex(created.Data.URL, "/")+1:]
	metaReq := httptest.NewRequest(http.MethodGet, "/account-link/"+token+"/meta", nil)
	metaW := httptest.NewRecorder()
	app.Handler().ServeHTTP(metaW, metaReq)
	if metaW.Code != http.StatusOK {
		t.Fatalf("meta status = %d %s", metaW.Code, metaW.Body.String())
	}
	var meta struct {
		Data struct {
			Product           string `json:"product"`
			AllowMultiChannel bool   `json:"allow_multi_channel"`
		} `json:"data"`
	}
	if err := json.Unmarshal(metaW.Body.Bytes(), &meta); err != nil {
		t.Fatalf("decode meta: %v", err)
	}
	if meta.Data.Product != "gameassist" || meta.Data.AllowMultiChannel {
		t.Fatalf("meta = %#v, want product=gameassist allow_multi_channel=false", meta.Data)
	}
}
