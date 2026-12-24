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
	"yyb_go/internal/pcmgr"
	"yyb_go/internal/protocol"
	"yyb_go/internal/store"
)

func pcMgrTicketFailure(context.Context, *store.WechatAccount, string, map[string]any, string, bool) (map[string]any, error) {
	return nil, &protocol.CodeSessionRecoveryError{Cause: errors.Join(
		&protocol.ShortlinkRejectedError{Code: -14},
		&protocol.ManualAuthRejectedError{Code: -10},
		&pcmgr.BufferRejectedError{Code: 6},
	)}
}

func TestFleetPreservesTicketFailureBeforeExpiredMember(t *testing.T) {
	app, primary, peer := fleetTestSetup(t)
	if err := app.db.SetAccountStatus(context.Background(), peer.ID, "expired"); err != nil {
		t.Fatal(err)
	}
	request := func() *http.Request {
		return withWXOperation(httptest.NewRequest(http.MethodPost, "/wx/code",
			strings.NewReader(fmt.Sprintf(`{"ref":"%d","app_id":"wx1234567890abcdef"}`, primary.ID))), eventlog.OpGetCode)
	}
	w := httptest.NewRecorder()
	app.callWXApp(w, request(), false, pcMgrTicketFailure)
	if w.Code != 502 || !strings.Contains(w.Body.String(), "pcmgr_login_buffer") || strings.Contains(w.Body.String(), "rescan_required") {
		t.Fatalf("lost actual channel error: %d %s", w.Code, w.Body.String())
	}
	if err := app.db.SetAccountStatus(context.Background(), primary.ID, "expired"); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	app.callWXApp(w, request(), false, pcMgrTicketFailure)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"rescan_required":true`) {
		t.Fatalf("all expired: %d %s", w.Code, w.Body.String())
	}
}

func TestPCMgrCompositeRefusalWarnsWithoutExpiring(t *testing.T) {
	app := newKeepAliveTestApp(t)
	defer app.Close()
	app.cfg.NotifyChannel = "pushplus"
	notices := captureNotices(app)
	ctx := withWXOperationContext(context.Background(), eventlog.OpGetCode)
	status := "alive"
	acc, err := app.db.UpsertAccount(ctx, "pcmgr:synthetic", "stub", nil, nil, nil, nil,
		map[string]any{"provider": "pcmgr", "expires_at": time.Now().Add(29 * 24 * time.Hour).Unix()}, &status)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		_, err := app.invokeWXApp(ctx, acc, fmt.Sprintf("wx%016x", i+1), nil, pcMgrTicketFailure)
		var refusal *pcmgr.BufferRejectedError
		if !errors.As(err, &refusal) || refusal.Code != 6 {
			t.Fatal(err)
		}
	}
	saved, err := app.db.GetAccount(ctx, acc.ID)
	if err != nil || !saved.SameAuthorization(acc) || accountStatus(saved) != "alive" || saved.LoginBuffer != acc.LoginBuffer {
		t.Fatal("protocol rejection must not invalidate the authorization")
	}
	if app.circuit.check(acc.ID, "other", eventlog.OpGetCode) == nil {
		t.Error("missing session hold after three distinct refusals")
	}
	if pub := app.enrichAccountPublic(saved); pub.ProtocolHealth != "degraded" || pub.RescanRecommended {
		t.Errorf("protocol warning not exposed separately: health=%q rescan=%t", pub.ProtocolHealth, pub.RescanRecommended)
	}
	if got := notices(); len(got) != 1 || !strings.Contains(got[0].title, "协议异常") {
		t.Error("missing distinct protocol alert")
	}
	app.notifyOffline(saved, "expired", nil)
	if got := notices(); len(got) != 2 {
		t.Error("protocol alert must not suppress a later offline notice")
	}
}

func TestPCMgrRefusalMustMatchAllThreeStages(t *testing.T) {
	app := &protocol.ShortlinkRejectedError{Code: -14}
	manual := &protocol.ManualAuthRejectedError{Code: -10}
	rpc := &pcmgr.RPCError{Command: 20138, Code: 6}
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{errors.Join(app, manual, rpc), true},
		{errors.Join(app, rpc), false},
		{errors.Join(app, manual, &pcmgr.BufferRejectedError{Code: 1}), false},
		{errors.Join(app, manual, &pcmgr.RPCError{Command: 20042, Code: 6}), false},
		{errors.Join(&protocol.ShortlinkRejectedError{Code: -14, Transport: true}, manual, rpc), false},
		{errors.Join(app, manual, context.DeadlineExceeded), false},
	} {
		if pcMgrCompositeRefusal(&protocol.CodeSessionRecoveryError{Cause: tc.err}) != tc.want || pcMgrCompositeRefusal(tc.err) {
			t.Fatalf("incorrect composite refusal decision: %v", tc.err)
		}
	}
}

func TestCircuitUsesFinalAttemptOnce(t *testing.T) {
	for _, tc := range []struct {
		name, op string
		refresh  bool
	}{
		{"ticket", eventlog.OpGetCode, false},
		{"credentials", eventlog.OpGetCode, true},
		{"h5-ticket", eventlog.OpH5Code, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := newKeepAliveTestApp(t)
			defer app.Close()
			ctx := withWXOperationContext(context.Background(), tc.op)
			acc := insertKeepAliveTestAccount(t, app, "retry", time.Now().Add(time.Hour))
			const target = "wx1234567890abcdef"
			calls, refreshes := 0, 0
			app.fetchLoginBuffer = func(context.Context, protocol.LoginBufferCredentials) (string, error) { return "new", nil }
			app.refreshCredentials = func(_ context.Context, c protocol.LoginBufferCredentials) (protocol.LoginBufferCredentials, error) {
				refreshes++
				c.AccessToken = fmt.Sprintf("rotated-%d", refreshes)
				return c, nil
			}
			call := func(context.Context, *store.WechatAccount, string, map[string]any, string, bool) (map[string]any, error) {
				calls++
				if calls%2 == 0 {
					return nil, &protocol.ShortlinkRejectedError{Code: -14}
				}
				if tc.refresh {
					return nil, &protocol.CodeSessionRecoveryError{Cause: &protocol.CodeCredentialRecoveryError{Cause: &protocol.LoginBufferRejectedError{Code: -101}}}
				}
				return nil, &protocol.ManualAuthRejectedError{Code: -10}
			}
			for i := 0; i < 2; i++ {
				_, err := app.invokeWXApp(ctx, mustKeepAliveAccount(t, app, acc.ID), target, nil, call)
				var rejection *protocol.ShortlinkRejectedError
				var initial *protocol.ManualAuthRejectedError
				if !errors.As(err, &rejection) || rejection.Code != -14 || !tc.refresh && !errors.As(err, &initial) {
					t.Fatalf("lost diagnostics on call %d: %v", i+1, err)
				}
			}
			_, err := app.invokeWXApp(ctx, mustKeepAliveAccount(t, app, acc.ID), target, nil, call)
			var open *circuitOpenError
			if !errors.As(err, &open) || open.Scope != "target" || calls != 4 || tc.refresh && refreshes != 2 || !tc.refresh && refreshes != 0 {
				t.Fatalf("calls=%d refreshes=%d err=%v; third call should be held locally", calls, refreshes, err)
			}
		})
	}
}

func TestRecoveredCodeUpdatesOnlyCurrentAppID(t *testing.T) {
	for _, outcome := range []string{"success", "empty", "stale"} {
		t.Run(outcome, func(t *testing.T) {
			app := newKeepAliveTestApp(t)
			defer app.Close()
			ctx := withWXOperationContext(context.Background(), eventlog.OpGetCode)
			acc := insertKeepAliveTestAccount(t, app, "ticket-retry", time.Now().Add(time.Hour))
			app.dynamicAppIDs.setEnabled(true)
			app.dynamicAppIDs.setThreshold(2)
			const id = "wx1234567890abcdef"
			app.dynamicAppIDs.recordStrike(id, acc.ID+1)
			app.fetchLoginBuffer = func(context.Context, protocol.LoginBufferCredentials) (string, error) { return "new", nil }
			_, err := app.invokeWXApp(ctx, acc, id, nil, func(_ context.Context, used *store.WechatAccount, _ string, _ map[string]any, _ string, _ bool) (map[string]any, error) {
				if used.LoginBuffer != "new" {
					return nil, &protocol.ManualAuthRejectedError{Code: -10}
				}
				if outcome == "stale" {
					if err := app.db.SetAccountCredential(ctx, acc.ID, "replacement", map[string]any{"refresh_token_observed_at": 2000}); err != nil {
						t.Fatal(err)
					}
				}
				if outcome != "success" {
					return nil, protocol.ErrLoginCodeUnavailable
				}
				return map[string]any{"code": "synthetic"}, nil
			})
			if outcome == "success" {
				app.dynamicAppIDs.recordStrike(id, acc.ID)
			}
			if outcome == "stale" && !errors.Is(err, store.ErrAccountAuthorizationChanged) || outcome == "success" && err != nil || outcome == "empty" && !errors.Is(err, protocol.ErrLoginCodeUnavailable) {
				t.Fatal("incorrect final result", err)
			}
			if _, denied := app.dynamicAppIDs.list()[id]; denied != (outcome == "empty") {
				t.Fatalf("unexpected dynamic hold: %v", denied)
			}
		})
	}
}

func TestProtocolNoticeResetsOnlyAfterCodeSuccess(t *testing.T) {
	app := newKeepAliveTestApp(t)
	defer app.Close()
	app.cfg.NotifyChannel = "pushplus"
	notices := captureNotices(app)
	b, now := testBreaker(t)
	app.circuit = b
	acc := scannedAccount(t, app, "protocol-recovery", 1000)
	ctx := context.Background()
	open := func() {
		for _, id := range []string{"a", "b", "c"} {
			app.recordCircuitOutcome(ctx, acc, id, eventlog.OpGetCode, &protocol.ShortlinkRejectedError{Code: -14})
		}
		*now = now.Add(b.cfg.SessionCooldown)
	}
	open()
	if len(notices()) != 1 {
		t.Fatal("missing first alert")
	}
	app.recordCircuitOutcome(ctx, acc, "a", eventlog.OpH5Code, nil)
	open()
	if len(notices()) != 1 {
		t.Fatal("cooldown or H5 reset the alert")
	}
	app.recordCircuitOutcome(ctx, acc, "a", eventlog.OpGetCode, nil)
	open()
	if len(notices()) != 2 {
		t.Fatal("missing alert after real recovery")
	}
	app.notifyOffline(acc, "expired", nil)
	if len(notices()) != 3 {
		t.Fatal("protocol warning suppressed offline notice")
	}
	app.clearRenewalFailure(acc.ID)
	app.recordCircuitOutcome(ctx, acc, "a", eventlog.OpGetCode, nil)
	app.notifyOffline(acc, "expired", nil)
	if len(notices()) != 3 {
		t.Fatal("unrelated health resets re-armed the offline notice")
	}
}

func TestProtocolHealthRequiresMiniProgramSuccess(t *testing.T) {
	b, now := testBreaker(t)
	for _, id := range []string{"a", "b", "c"} {
		b.record(1, id, eventlog.OpGetCode, circuitAppReject)
	}
	if b.protocolHealth(1) != "degraded" || b.protocolHealth(2) != "" {
		t.Fatal("health must be specific to the failing member")
	}
	*now = now.Add(b.cfg.SessionCooldown)
	for _, op := range []string{eventlog.OpH5Code, eventlog.OpGetPhoneNumber, eventlog.OpOperateWXData} {
		b.record(1, "a", op, circuitOK)
		if b.protocolHealth(1) != "unverified" {
			t.Fatalf("%s cleared the code warning without a code", op)
		}
	}
	b.record(1, "a", eventlog.OpGetCode, circuitOK)
	if b.protocolHealth(1) != "" {
		t.Fatal("code success did not clear the warning")
	}
}

func TestProtocolHealthBelongsToMemberNotRepresentative(t *testing.T) {
	app, primary, peer := fleetTestSetup(t)
	app.noteRenewalFailure(peer.ID, time.Now())
	for _, id := range []string{"a", "b", "c"} {
		app.circuit.record(primary.ID, id, eventlog.OpGetCode, circuitAppReject)
	}
	for _, query := range []string{"", "?include_members=false", "?include_members=1"} {
		w := httptest.NewRecorder()
		app.handleAccountsRoot(w, httptest.NewRequest("GET", "/accounts"+query, nil))
		var reply struct{ Data []store.AccountPublic }
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &reply) != nil {
			t.Fatal("invalid account list")
		}
		health := map[int64]string{}
		for _, acc := range reply.Data {
			health[acc.ID] = acc.ProtocolHealth
		}
		if query == "?include_members=1" {
			if len(health) != 2 || health[primary.ID] != "degraded" || health[peer.ID] != "" {
				t.Fatal("warning is not scoped to the failed member")
			}
			for _, member := range reply.Data {
				if (member.ID == peer.ID) != (member.RenewalHealth == "failing") || len(member.FleetWarnings) != 0 {
					t.Fatal("incorrect per-member renewal health")
				}
			}
		} else if len(health) != 1 || health[primary.ID] != "" {
			t.Fatal("aggregate incorrectly reports primary's warning")
		} else {
			group := reply.Data[0]
			if group.RenewalHealth != "" || len(group.FleetWarnings) != 2 {
				t.Fatal("aggregate lost member warnings or misattributed renewal failure")
			}
			for _, warning := range group.FleetWarnings {
				if warning.ScanProduct == "" || (warning.ID == primary.ID) != (warning.ProtocolHealth == "degraded") || (warning.ID == peer.ID) != (warning.RenewalHealth == "failing") {
					t.Fatal("wrong member warning")
				}
			}
		}
	}
}

func TestStaleRefusalCannotTripNewAuthorization(t *testing.T) {
	app := newKeepAliveTestApp(t)
	defer app.Close()
	acc := scannedAccount(t, app, "stale-refusal", 1000)
	ctx := withWXOperationContext(context.Background(), eventlog.OpGetCode)
	_, err := app.invokeWXApp(ctx, acc, "wx-a", nil, func(context.Context, *store.WechatAccount, string, map[string]any, string, bool) (map[string]any, error) {
		if err := app.db.SetAccountCredential(ctx, acc.ID, "new", map[string]any{"refresh_token_observed_at": 2000}); err != nil {
			t.Fatal(err)
		}
		return nil, &protocol.ShortlinkRejectedError{Code: -14}
	})
	if !errors.Is(err, store.ErrAccountAuthorizationChanged) {
		t.Fatal(err)
	}
	for _, id := range []string{"wx-b", "wx-c"} {
		app.circuit.record(acc.ID, id, eventlog.OpGetCode, circuitAppReject)
	}
	if app.circuit.protocolHealth(acc.ID) != "" {
		t.Fatal("stale rejection contributed to a new authorization")
	}
}

func TestSessionWarningRespectsCircuitPolicy(t *testing.T) {
	app := newKeepAliveTestApp(t)
	defer app.Close()
	acc := scannedAccount(t, app, "policy-warning", 1000)
	app.cfg.NotifyChannel = "pushplus"
	sent := captureNotices(app)
	accountURL := fmt.Sprintf("/accounts/circuit-settings?ref=%d", acc.ID)
	put := func(path string, enabled bool) {
		t.Helper()
		if resp := apiRequest(t, app.Handler(), "PUT", path, map[string]any{"enabled": enabled}); resp.Code != 200 {
			t.Fatal(resp.Code)
		}
	}
	reject := func() {
		for _, id := range []string{"a", "b", "c"} {
			app.recordCircuitOutcome(context.Background(), acc, id, eventlog.OpGetCode, &protocol.ShortlinkRejectedError{Code: -14})
		}
	}
	put(accountURL, false)
	reject()
	put("/api/circuit-settings", false)
	put(accountURL, true)
	reject()
	if len(sent()) != 0 || app.enrichAccountPublic(acc).ProtocolHealth != "" {
		t.Fatal("disabled policy produced alerts")
	}
	put("/api/circuit-settings", true)
	reject()
	if len(sent()) != 1 || app.enrichAccountPublic(acc).ProtocolHealth != "degraded" {
		t.Fatal("enabled policy did not report session warning")
	}
	put(accountURL, false)
	if app.enrichAccountPublic(acc).ProtocolHealth != "" {
		t.Fatal("warning survived policy reset")
	}
	put(accountURL, true)
	reject()
	if len(sent()) != 2 {
		t.Fatal("account policy reset did not re-arm the notice")
	}
	put("/api/circuit-settings", false)
	put("/api/circuit-settings", true)
	reject()
	if len(sent()) != 3 {
		t.Fatal("global policy reset did not re-arm the notice")
	}
}
