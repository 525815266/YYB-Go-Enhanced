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
		} else if len(health) != 1 || health[primary.ID] != "" {
			t.Fatal("aggregate incorrectly reports primary's warning")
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
}
