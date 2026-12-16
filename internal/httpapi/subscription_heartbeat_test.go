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
