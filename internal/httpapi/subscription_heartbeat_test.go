package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"yyb_go/internal/gameassist"
	"yyb_go/internal/protocol"
	"yyb_go/internal/qr"
	"yyb_go/internal/store"
)

func TestWriteCallbackErrorCoversGameAssistTerminalErrors(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		wantStage string
	}{
		{
			name:      "callback HTTP 403",
			err:       &gameassist.CallbackError{Status: http.StatusForbidden, Code: -107, Reason: "RC_NO_AUTH_ERR"},
			wantStage: "gameassist_oauth_callback",
		},
		{
			name:      "exchange rejected",
			err:       &gameassist.ExchangeRejectedError{Code: -109},
			wantStage: "gameassist_oauth_callback",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			if !writeCallbackError(w, tc.err) {
				t.Fatal("writeCallbackError returned false")
			}
			if w.Code != http.StatusUnprocessableEntity {
				t.Fatalf("HTTP status = %d, want 422", w.Code)
			}
			var body struct {
				Code int `json:"code"`
				Data struct {
					Stage     string `json:"stage"`
					Retryable *bool  `json:"retryable"`
				} `json:"data"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if body.Data.Stage != tc.wantStage || body.Data.Retryable == nil || *body.Data.Retryable {
				t.Fatalf("unexpected envelope: %+v", body)
			}
		})
	}
}

func TestWriteCallbackErrorIncludesAppstoreUpstreamCode(t *testing.T) {
	t.Run("with upstream code", func(t *testing.T) {
		w := httptest.NewRecorder()
		err := &qr.AppstoreCallbackError{
			Status: http.StatusForbidden,
			Code:   qr.AppstoreCodeLoginRisk,
			Reason: "该微信账号存在登录风险，暂时无法登录 PC 应用宝，账号未保存",
		}
		if !writeCallbackError(w, err) {
			t.Fatal("writeCallbackError returned false")
		}
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("HTTP status = %d, want 422", w.Code)
		}
		var body struct {
			Msg  string         `json:"msg"`
			Data map[string]any `json:"data"`
		}
		if decErr := json.Unmarshal(w.Body.Bytes(), &body); decErr != nil {
			t.Fatal(decErr)
		}
		if body.Data["stage"] != "appstore_oauth_callback" || body.Data["upstream_http_status"] != float64(403) || body.Data["upstream_code"] != float64(-105) {
			t.Fatalf("unexpected data: %#v", body.Data)
		}
	})

	t.Run("without upstream code", func(t *testing.T) {
		w := httptest.NewRecorder()
		err := &qr.AppstoreCallbackError{
			Status: http.StatusForbidden,
			Reason: "回调请求被拒绝（设备标识无效或未登记），账号未保存",
		}
		if !writeCallbackError(w, err) {
			t.Fatal("writeCallbackError returned false")
		}
		var body struct {
			Data map[string]any `json:"data"`
		}
		if decErr := json.Unmarshal(w.Body.Bytes(), &body); decErr != nil {
			t.Fatal(decErr)
		}
		if _, ok := body.Data["upstream_code"]; ok {
			t.Fatalf("unexpected upstream_code in data: %#v", body.Data)
		}
	})
}

func TestAccountsEndpointIncludesHeartbeatForAppstoreAndGameAssist(t *testing.T) {
	app := newKeepAliveTestApp(t)
	defer app.Close()
	ctx := context.Background()

	alive := "alive"
	expired := "expired"
	if _, err := app.db.UpsertAccount(ctx, "yyb-open", "buf1", nil, nil, nil, nil, map[string]any{
		"openid": "yyb-open", "accesstoken": "a", "refreshtoken": "r",
		"device_guid": "0123456789abcdef0123456789abcdef",
	}, &alive); err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.UpsertAccount(ctx, "syzs-open", "buf2", nil, nil, nil, nil, map[string]any{
		"openid": "syzs-open", "accesstoken": "a", "refreshtoken": "r",
		"provider": "gameassist", "device_guid": "abcdef01234546789abcdef012345678",
	}, &alive); err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.UpsertAccount(ctx, "dead-open", "buf3", nil, nil, nil, nil, map[string]any{
		"openid": "dead-open", "accesstoken": "a", "refreshtoken": "r",
	}, &expired); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/accounts", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /accounts status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Data []store.AccountPublic `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	byOpenID := map[string]store.AccountPublic{}
	for _, item := range payload.Data {
		byOpenID[item.OpenID] = item
	}
	if hb := byOpenID["yyb-open"].Heartbeat; hb == nil || hb.IntervalSeconds <= 0 {
		t.Fatalf("expected heartbeat metadata on appstore account, got %+v", hb)
	}
	if hb := byOpenID["syzs-open"].Heartbeat; hb == nil || hb.IntervalSeconds <= 0 {
		t.Fatalf("expected heartbeat metadata on gameassist account, got %+v", hb)
	}
	if hb := byOpenID["dead-open"].Heartbeat; hb != nil {
		t.Fatalf("expected no heartbeat metadata on expired account, got %+v", hb)
	}
}

func TestRuntimeSettingsPersistsSubscriptionHeartbeatTuning(t *testing.T) {
	t.Cleanup(func() {
		qr.ConfigureAppstoreSubscription(qr.DefaultAppstorePingInterval, qr.DefaultAppstorePingTimeout)
	})
	app := newKeepAliveTestApp(t)
	defer app.Close()

	bad := httptest.NewRecorder()
	app.Handler().ServeHTTP(bad, httptest.NewRequest(http.MethodPut, "/api/runtime-settings", bytes.NewBufferString(`{"appstore_ping_interval_s":5}`)))
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("out-of-range interval status = %d, want 400", bad.Code)
	}

	put := httptest.NewRecorder()
	app.Handler().ServeHTTP(put, httptest.NewRequest(http.MethodPut, "/api/runtime-settings", bytes.NewBufferString(`{"appstore_ping_interval_s":120,"appstore_ping_timeout_s":25}`)))
	if put.Code != http.StatusOK {
		t.Fatalf("PUT runtime-settings status = %d, body=%s", put.Code, put.Body.String())
	}
	var out struct {
		Data struct {
			Effective struct {
				Interval int64 `json:"appstore_ping_interval_s"`
				Timeout  int64 `json:"appstore_ping_timeout_s"`
			} `json:"effective"`
			Subscription struct {
				Interval int64 `json:"ping_interval_s"`
				Timeout  int64 `json:"ping_timeout_s"`
			} `json:"subscription"`
		} `json:"data"`
	}
	if err := json.Unmarshal(put.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Data.Effective.Interval != 120 || out.Data.Effective.Timeout != 25 || out.Data.Subscription.Interval != 120 || out.Data.Subscription.Timeout != 25 {
		t.Fatalf("unexpected runtime-settings payload: %+v", out.Data)
	}
}

func TestPostExpiryCheckLoginConfirmationSetsBackoff(t *testing.T) {
	app := newKeepAliveTestApp(t)
	defer app.Close()
	ctx := context.Background()
	acc := insertKeepAliveTestAccount(t, app, "lapsed-confirm", time.Now().Add(-time.Minute))
	app.refreshCredentials = func(_ context.Context, creds protocol.LoginBufferCredentials) (protocol.LoginBufferCredentials, error) {
		return creds, nil
	}
	app.refreshDueAccountsAt(ctx, time.Now())
	if !app.keepAliveInBackoff(acc.ID, time.Now().Add(10*time.Second)) {
		t.Fatal("expected backoff after post-expiry confirmation-only probe")
	}
}

func TestReconcileDeviceSubscriptionsProtectsActiveSessionsAndPrunesOrphans(t *testing.T) {
	t.Cleanup(qr.StopAllDeviceSubscriptions)
	app := newKeepAliveTestApp(t)
	defer app.Close()
	ctx := context.Background()

	const (
		accountGUID = "aaaa1111bbbb4ccc8ddd000000000001"
		qrGUID      = "aaaa1111bbbb4ccc8ddd000000000002"
		quickGUID   = "aaaa1111bbbb4ccc8ddd000000000003"
		orphanGUID  = "aaaa1111bbbb4ccc8ddd000000000004"
	)
	alive := "alive"
	if _, err := app.db.UpsertAccount(ctx, "recon-alive", "buf", nil, nil, nil, nil, map[string]any{
		"openid": "recon-alive", "accesstoken": "a", "refreshtoken": "r",
		"device_guid": accountGUID,
	}, &alive); err != nil {
		t.Fatal(err)
	}
	// Seed active in-flight sessions and an orphan subscription.
	app.mu.Lock()
	app.qrSessions["qr-1"] = &qrLoginSession{
		Session: &qr.Session{Product: "appstore", ClientGUID: qrGUID, CreatedAt: time.Now()},
	}
	app.quickSessions["quick-1"] = quickLoginSession{
		Product: "appstore", DeviceGUID: quickGUID, CreatedAt: time.Now(),
	}
	app.mu.Unlock()

	qr.ReconcileDeviceSubscriptions([]qr.DesiredDeviceSubscription{
		{Product: "appstore", GUID: qrGUID},
		{Product: "appstore", GUID: quickGUID},
		{Product: "appstore", GUID: orphanGUID},
	}, nil)

	app.reconcileDeviceSubscriptions(ctx)

	active, _, _, _ := qr.SubscriptionSummary()
	if active != 3 {
		t.Fatalf("active subscriptions after reconcile = %d, want 3 (account + qr + quick)", active)
	}

	// Expire the quick-login session and ensure pruneQuickSessions drops it.
	app.mu.Lock()
	qs := app.quickSessions["quick-1"]
	qs.CreatedAt = time.Now().Add(-time.Hour)
	app.quickSessions["quick-1"] = qs
	app.mu.Unlock()
	app.pruneQuickSessions()

	app.reconcileDeviceSubscriptions(ctx)
	active, _, _, _ = qr.SubscriptionSummary()
	if active != 2 {
		t.Fatalf("active subscriptions after quick session expiry = %d, want 2 (account + qr)", active)
	}

	// Mark the QR session cancelled and ensure reconcile prunes it.
	app.mu.Lock()
	app.qrSessions["qr-1"].cancelled = true
	app.mu.Unlock()
	app.reconcileDeviceSubscriptions(ctx)
	active, _, _, _ = qr.SubscriptionSummary()
	if active != 1 {
		t.Fatalf("active subscriptions after cancelling qr session = %d, want 1 (account only)", active)
	}
}

func TestStoreFromScanReleasesPreviousDeviceGUIDSubscription(t *testing.T) {
	t.Cleanup(qr.StopAllDeviceSubscriptions)
	app := newKeepAliveTestApp(t)
	defer app.Close()
	ctx := context.Background()

	const (
		oldGUID = "bbbb1111cccc4ddd8eee000000000001"
		newGUID = "bbbb1111cccc4ddd8eee000000000002"
	)
	alive := "alive"
	if _, err := app.db.UpsertAccount(ctx, "rescan-open", "buf1", nil, nil, nil, nil, map[string]any{
		"openid": "rescan-open", "accesstoken": "a", "refreshtoken": "r",
		"device_guid": oldGUID,
	}, &alive); err != nil {
		t.Fatal(err)
	}
	qr.ReconcileDeviceSubscriptions([]qr.DesiredDeviceSubscription{
		{Product: "appstore", GUID: oldGUID},
		{Product: "appstore", GUID: newGUID},
	}, nil)

	_, err := app.storeFromScan(ctx, "buf2", protocol.LoginBufferCredentials{
		OpenID:       "rescan-open",
		AccessToken:  "a2",
		RefreshToken: "r2",
		DeviceGUID:   newGUID,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	active, _, _, _ := qr.SubscriptionSummary()
	if active != 1 {
		t.Fatalf("active subscriptions after rescan guid swap = %d, want 1", active)
	}
}
