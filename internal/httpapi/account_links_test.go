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
)

func TestAccountLinkURLUsesForwardedPublicAddress(t *testing.T) {
	app := &App{}
	req := httptest.NewRequest("POST", "http://yyb-go:8000/api/account-links", nil)
	req.Host = "192.168.9.83:8000"
	req.Header.Set("X-Forwarded-Host", "yyb.example.com")
	req.Header.Set("X-Forwarded-Proto", "https")
	got := app.accountLinkURL(req, "abc123")
	want := "https://yyb.example.com/account-link/abc123"
	if got != want {
		t.Fatalf("accountLinkURL() = %q, want %q", got, want)
	}
}

func TestAccountLinkURLUsesForwardedParameter(t *testing.T) {
	app := &App{}
	req := httptest.NewRequest("POST", "http://yyb-go:8000/api/account-links", nil)
	req.Host = "192.168.9.83:8000"
	req.Header.Set("Forwarded", `for=192.0.2.10;proto=https;host="public.example:443"`)
	got := app.accountLinkURL(req, "abc123")
	want := "https://public.example:443/account-link/abc123"
	if got != want {
		t.Fatalf("accountLinkURL() = %q, want %q", got, want)
	}
}

func TestAccountLinkURLRejectsMalformedForwardedHost(t *testing.T) {
	app := &App{}
	req := httptest.NewRequest("POST", "http://yyb-go:8000/api/account-links", nil)
	req.Host = "192.168.9.83:8000"
	req.Header.Set("X-Forwarded-Host", "https://evil.example/path")
	got := app.accountLinkURL(req, "abc123")
	want := "http://192.168.9.83:8000/account-link/abc123"
	if got != want {
		t.Fatalf("accountLinkURL() = %q, want %q", got, want)
	}
}

func TestCreateUpdateLinkRejectsExistingLinkBeforeInsert(t *testing.T) {
	app, err := NewApp(Config{ResourceRoot: t.TempDir(), RequestTimeout: time.Second})
	if err != nil {
		t.Fatalf("NewApp() error = %v", err)
	}
	defer app.Close()
	account, err := app.db.UpsertAccount(context.Background(), "link-api-openid", "buffer", nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("UpsertAccount() error = %v", err)
	}
	request := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/account-links", strings.NewReader(`{"kind":"update","ref":"1","ttl_seconds":600}`))
		req.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		app.handleAccountLinksAPI(response, req)
		return response
	}
	first := request()
	if first.Code != http.StatusOK {
		t.Fatalf("first create status = %d body=%s", first.Code, first.Body.String())
	}
	second := request()
	if second.Code != http.StatusConflict {
		t.Fatalf("second create status = %d body=%s", second.Code, second.Body.String())
	}
	var envelope struct {
		Code int `json:"code"`
		Data struct {
			ExistingCount int `json:"existing_count"`
		} `json:"data"`
	}
	if err := json.Unmarshal(second.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode conflict response: %v", err)
	}
	if envelope.Code != http.StatusConflict || envelope.Data.ExistingCount != 1 {
		t.Fatalf("conflict envelope = %#v, want 409 and one existing link", envelope)
	}
	links, err := app.db.ListAccountLinks(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListAccountLinks() error = %v", err)
	}
	if len(links) != 1 || links[0].AccountID != account.ID {
		t.Fatalf("stored links = %#v, want exactly the first link", links)
	}
}

func TestCreateAddLinksAllowsMultipleConcurrentIndependentLinks(t *testing.T) {
	app, err := NewApp(Config{ResourceRoot: t.TempDir(), RequestTimeout: time.Second})
	if err != nil {
		t.Fatalf("NewApp() error = %v", err)
	}
	defer app.Close()
	if _, err := app.db.UpsertAccount(context.Background(), "base-add-openid", "buffer", nil, nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("UpsertAccount() error = %v", err)
	}
	type createResp struct {
		ID            int64            `json:"id"`
		URL           string           `json:"url"`
		ExistingCount int              `json:"existing_count"`
		Existing      []map[string]any `json:"existing"`
	}
	createAdd := func() createResp {
		req := httptest.NewRequest(http.MethodPost, "/api/account-links", strings.NewReader(`{"kind":"add","ref":"1","ttl_seconds":600}`))
		req.Header.Set("Content-Type", "application/json")
		resp := httptest.NewRecorder()
		app.Handler().ServeHTTP(resp, req)
		if resp.Code != http.StatusOK {
			t.Fatalf("create add link status = %d body=%s", resp.Code, resp.Body.String())
		}
		var env struct {
			Code int        `json:"code"`
			Data createResp `json:"data"`
		}
		if err := json.Unmarshal(resp.Body.Bytes(), &env); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		return env.Data
	}

	first := createAdd()
	second := createAdd()
	third := createAdd()
	if first.ExistingCount != 0 || second.ExistingCount != 1 || third.ExistingCount != 2 {
		t.Fatalf("existing counts = (%d, %d, %d), want (0, 1, 2)", first.ExistingCount, second.ExistingCount, third.ExistingCount)
	}
	if first.URL == second.URL || second.URL == third.URL || first.URL == third.URL {
		t.Fatalf("expected distinct URLs, got %q / %q / %q", first.URL, second.URL, third.URL)
	}

	tokenOf := func(rawURL string) string {
		parts := strings.Split(strings.TrimRight(rawURL, "/"), "/")
		return parts[len(parts)-1]
	}
	firstHash := accountLinkTokenHash(tokenOf(first.URL))
	secondHash := accountLinkTokenHash(tokenOf(second.URL))
	thirdHash := accountLinkTokenHash(tokenOf(third.URL))

	firstLink, err := app.db.GetAccountLinkByHash(context.Background(), firstHash)
	if err != nil {
		t.Fatalf("GetAccountLinkByHash(first) = %v", err)
	}
	consumed, err := app.db.ConsumeAccountLink(context.Background(), firstLink.ID)
	if err != nil || !consumed {
		t.Fatalf("ConsumeAccountLink(first) = (%t, %v), want (true, nil)", consumed, err)
	}
	if err := app.db.DeleteAccountLink(context.Background(), firstLink.ID, nil); err != nil {
		t.Fatalf("DeleteAccountLink(first) = %v", err)
	}

	if _, err := app.db.GetAccountLinkByHash(context.Background(), secondHash); err != nil {
		t.Fatalf("second add link should stay active after consuming first: %v", err)
	}
	if _, err := app.db.GetAccountLinkByHash(context.Background(), thirdHash); err != nil {
		t.Fatalf("third add link should stay active after consuming first: %v", err)
	}

	revokeReq := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/account-links/%d/revoke", second.ID), nil)
	revokeResp := httptest.NewRecorder()
	app.Handler().ServeHTTP(revokeResp, revokeReq)
	if revokeResp.Code != http.StatusOK {
		t.Fatalf("revoke second link status = %d body=%s", revokeResp.Code, revokeResp.Body.String())
	}

	if _, err := app.db.GetAccountLinkByHash(context.Background(), secondHash); err == nil {
		t.Fatal("revoked second link still resolvable")
	}
	thirdLink, err := app.db.GetAccountLinkByHash(context.Background(), thirdHash)
	if err != nil || thirdLink.UsedAt != nil || thirdLink.RevokedAt != nil || thirdLink.ExpiresAt <= time.Now().Unix() {
		t.Fatalf("third link after revoking second = (%#v, %v), want active", thirdLink, err)
	}
}

func TestCreateAddLinksEnforcesActiveCap(t *testing.T) {
	app, err := NewApp(Config{ResourceRoot: t.TempDir(), RequestTimeout: time.Second})
	if err != nil {
		t.Fatalf("NewApp() error = %v", err)
	}
	defer app.Close()
	if _, err := app.db.UpsertAccount(context.Background(), "cap-add-openid", "buffer", nil, nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("UpsertAccount() error = %v", err)
	}

	postAdd := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/account-links", strings.NewReader(`{"kind":"add","ref":"1","ttl_seconds":600}`))
		req.Header.Set("Content-Type", "application/json")
		resp := httptest.NewRecorder()
		app.Handler().ServeHTTP(resp, req)
		return resp
	}

	var firstID int64
	for i := 0; i < maxActiveAddLinks; i++ {
		resp := postAdd()
		if resp.Code != http.StatusOK {
			t.Fatalf("create add link #%d status = %d body=%s", i+1, resp.Code, resp.Body.String())
		}
		if i == 0 {
			var env struct {
				Data struct {
					ID int64 `json:"id"`
				} `json:"data"`
			}
			_ = json.Unmarshal(resp.Body.Bytes(), &env)
			firstID = env.Data.ID
		}
	}

	blocked := postAdd()
	if blocked.Code != http.StatusConflict {
		t.Fatalf("over-cap status = %d body=%s, want 409", blocked.Code, blocked.Body.String())
	}
	var env struct {
		Code int `json:"code"`
		Data struct {
			Code          string `json:"code"`
			ExistingCount int    `json:"existing_count"`
		} `json:"data"`
	}
	if err := json.Unmarshal(blocked.Body.Bytes(), &env); err != nil {
		t.Fatalf("decode cap conflict: %v", err)
	}
	if env.Code != http.StatusConflict || env.Data.Code != "active_add_link_limit_reached" || env.Data.ExistingCount != maxActiveAddLinks {
		t.Fatalf("cap envelope = %#v, want code=409 data.code=active_add_link_limit_reached existing_count=%d", env, maxActiveAddLinks)
	}

	revokeReq := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/account-links/%d/revoke", firstID), nil)
	revokeResp := httptest.NewRecorder()
	app.Handler().ServeHTTP(revokeResp, revokeReq)
	if revokeResp.Code != http.StatusOK {
		t.Fatalf("revoke first link status = %d body=%s", revokeResp.Code, revokeResp.Body.String())
	}
	if next := postAdd(); next.Code != http.StatusOK {
		t.Fatalf("create add link after revoke status = %d body=%s", next.Code, next.Body.String())
	}
}
