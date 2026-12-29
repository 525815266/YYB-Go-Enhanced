package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"yyb_go/internal/auth"
	"yyb_go/internal/store"
)

func TestDeleteExpiredMemberAfterStatusCleanup(t *testing.T) {
	fake, server := newFakeQingLong(t)
	app, handler, _ := newRunsTestApp(t, server.URL)
	ctx := context.Background()
	member, err := app.db.UpsertAccount(ctx, "expired-member", "buffer", nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{1, member.ID} {
		if err := app.db.SetAccountFleet(ctx, id, 1); err != nil {
			t.Fatal(err)
		}
	}
	fake.crons = append(fake.crons, qingLongCron{ID: 77, Name: "[YYB:2] managed", Command: "task repo/MDHY.js"})
	fake.envs = append(fake.envs, qingLongEnv{ID: 41, Name: "YYB_SERVER", Value: "yyb-go:8000@1\nyyb-go:8000@2"})
	if _, err = app.db.UpsertAccountScriptJob(ctx, member.ID, "MDHY.js", 77, "0 8 * * *"); err != nil {
		t.Fatal(err)
	}
	status := apiRequest(t, handler, "POST", "/accounts/status", map[string]any{"ref": "2", "status": "expired"})
	if status.Code != 200 {
		t.Fatal(status.Code, status.Body.String())
	}
	if jobs, err := app.db.ListAccountScriptJobs(ctx, member.ID); err != nil || len(jobs) != 0 {
		t.Errorf("stale job after manual expiry: %v %v", jobs, err)
	}
	fake.mu.Lock()
	fake.failDeleteCrons = true // this panel rejects deletion of a missing task
	fake.mu.Unlock()
	res := apiRequest(t, handler, "DELETE", "/accounts?account_id=2", nil)
	if res.Code != 200 || !strings.Contains(res.Body.String(), `"deleted":2`) {
		t.Fatalf("second cleanup: %d %s", res.Code, res.Body.String())
	}
	if _, err := app.db.GetAccount(ctx, member.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("expired member still present", err)
	}
	if p, err := app.db.GetAccount(ctx, 1); err != nil || p.FleetPrimaryID != nil {
		t.Fatal("primary should survive as standalone", err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.deletedIDs) != 1 || fake.deletedIDs[0] != 77 || len(fake.envs) != 1 || fake.envs[0].Value != "yyb-go:8000@1" {
		t.Fatal("unexpected panel edits")
	}
}

func TestConcurrentDeleteOnlyCleansPanelOnce(t *testing.T) {
	fake, _ := newFakeQingLong(t)
	fake.envs = []qingLongEnv{{ID: 1, Name: "YYB_SERVER", Value: "yyb-go:8000@1"}}
	reached, release := make(chan struct{}, 1), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "DELETE" && r.URL.Path == "/open/envs" {
			reached <- struct{}{}
			<-release
		}
		fake.serveHTTP(w, r)
	}))
	defer server.Close()
	app, handler, _ := newRunsTestApp(t, server.URL)
	if err := app.db.SetAccountStatus(context.Background(), 1, "expired"); err != nil {
		t.Fatal(err)
	}
	statuses := make(chan int, 2)
	submit := func() {
		req := httptest.NewRequest("DELETE", "/accounts?account_id=1", nil)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		statuses <- w.Code
	}
	go submit()
	select {
	case <-reached:
	case code := <-statuses:
		close(release)
		t.Fatalf("cleanup never reached panel: %d", code)
	}
	go submit()
	close(release)
	a, b := <-statuses, <-statuses
	if a != 200 {
		a, b = b, a
	}
	if a != 200 || (b != 404 && b != 409) || len(reached) != 0 {
		t.Fatalf("duplicate delete: %d, %d repeated panel calls=%d", a, b, len(reached))
	}
}

func TestDeleteExpiredAccountSkipsStaleAndReusedJobIDs(t *testing.T) {
	fake, server := newFakeQingLong(t)
	app, handler, ref := newRunsTestApp(t, server.URL)
	ctx := context.Background()
	if err := app.db.SetAccountStatus(ctx, 1, "expired"); err != nil {
		t.Fatal(err)
	}
	fake.crons = append(fake.crons, qingLongCron{ID: 77, Name: "[YYB:11] another account"})
	for _, id := range []int64{1, 77, 88} {
		if _, err := app.db.UpsertAccountScriptJob(ctx, 1, fmt.Sprintf("job%d.js", id), id, "0 8 * * *"); err != nil {
			t.Fatal(err)
		}
	}
	res := apiRequest(t, handler, "DELETE", "/accounts?account_id="+ref, nil)
	if res.Code != 200 || !strings.Contains(res.Body.String(), `"tasks_deleted":0`) {
		t.Errorf("delete response %d %s", res.Code, res.Body.String())
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.deletedIDs) > 0 {
		t.Fatalf("sent stale / unrelated task IDs %v", fake.deletedIDs)
	}
}

func TestDeleteRejectsPanelBusinessFailureAndReportsStage(t *testing.T) {
	fake, _ := newFakeQingLong(t)
	fake.envs = []qingLongEnv{{ID: 5, Name: "YYB_SERVER", Value: "yyb-go:8000@1"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/open/envs" && r.Method == "DELETE" {
			fmt.Fprint(w, `{"code":403,"message":"fixture-private-panel-detail"}`)
			return
		}
		fake.serveHTTP(w, r)
	}))
	defer server.Close()
	app, handler, ref := newRunsTestApp(t, server.URL)
	ctx := context.Background()
	if err := app.db.SetAccountStatus(ctx, 1, "expired"); err != nil {
		t.Fatal(err)
	}
	res := apiRequest(t, handler, "DELETE", "/accounts?account_id="+ref, nil)
	if res.Code != 502 || strings.Contains(res.Body.String(), "fixture-private") || !strings.Contains(res.Body.String(), "面板环境变量") {
		t.Errorf("unexpected error: %d %s", res.Code, res.Body.String())
	}
	if _, err := app.db.GetAccount(ctx, 1); err != nil {
		t.Errorf("lost account after failed panel cleanup: %v", err)
	}
	app.events.Close()
	entries, err := app.db.ListSystemLogs(ctx, store.SystemLogFilter{Category: "management", AccountID: 1, Limit: 10})
	if err != nil || len(entries) != 1 {
		t.Fatalf("missing management event: count=%d err=%v", len(entries), err)
	}
	e := entries[0]
	if e.Event != "management.failed" || !strings.Contains(string(e.Details), `"management_stage":"panel_env_delete"`) || strings.Contains(string(e.Details), "fixture-private") {
		t.Fatalf("bad diagnostics: %s %s", e.Event, e.Details)
	}
}

func TestDeleteGuardRejectsReusedAccountID(t *testing.T) {
	app, handler, ref := newRunsTestApp(t, "")
	res := apiRequest(t, handler, "DELETE", "/accounts?account_id="+ref, map[string]any{"expected_openid": "previous-openid"})
	if res.Code != 409 {
		t.Fatalf("guard status %d", res.Code)
	}
	if _, err := app.db.GetAccount(context.Background(), 1); err != nil {
		t.Fatal("different account was deleted", err)
	}
}

func TestExpiredDeletionNeedsSeparateAdminConfirmation(t *testing.T) {
	ctx := context.Background()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "fixture-upstream-secret", http.StatusForbidden)
	}))
	defer server.Close()
	app, err := NewApp(Config{ResourceRoot: t.TempDir(), AuthDriver: "sqlite", QingLongURL: server.URL, QingLongClientID: "fixture", QingLongSecret: "fixture-secret"})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	owner, err := app.auth.CreateUser(ctx, "owner", "Owner", "test-password", "user")
	if err != nil {
		t.Fatal(err)
	}
	admin := &auth.User{ID: 999, Role: "admin"}
	acc, err := app.db.UpsertAccount(ctx, "test-openid", "buffer", nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = app.auth.ClaimAccount(ctx, acc.ID, owner.ID); err != nil {
		t.Fatal(err)
	}
	submit := func(user *auth.User, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("DELETE", "/accounts?account_id=1", strings.NewReader(body))
		w := httptest.NewRecorder()
		app.handleAccountsRoot(w, r.WithContext(context.WithValue(ctx, authUserKey, user)))
		return w
	}
	if w := submit(admin, ""); w.Code != 502 || strings.Contains(w.Body.String(), "local_only_key") {
		t.Fatalf("live account permitted local-only delete: %d", w.Code)
	}
	if err = app.db.SetAccountStatus(ctx, acc.ID, "expired"); err != nil {
		t.Fatal(err)
	}
	if w := submit(owner, ""); w.Code != 502 || strings.Contains(w.Body.String(), "local_only_key") {
		t.Fatalf("non-admin got confirmation: %d", w.Code)
	}
	w := submit(admin, "")
	var resp struct {
		Data accountDeleteRequest `json:"data"`
	}
	if w.Code != 502 || json.Unmarshal(w.Body.Bytes(), &resp) != nil || resp.Data.LocalOnlyKey == "" || strings.Contains(w.Body.String(), "fixture") {
		t.Fatal("missing admin confirmation or leaked panel data")
	}
	retry, _ := json.Marshal(resp.Data)
	if got := submit(owner, string(retry)); got.Code != 403 {
		t.Fatalf("owner reused admin confirmation: %d", got.Code)
	}
	if got := submit(admin, `{"local_only_key":"wrong","expires_at":4102444800}`); got.Code != 409 {
		t.Fatalf("forged key accepted: %d", got.Code)
	}
	if err = app.db.SetAccountStatus(ctx, 1, "alive"); err != nil {
		t.Fatal(err)
	}
	if got := submit(admin, string(retry)); got.Code != 409 {
		t.Fatalf("account changed but delete returned %d", got.Code)
	}
	if err = app.db.SetAccountStatus(ctx, 1, "expired"); err != nil {
		t.Fatal(err)
	}
	if w = submit(admin, ""); w.Code != 502 || json.Unmarshal(w.Body.Bytes(), &resp) != nil {
		t.Fatal("retry not available")
	}
	retry, _ = json.Marshal(resp.Data)
	if got := submit(admin, string(retry)); got.Code != 200 || !strings.Contains(got.Body.String(), `"qinglong_cleanup":"local_only"`) {
		t.Fatalf("local confirmation status %d", got.Code)
	}
	if _, err = app.db.GetAccount(ctx, 1); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("local account remains", err)
	}
	if _, err = app.auth.AccountOwner(ctx, 1); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("claim remains", err)
	}
	if got := submit(admin, string(retry)); got.Code != 404 {
		t.Fatalf("repeat delete status: %d", got.Code)
	}
}

func TestManualExpiryByIDIgnoresOtherAccountsUIN(t *testing.T) {
	ctx := context.Background()
	app, handler, _ := newRunsTestApp(t, "")
	other, err := app.db.UpsertAccount(ctx, "another-openid", "buffer", nil, nil, nil, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.db.SetAccountUIN(ctx, other.ID, 1); err != nil {
		t.Fatal(err)
	}
	for _, body := range []map[string]any{{"ref": "2", "account_id": 1, "status": "expired"}, {"account_id": 0, "status": "expired"}} {
		if got := apiRequest(t, handler, "POST", "/accounts/status", body); got.Code != 400 {
			t.Fatalf("ambiguous target: %d", got.Code)
		}
	}
	if w := apiRequest(t, handler, "POST", "/accounts/status", map[string]any{"account_id": 1, "status": "expired"}); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	first, err := app.db.GetAccount(ctx, 1)
	if err != nil || accountStatus(first) != "expired" {
		t.Fatal("selected account not expired", err)
	}
	second, err := app.db.GetAccount(ctx, other.ID)
	if err != nil || second.LoginBuffer != "buffer" {
		t.Fatal("unrelated account changed", err)
	}
}
