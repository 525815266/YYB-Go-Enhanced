package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"yyb_go/internal/eventlog"
	"yyb_go/internal/protocol"
	"yyb_go/internal/store"
)

func TestH5CodeRequiresRedirectURI(t *testing.T) {
	app := newKeepAliveTestApp(t)
	defer app.Close()
	acc := insertKeepAliveTestAccount(t, app, "h5-noredirect", time.Now().Add(time.Hour))
	out := httptest.NewRecorder()
	request := withWXOperation(httptest.NewRequest(http.MethodPost, "/wx/h5code",
		strings.NewReader(fmt.Sprintf(`{"ref":"%d","app_id":"wx1234567890abcdef"}`, acc.ID))), eventlog.OpH5Code)
	app.callWXApp(out, request, false, app.invokeH5Code)
	if out.Code != http.StatusBadGateway {
		t.Fatalf("HTTP status = %d, want 502: %s", out.Code, out.Body.String())
	}
	if !strings.Contains(out.Body.String(), "redirect_uri") {
		t.Fatalf("response should name the missing parameter: %s", out.Body.String())
	}
}

func TestH5CodeBusinessRejectionLeavesAccountAlone(t *testing.T) {
	app := newKeepAliveTestApp(t)
	defer app.Close()
	acc := insertKeepAliveTestAccount(t, app, "h5-rejected", time.Now().Add(time.Hour))
	refreshes := 0
	app.refreshCredentials = func(context.Context, protocol.LoginBufferCredentials) (protocol.LoginBufferCredentials, error) {
		refreshes++
		return protocol.LoginBufferCredentials{}, errors.New("must not refresh for an H5 rejection")
	}
	call := func(context.Context, *store.WechatAccount, string, map[string]any, string, bool) (map[string]any, error) {
		return nil, &protocol.ErrH5OAuthBusinessRejected{Ret: 10004}
	}
	out := httptest.NewRecorder()
	request := withWXOperation(httptest.NewRequest(http.MethodPost, "/wx/h5code",
		strings.NewReader(fmt.Sprintf(`{"ref":"%d","app_id":"wx1234567890abcdef","payload":{"redirect_uri":"https://example.com/login"}}`, acc.ID))), eventlog.OpH5Code)
	app.callWXApp(out, request, false, call)
	if out.Code != http.StatusBadGateway {
		t.Fatalf("HTTP status = %d: %s", out.Code, out.Body.String())
	}
	stored, err := app.db.GetAccount(context.Background(), acc.ID)
	if err != nil || accountStatus(stored) != "alive" {
		t.Fatalf("business rejection changed account status: %v %s", err, accountStatus(stored))
	}
	if refreshes != 0 {
		t.Fatalf("business rejection triggered %d credential refreshes", refreshes)
	}
}

func TestH5SuccessDoesNotClearMiniProgramSessionStrikes(t *testing.T) {
	app := newKeepAliveTestApp(t)
	defer app.Close()
	acc := insertKeepAliveTestAccount(t, app, "h5-circuit-isolation", time.Now().Add(time.Hour))

	for i := 0; i < app.circuit.cfg.SessionDistinctTargets-1; i++ {
		app.circuit.record(acc.ID, fmt.Sprintf("wx-mini-%d", i), eventlog.OpGetCode, circuitAppReject)
	}
	ctx := withWXOperation(httptest.NewRequest(http.MethodPost, "/wx/h5code", nil), eventlog.OpH5Code).Context()
	_, err := app.invokeWXApp(ctx, acc, "wx1234567890abcdef", nil,
		func(context.Context, *store.WechatAccount, string, map[string]any, string, bool) (map[string]any, error) {
			return map[string]any{"code": "synthetic-h5-code"}, nil
		})
	if err != nil {
		t.Fatalf("H5 call failed: %v", err)
	}
	if got := app.circuit.record(acc.ID, "wx-last-mini", eventlog.OpGetCode, circuitAppReject); got != "session" {
		t.Fatalf("mini-program session breaker opened %q, want session; H5 success erased earlier strikes", got)
	}
}

func TestNativeH5SessionFailureDoesNotWriteAccountState(t *testing.T) {
	for _, tc := range []struct {
		name, status, provider string
		failure                error
	}{
		{"retained session", store.StatusSessionOnly, "pcmgr", protocol.ErrCachedSessionUnavailable},
		{"LDPlayer ticket", "alive", "ldplayer", &protocol.ManualAuthRejectedError{Code: -10}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := newKeepAliveTestApp(t)
			defer app.Close()
			ctx := withWXOperation(httptest.NewRequest(http.MethodPost, "/wx/h5code", nil), eventlog.OpH5Code).Context()
			acc, err := app.db.UpsertAccount(ctx, "synthetic-native-h5", "saved-buffer", nil, nil, nil, nil,
				map[string]any{"provider": tc.provider}, &tc.status)
			if err != nil {
				t.Fatal(err)
			}
			app.fetchLoginBuffer = func(context.Context, protocol.LoginBufferCredentials) (string, error) {
				t.Fatal("H5 session failure must not request a new ticket for a native-only account")
				return "", nil
			}
			calls := 0
			_, err = app.invokeWXApp(ctx, acc, "wx1234567890abcdef", nil,
				func(context.Context, *store.WechatAccount, string, map[string]any, string, bool) (map[string]any, error) {
					calls++
					return nil, tc.failure
				})
			if calls != 1 || err != tc.failure {
				t.Errorf("got calls=%d error=%v, want original error with no retries", calls, err)
			}
			saved, err := app.db.GetAccount(ctx, acc.ID)
			if err != nil {
				t.Fatal(err)
			}
			if accountStatus(saved) != tc.status || saved.LoginBuffer != acc.LoginBuffer || !saved.SameAuthorization(acc) {
				t.Fatalf("an H5 failure modified the native account; status=%s, want %s", accountStatus(saved), tc.status)
			}
		})
	}
}

func TestH5CodeRouteRefusesWebsiteAppID(t *testing.T) {
	app := newKeepAliveTestApp(t)
	defer app.Close()
	acc := insertKeepAliveTestAccount(t, app, "h5-website-appid", time.Now().Add(time.Hour))
	out := httptest.NewRecorder()
	request := withWXOperation(httptest.NewRequest(http.MethodPost, "/wx/h5code",
		strings.NewReader(fmt.Sprintf(`{"ref":"%d","app_id":"%s","payload":{"redirect_uri":"https://example.com/login"}}`, acc.ID, websiteAppID))), eventlog.OpH5Code)
	app.callWXApp(out, request, false, app.invokeH5Code)
	if out.Code != http.StatusForbidden {
		t.Fatalf("HTTP status = %d, want 403: %s", out.Code, out.Body.String())
	}
	if !strings.Contains(out.Body.String(), `"appid_denied":true`) {
		t.Fatalf("response missing appid_denied: %s", out.Body.String())
	}
}

func TestH5CodeExplicitDenyStillApplies(t *testing.T) {
	app := newKeepAliveTestApp(t)
	defer app.Close()
	acc := insertKeepAliveTestAccount(t, app, "h5-explicit-deny", time.Now().Add(time.Hour))
	if err := app.appIDs.AddDeny("wx1234567890abcdef", "operator decision"); err != nil {
		t.Fatal(err)
	}
	out := httptest.NewRecorder()
	request := withWXOperation(httptest.NewRequest(http.MethodPost, "/wx/h5code", strings.NewReader(fmt.Sprintf(`{"ref":"%d","app_id":"wx1234567890abcdef","payload":{"redirect_uri":"https://example.com/login"}}`, acc.ID))), eventlog.OpH5Code)
	app.callWXApp(out, request, false, func(context.Context, *store.WechatAccount, string, map[string]any, string, bool) (map[string]any, error) {
		t.Fatal("explicitly denied H5 request reached the protocol")
		return nil, nil
	})
	if out.Code != http.StatusForbidden {
		t.Fatalf("explicit H5 denial = %d, want 403", out.Code)
	}
}

func TestH5AttemptDoesNotFailOverAcrossFleet(t *testing.T) {
	for _, cause := range []error{&protocol.ShortlinkRejectedError{Code: -14}, &protocol.ShortlinkResponseError{Stage: "session_payload"}} {
		app, primary, _ := fleetTestSetup(t)
		calls := 0
		attempt := &protocol.H5AuthorizationAttemptError{Cause: cause}
		ctx := withWXOperation(httptest.NewRequest(http.MethodPost, "/wx/h5code", nil), eventlog.OpH5Code).Context()
		_, err := app.invokeWithFleet(ctx, primary, "wx1234567890abcdef", nil, func(context.Context, *store.WechatAccount, string, map[string]any, string, bool) (map[string]any, error) {
			calls++
			return nil, attempt
		})
		if !errors.Is(err, attempt) || calls != 1 {
			t.Fatalf("H5 confirmation replayed across channels: calls=%d err=%v", calls, err)
		}
	}
}

func TestH5FleetPrefersNonAppstoreMember(t *testing.T) {
	app := newKeepAliveTestApp(t)
	defer app.Close()
	ctx := context.Background()
	statusAlive := "alive"
	statusExpired := "expired"
	exp := time.Now().Add(time.Hour).Unix()

	primary, err := app.db.UpsertAccount(ctx, "wx-appstore-primary", "ticket-a", nil, nil, nil, nil,
		map[string]any{"accesstoken": "a", "refreshtoken": "ra", "expires_at": exp}, &statusAlive)
	if err != nil {
		t.Fatal(err)
	}
	pcmgrMember, err := app.db.UpsertAccount(ctx, "pcmgr:member-b", "ticket-b", nil, nil, nil, nil,
		map[string]any{"provider": "pcmgr", "pcmgr": map[string]any{"token": "b"}}, &statusAlive)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.db.SetAccountFleet(ctx, primary.ID, primary.ID); err != nil {
		t.Fatal(err)
	}
	if err := app.db.SetAccountFleet(ctx, pcmgrMember.ID, primary.ID); err != nil {
		t.Fatal(err)
	}
	primary, err = app.db.GetAccount(ctx, primary.ID)
	if err != nil {
		t.Fatal(err)
	}
	fleetLRU.mu.Lock()
	delete(fleetLRU.last, primary.ID)
	delete(fleetLRU.last, pcmgrMember.ID)
	fleetLRU.mu.Unlock()

	var picked int64
	call := func(_ context.Context, acc *store.WechatAccount, _ string, _ map[string]any, _ string, _ bool) (map[string]any, error) {
		picked = acc.ID
		return map[string]any{"code": "ok"}, nil
	}

	// Default enabled: OpH5Code prefers non-appstore pcmgr member even when appstore has lower ID/LRU.
	h5Ctx := withWXOperation(httptest.NewRequest(http.MethodPost, "/wx/h5code", nil), eventlog.OpH5Code).Context()
	if _, err := app.invokeWithFleet(h5Ctx, primary, "wx1234567890abcdef", nil, call); err != nil {
		t.Fatalf("OpH5Code dispatch failed: %v", err)
	}
	if picked != pcmgrMember.ID {
		t.Fatalf("OpH5Code picked %d, want non-appstore pcmgr member %d", picked, pcmgrMember.ID)
	}

	// Reset LRU: OpGetCode keeps normal ordering (primary appstore first).
	fleetLRU.mu.Lock()
	delete(fleetLRU.last, primary.ID)
	delete(fleetLRU.last, pcmgrMember.ID)
	fleetLRU.mu.Unlock()
	codeCtx := withWXOperation(httptest.NewRequest(http.MethodPost, "/wxapp/getCode", nil), eventlog.OpGetCode).Context()
	if _, err := app.invokeWithFleet(codeCtx, primary, "wx1234567890abcdef", nil, call); err != nil {
		t.Fatalf("OpGetCode dispatch failed: %v", err)
	}
	if picked != primary.ID {
		t.Fatalf("OpGetCode picked %d, want primary appstore %d", picked, primary.ID)
	}

	// Disabled preference: OpH5Code falls back to normal ordering (appstore first).
	app.h5PreferNonAppstore.Store(false)
	fleetLRU.mu.Lock()
	delete(fleetLRU.last, primary.ID)
	delete(fleetLRU.last, pcmgrMember.ID)
	fleetLRU.mu.Unlock()
	if _, err := app.invokeWithFleet(h5Ctx, primary, "wx1234567890abcdef", nil, call); err != nil {
		t.Fatalf("OpH5Code (toggle off) failed: %v", err)
	}
	if picked != primary.ID {
		t.Fatalf("OpH5Code with preference disabled picked %d, want primary appstore %d", picked, primary.ID)
	}

	// Enabled preference with expired pcmgr member: OpH5Code uses alive appstore primary.
	app.h5PreferNonAppstore.Store(true)
	if err := app.db.SetAccountStatus(ctx, pcmgrMember.ID, statusExpired); err != nil {
		t.Fatal(err)
	}
	if _, err := app.invokeWithFleet(h5Ctx, primary, "wx1234567890abcdef", nil, call); err != nil {
		t.Fatalf("OpH5Code (pcmgr expired) failed: %v", err)
	}
	if picked != primary.ID {
		t.Fatalf("OpH5Code with expired pcmgr picked %d, want alive primary %d", picked, primary.ID)
	}
}

// A code request that reached the upstream and came back without a code
// denies that AppID once the outcome repeats on a second account: one
// bursted account failing everything must not deny AppIDs other accounts
// still succeed on, but a dangerous AppID fails everywhere.
func TestDynamicDenyLearnsCodelessAppID(t *testing.T) {
	app := newKeepAliveTestApp(t)
	defer app.Close()
	acc1 := insertKeepAliveTestAccount(t, app, "dyn-deny-learn-1", time.Now().Add(time.Hour))
	acc2 := insertKeepAliveTestAccount(t, app, "dyn-deny-learn-2", time.Now().Add(time.Hour))
	call := func(context.Context, *store.WechatAccount, string, map[string]any, string, bool) (map[string]any, error) {
		return nil, protocol.ErrLoginCodeUnavailable
	}
	requestCode := func(acc *store.WechatAccount) *httptest.ResponseRecorder {
		out := httptest.NewRecorder()
		request := withWXOperation(httptest.NewRequest(http.MethodPost, "/wxapp/getCode",
			strings.NewReader(fmt.Sprintf(`{"ref":"%d","app_id":"wxdanger000000001"}`, acc.ID))), eventlog.OpGetCode)
		app.callWXApp(out, request, false, call)
		return out
	}
	if out := requestCode(acc1); out.Code != http.StatusBadGateway {
		t.Fatalf("first account, first failure = %d, want 502: %s", out.Code, out.Body.String())
	}
	if _, denied := app.dynamicAppIDs.check("wxdanger000000001"); denied {
		t.Fatal("one bursted account denied the AppID on its own")
	}
	// A success on another account clears the strike, as it would when the
	// first account was in burst refusal.
	app.dynamicAppIDs.recordSuccess("wxdanger000000001")
	if out := requestCode(acc1); out.Code != http.StatusBadGateway {
		t.Fatalf("after success, failure again = %d, want 502: %s", out.Code, out.Body.String())
	}
	// The failure that reaches the threshold still answers with its own error;
	// only the next request is refused locally.
	if out := requestCode(acc2); out.Code != http.StatusBadGateway {
		t.Fatalf("second account failure = %d, want 502: %s", out.Code, out.Body.String())
	}
	if out := requestCode(acc1); out.Code != http.StatusForbidden {
		t.Fatalf("post-denial request = %d, want 403: %s", out.Code, out.Body.String())
	}
	stored, err := app.db.GetAccount(context.Background(), acc1.ID)
	if err != nil || accountStatus(stored) != "alive" {
		t.Fatalf("learning changed account status: %v %s", err, accountStatus(stored))
	}
	// A failed mini-program login does not establish that an AppID cannot
	// authorize a web callback. Keep the mini-program denial, but let H5 use
	// its own command and business validation.
	out := httptest.NewRecorder()
	request := withWXOperation(httptest.NewRequest(http.MethodPost, "/wx/h5code",
		strings.NewReader(fmt.Sprintf(`{"ref":"%d","app_id":"wxdanger000000001","payload":{"redirect_uri":"https://example.com/login"}}`, acc1.ID))), eventlog.OpH5Code)
	h5Calls := 0
	app.callWXApp(out, request, false, func(context.Context, *store.WechatAccount, string, map[string]any, string, bool) (map[string]any, error) {
		h5Calls++
		return map[string]any{"code": "synthetic-h5-code"}, nil
	})
	if out.Code != http.StatusOK || h5Calls != 1 {
		t.Fatalf("H5 route for learned AppID = %d, calls=%d, want 200/1: %s", out.Code, h5Calls, out.Body.String())
	}
	if _, denied := app.dynamicAppIDs.check("wxdanger000000001"); !denied {
		t.Fatal("H5 success removed the mini-program denial")
	}
}

// Four total failures deny the AppID even when they all come from one
// account, so a single-account deployment is still protected. The HTTP-level
// circuit breaker would defer such a run first, so this tests the learner
// directly.
func TestDynamicDenyTotalStrikesCap(t *testing.T) {
	learned := newDynamicAppIDDeny(nil, 0, nil, false)
	for i := 1; i <= 3; i++ {
		if learned.recordStrike("wxsingle0000000001", 1) {
			t.Fatalf("failure %d denied the AppID before the cap", i)
		}
		if _, denied := learned.check("wxsingle0000000001"); denied {
			t.Fatalf("failure %d denied the AppID before the cap", i)
		}
	}
	if !learned.recordStrike("wxsingle0000000001", 1) {
		t.Fatal("fourth failure did not deny the AppID")
	}
	if _, denied := learned.check("wxsingle0000000001"); !denied {
		t.Fatal("fourth failure did not deny the AppID")
	}
	// One success in between resets the count, the bursted-account case.
	learned = newDynamicAppIDDeny(nil, 0, nil, false)
	learned.recordStrike("wxsingle0000000002", 1)
	learned.recordStrike("wxsingle0000000002", 1)
	learned.recordSuccess("wxsingle0000000002")
	learned.recordStrike("wxsingle0000000002", 1)
	if _, denied := learned.check("wxsingle0000000002"); denied {
		t.Fatal("success in between did not clear the strikes")
	}
}

// An AppID in YYB_CODE_ALLOW_APPIDS is removed from the learned deny list at
// startup, so the allow list wins over anything persisted before.
func TestDynamicDenyAllowListOverridesLearned(t *testing.T) {
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	learned := newDynamicAppIDDeny(db, 0, nil, false)
	if !learned.recordStrike("wxlearnedeny00001", 1) {
		if !learned.recordStrike("wxlearnedeny00001", 2) {
			t.Fatal("two accounts failing did not deny the AppID")
		}
	}
	if _, denied := learned.check("wxlearnedeny00001"); !denied {
		t.Fatal("setup: AppID not learned")
	}
	// A fresh instance on the same database with the allow list forgets it.
	reopened := newDynamicAppIDDeny(db, 0, []string{"wxlearnedeny00001"}, false)
	if _, denied := reopened.check("wxlearnedeny00001"); denied {
		t.Fatal("allow list did not override the learned denial")
	}
	// And the removal survives another open without the allow list.
	again := newDynamicAppIDDeny(db, 0, nil, false)
	if _, denied := again.check("wxlearnedeny00001"); denied {
		t.Fatal("cleared denial came back after reopen")
	}
}

func TestAppIDDenyEndpointListsAndClears(t *testing.T) {
	app := newKeepAliveTestApp(t)
	defer app.Close()
	app.dynamicAppIDs.recordStrike("wxlearndeny0000001", 1)
	app.dynamicAppIDs.recordStrike("wxlearndeny0000001", 2)
	out := httptest.NewRecorder()
	app.handleAppIDDeny(out, httptest.NewRequest(http.MethodGet, "/api/appid-deny", nil))
	if out.Code != http.StatusOK {
		t.Fatalf("GET = %d: %s", out.Code, out.Body.String())
	}
	var listed struct {
		Data struct {
			Denied map[string]string `json:"learned"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if _, ok := listed.Data.Denied["wxlearndeny0000001"]; !ok {
		t.Fatalf("learned AppID missing from list: %s", out.Body.String())
	}
	out = httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/api/appid-deny", strings.NewReader("app_id=wxlearndeny0000001"))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	app.handleAppIDDeny(out, request)
	if out.Code != http.StatusOK {
		t.Fatalf("POST = %d: %s", out.Code, out.Body.String())
	}
	if _, denied := app.dynamicAppIDs.check("wxlearndeny0000001"); denied {
		t.Fatal("cleared AppID still denied")
	}
}

func TestH5CodePreSendManualAuth10FetchesFreshBufferWithoutOAuthRefresh(t *testing.T) {
	app := newKeepAliveTestApp(t)
	defer app.Close()
	acc := insertKeepAliveTestAccount(t, app, "h5-presend-10", time.Now().Add(time.Hour))

	refreshes := 0
	app.refreshCredentials = func(context.Context, protocol.LoginBufferCredentials) (protocol.LoginBufferCredentials, error) {
		refreshes++
		return protocol.LoginBufferCredentials{}, errors.New("OAuth refresh must not run on H5 pre-send -10")
	}
	fetches := 0
	app.fetchLoginBuffer = func(context.Context, protocol.LoginBufferCredentials) (string, error) {
		fetches++
		return "fresh-h5-buffer", nil
	}
	calls := 0
	call := func(_ context.Context, target *store.WechatAccount, _ string, _ map[string]any, _ string, _ bool) (map[string]any, error) {
		calls++
		if calls == 1 {
			return nil, &protocol.ManualAuthRejectedError{Code: -10}
		}
		if target.LoginBuffer != "fresh-h5-buffer" {
			t.Fatalf("expected fresh login buffer on retry, got %q", target.LoginBuffer)
		}
		return map[string]any{"code": "h5-ok"}, nil
	}

	out := httptest.NewRecorder()
	request := withWXOperation(httptest.NewRequest(http.MethodPost, "/wx/h5code",
		strings.NewReader(fmt.Sprintf(`{"ref":"%d","app_id":"wx1234567890abcdef","payload":{"redirect_uri":"https://example.com/login"}}`, acc.ID))), eventlog.OpH5Code)
	app.callWXApp(out, request, false, call)
	if out.Code != http.StatusOK || calls != 2 || fetches != 1 || refreshes != 0 {
		t.Fatalf("unexpected pre-send H5 recovery: http=%d calls=%d fetches=%d refreshes=%d body=%s", out.Code, calls, fetches, refreshes, out.Body.String())
	}
	stored, err := app.db.GetAccount(context.Background(), acc.ID)
	if err != nil || accountStatus(stored) != "alive" {
		t.Fatalf("account state changed unexpectedly: status=%s err=%v", accountStatus(stored), err)
	}
}

func TestH5CodePostAttemptManualAuthNeverReplays(t *testing.T) {
	app := newKeepAliveTestApp(t)
	defer app.Close()
	acc := insertKeepAliveTestAccount(t, app, "h5-postattempt-10", time.Now().Add(time.Hour))

	fetches := 0
	app.fetchLoginBuffer = func(context.Context, protocol.LoginBufferCredentials) (string, error) {
		fetches++
		return "should-not-fetch", nil
	}
	calls := 0
	call := func(context.Context, *store.WechatAccount, string, map[string]any, string, bool) (map[string]any, error) {
		calls++
		return nil, &protocol.H5AuthorizationAttemptError{Cause: &protocol.ManualAuthRejectedError{Code: -10}}
	}

	out := httptest.NewRecorder()
	request := withWXOperation(httptest.NewRequest(http.MethodPost, "/wx/h5code",
		strings.NewReader(fmt.Sprintf(`{"ref":"%d","app_id":"wx1234567890abcdef","payload":{"redirect_uri":"https://example.com/login"}}`, acc.ID))), eventlog.OpH5Code)
	app.callWXApp(out, request, false, call)
	if out.Code != http.StatusBadGateway || calls != 1 || fetches != 0 {
		t.Fatalf("post-attempt H5 failure replayed: http=%d calls=%d fetches=%d body=%s", out.Code, calls, fetches, out.Body.String())
	}
}
