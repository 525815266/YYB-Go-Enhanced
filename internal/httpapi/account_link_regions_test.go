package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"yyb_go/internal/proxysource"
	"yyb_go/internal/store"
)

func TestAccountLinkRegionalSelectionAndScanOnlyPolicy(t *testing.T) {
	ctx := context.Background()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ip/203.0.113.9":
			fmt.Fprint(w, `{"status":"success","regionName":"山东","city":"济南市","query":"203.0.113.9"}`)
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
	setLocationEndpoints(t, upstream.URL+"/ip/", "", upstream.URL+"/provinces", upstream.URL+"/cities?province=")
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
	if err := app.saveNewAccountProxy(ctx, base.ID, true, accountProxyIn{ScanOnly: true}, proxysource.Spec{Mode: "api"}); err != nil {
		t.Fatal(err)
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
}
