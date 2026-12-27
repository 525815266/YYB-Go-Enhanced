package httpapi

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"yyb_go/internal/protocol"
	"yyb_go/internal/qbbrowser"
	"yyb_go/internal/store"
)

func putNativeSession(t *testing.T, app *App, acc *store.WechatAccount, pskExpiredAt int64, attemptedAt ...int64) {
	t.Helper()
	ctx := context.Background()
	var consumed int64
	if len(attemptedAt) > 0 {
		consumed = attemptedAt[0]
	}
	blob := map[string]any{
		"session": map[string]any{
			"uin":       1234,
			"send_key":  map[string]any{"__bytes__": "73796e7468657469632d73656e64"},
			"recv_key":  map[string]any{"__bytes__": "73796e7468657469632d72656376"},
			"f9":        map[string]any{"__bytes__": "73796e7468657469632d6639"},
			"device_id": map[string]any{"__bytes__": "73796e7468657469632d646576"},
		},
		"psk_entry": map[string]any{
			"psk_type":       1,
			"pre_shared_key": "001122",
			"ticket_entry":   "aabbcc",
			"expired_at":     pskExpiredAt,
		},
		"native_autoauth": map[string]any{
			"device":       map[string]any{"__bytes__": "6170702d646576"},
			"key":          map[string]any{"__bytes__": "6175746f2d6b6579"},
			"enc_key":      map[string]any{"__bytes__": strings.Repeat("07", 24)},
			"attempted_at": consumed,
		},
		"tcp_proxy": "",
	}
	if err := app.db.PutSessionForAccount(ctx, acc, 1234, blob, pskExpiredAt, ""); err != nil {
		t.Fatal(err)
	}
}

func TestRefreshDueAccountsRenewsNativeSessionsProactively(t *testing.T) {
	app := newKeepAliveTestApp(t)
	defer app.Close()
	ctx := context.Background()
	now := time.Now()

	// 1. Alive LDPlayer -> at +20h its 18h renewal threshold has elapsed while PSK is still 6d valid.
	ldAged := insertKeepAliveTestAccount(t, app, "ldplayer:synthetic-aged", now.Add(2*time.Hour))
	ldCreds := protocol.CredentialsFromMap(ldAged.Credentials)
	ldCreds.Provider = "ldplayer"
	if err := app.db.SetAccountCredential(ctx, ldAged.ID, ldAged.LoginBuffer, ldCreds.ToMap()); err != nil {
		t.Fatal(err)
	}
	ldAged, _ = app.db.GetAccount(ctx, ldAged.ID)
	putNativeSession(t, app, ldAged, now.Add(6*24*time.Hour).Unix())

	// 2. Session-only GameAssist -> also proactively renewed at +20h without touching OAuth.
	gaLimited := insertKeepAliveTestAccount(t, app, "synthetic-ga-limited", now.Add(2*time.Hour))
	gaCreds := protocol.CredentialsFromMap(gaLimited.Credentials)
	gaCreds.Provider = "gameassist"
	if err := app.db.SetAccountCredential(ctx, gaLimited.ID, gaLimited.LoginBuffer, gaCreds.ToMap()); err != nil {
		t.Fatal(err)
	}
	gaLimited, _ = app.db.GetAccount(ctx, gaLimited.ID)
	putNativeSession(t, app, gaLimited, now.Add(6*24*time.Hour).Unix())
	if _, err := app.db.ApplyCredentialRefresh(ctx, gaLimited, "", nil, store.StatusSessionOnly); err != nil {
		t.Fatal(err)
	}
	gaLimited, _ = app.db.GetAccount(ctx, gaLimited.ID)

	// 3. API-proxy LDPlayer -> must skip because short-lease dynamic IP cannot rotate safely.
	ldAPI := insertKeepAliveTestAccount(t, app, "ldplayer:synthetic-api", now.Add(2*time.Hour))
	ldAPICreds := protocol.CredentialsFromMap(ldAPI.Credentials)
	ldAPICreds.Provider = "ldplayer"
	if err := app.db.SetAccountCredential(ctx, ldAPI.ID, ldAPI.LoginBuffer, ldAPICreds.ToMap()); err != nil {
		t.Fatal(err)
	}
	ldAPI, _ = app.db.GetAccount(ctx, ldAPI.ID)
	putNativeSession(t, app, ldAPI, now.Add(6*24*time.Hour).Unix())
	if _, err := app.db.UpsertAccountProxySetting(ctx, ldAPI.ID, "api", "http", "", "https://example.invalid/get", nil, "", "", "", 300, nil); err != nil {
		t.Fatal(err)
	}

	app.refreshCredentials = func(context.Context, protocol.LoginBufferCredentials) (protocol.LoginBufferCredentials, error) {
		t.Fatal("OAuth refresh must not be called for ldplayer or session_only accounts")
		return protocol.LoginBufferCredentials{}, nil
	}

	var mu sync.Mutex
	renewedIDs := map[int64]int{}
	app.renewNativeSession = func(_ context.Context, acc *store.WechatAccount, proxy string, maxAge, pskAhead time.Duration, force bool) (bool, error) {
		mu.Lock()
		renewedIDs[acc.ID]++
		mu.Unlock()
		if proxy != "" || maxAge != nativeKeepAliveInterval || pskAhead != nativeKeepAlivePSKAhead || force {
			t.Fatalf("unexpected renew arguments: proxy=%q maxAge=%s pskAhead=%s force=%v", proxy, maxAge, pskAhead, force)
		}
		return true, nil
	}

	// At now (just created), none of the sessions are due yet.
	app.refreshDueAccountsAt(ctx, now)
	if len(renewedIDs) != 0 {
		t.Fatalf("fresh sessions renewed prematurely: %v", renewedIDs)
	}

	// At now + 20h, both direct native sessions renew while API-proxy stays skipped.
	app.refreshDueAccountsAt(ctx, now.Add(20*time.Hour))
	if renewedIDs[ldAged.ID] != 1 || renewedIDs[gaLimited.ID] != 1 || renewedIDs[ldAPI.ID] != 0 {
		t.Fatalf("unexpected native keepalive calls = %v", renewedIDs)
	}
	gotLD, _ := app.db.GetAccount(ctx, ldAged.ID)
	gotGA, _ := app.db.GetAccount(ctx, gaLimited.ID)
	if accountStatus(gotLD) != "alive" {
		t.Fatalf("ldplayer status changed to %s", accountStatus(gotLD))
	}
	if !gotGA.SessionOnly() || gotGA.Credentials["provider"] != "gameassist" {
		t.Fatalf("session_only gameassist lost state: status=%s creds=%v", accountStatus(gotGA), gotGA.Credentials)
	}
}

func TestRunNativeKeepAliveBackoffAndBusiness13Expiry(t *testing.T) {
	app := newKeepAliveTestApp(t)
	defer app.Close()
	ctx := context.Background()
	now := time.Now()

	// Transient failure puts account into backoff without expiring it.
	accTransient := insertKeepAliveTestAccount(t, app, "ldplayer:synthetic-transient", now.Add(2*time.Hour))
	creds := protocol.CredentialsFromMap(accTransient.Credentials)
	creds.Provider = "ldplayer"
	_ = app.db.SetAccountCredential(ctx, accTransient.ID, accTransient.LoginBuffer, creds.ToMap())
	accTransient, _ = app.db.GetAccount(ctx, accTransient.ID)
	putNativeSession(t, app, accTransient, now.Add(12*time.Hour).Unix())

	calls := 0
	app.renewNativeSession = func(context.Context, *store.WechatAccount, string, time.Duration, time.Duration, bool) (bool, error) {
		calls++
		return false, errors.New("temporary dial timeout")
	}
	app.refreshDueAccounts(ctx)
	if calls != 1 || !app.keepAliveInBackoff(accTransient.ID, time.Now()) {
		t.Fatalf("transient error must schedule backoff: calls=%d inBackoff=%v", calls, app.keepAliveInBackoff(accTransient.ID, time.Now()))
	}
	got, _ := app.db.GetAccount(ctx, accTransient.ID)
	if accountStatus(got) != "alive" {
		t.Fatalf("transient native failure expired account: %s", accountStatus(got))
	}
	if pub := app.enrichAccountPublic(got); pub.RenewalHealth != "failing" {
		t.Fatalf("transient native failure health = %q, want failing", pub.RenewalHealth)
	}
	app.refreshDueAccounts(ctx)
	if calls != 1 {
		t.Fatalf("backed-off native account was retried prematurely: calls=%d", calls)
	}

	// A later native success is a real recovery and must clear the shared
	// renewal warning just like an OAuth renewal success.
	app.clearKeepAliveRetry(accTransient.ID)
	app.renewNativeSession = func(context.Context, *store.WechatAccount, string, time.Duration, time.Duration, bool) (bool, error) {
		return true, nil
	}
	app.runNativeKeepAlive(ctx, got, "", false)
	if _, failing := app.renewalFailureSince(accTransient.ID); failing {
		t.Fatal("native recovery left renewal failure set")
	}
	if pub := app.enrichAccountPublic(got); pub.RenewalHealth != "" {
		t.Fatalf("native recovery health = %q, want empty", pub.RenewalHealth)
	}

	// Exhausted PSK + AutoAuth business -13 expires the account cleanly while keeping channel marker.
	app.clearKeepAliveRetry(accTransient.ID)
	putNativeSession(t, app, accTransient, now.Add(-time.Hour).Unix())
	app.renewNativeSession = func(context.Context, *store.WechatAccount, string, time.Duration, time.Duration, bool) (bool, error) {
		putNativeSession(t, app, accTransient, now.Add(-time.Hour).Unix(), time.Now().Unix())
		return false, &protocol.AutoAuthRejectedError{Stage: "business", Code: -13}
	}
	app.refreshDueAccountsAt(ctx, now.Add(20*time.Hour))
	final, _ := app.db.GetAccount(ctx, accTransient.ID)
	if accountStatus(final) != "expired" || final.Credentials["provider"] != "ldplayer" {
		t.Fatalf("business -13 expiry failed or lost channel: status=%s creds=%v", accountStatus(final), final.Credentials)
	}
}

func TestInvokeWXAppExpiresLDPlayerOnAutoAuthBusiness13(t *testing.T) {
	app := newKeepAliveTestApp(t)
	defer app.Close()
	ctx := context.Background()

	acc := insertKeepAliveTestAccount(t, app, "ldplayer:synthetic-13", time.Now().Add(time.Hour))
	creds := protocol.CredentialsFromMap(acc.Credentials)
	creds.Provider = "ldplayer"
	_ = app.db.SetAccountCredential(ctx, acc.ID, acc.LoginBuffer, creds.ToMap())
	acc, _ = app.db.GetAccount(ctx, acc.ID)

	_, err := app.invokeWXApp(ctx, acc, "wx3bb18aff4f2fe45f", nil, func(context.Context, *store.WechatAccount, string, map[string]any, string, bool) (map[string]any, error) {
		return nil, &protocol.CodeSessionRecoveryError{Cause: &protocol.AutoAuthRejectedError{Stage: "business", Code: -13}}
	})
	var expired accountExpiredError
	if !errors.As(err, &expired) {
		t.Fatalf("expected accountExpiredError on business -13 with no reusable PSK, got %v", err)
	}
	final, _ := app.db.GetAccount(ctx, acc.ID)
	if accountStatus(final) != "expired" || final.Credentials["provider"] != "ldplayer" {
		t.Fatalf("expected expired status with ldplayer marker, got status=%s creds=%v", accountStatus(final), final.Credentials)
	}
}

func TestQQBrowserNativeKeepAliveForBridgeAndStandbyStandalone(t *testing.T) {
	app := newKeepAliveTestApp(t)
	defer app.Close()
	ctx := context.Background()
	now := time.Now()

	// 1. Bridge-only QQBrowser (!CanRefresh) with aged native session -> renews via AutoAuth at +20h.
	qbBridge := insertKeepAliveTestAccount(t, app, "qbbrowser:bridge-synthetic", now.Add(22*time.Hour))
	bridgeCreds := protocol.LoginBufferCredentials{
		Provider:  "qbbrowser",
		OpenID:    "qbbrowser:bridge-synthetic",
		QBBrowser: qbbrowser.Credentials{QBAccessToken: "ctk", UserID: "machine"},
	}
	if err := app.db.SetAccountCredential(ctx, qbBridge.ID, qbBridge.LoginBuffer, bridgeCreds.ToMap()); err != nil {
		t.Fatal(err)
	}
	qbBridge, _ = app.db.GetAccount(ctx, qbBridge.ID)
	putNativeSession(t, app, qbBridge, now.Add(6*24*time.Hour).Unix())

	// 2. Standalone refreshable QQBrowser (CanRefresh == true) with OAuth NOT yet due (+22h)
	// and aged native session -> renews standby AutoAuth at +20h.
	qbStandalone := insertKeepAliveTestAccount(t, app, "qbbrowser:standalone-synthetic", now.Add(22*time.Hour))
	standaloneCreds := protocol.LoginBufferCredentials{
		Provider:     "qbbrowser",
		OpenID:       "qbbrowser:standalone-synthetic",
		AccessToken:  "access",
		RefreshToken: "refresh",
		ExpiresAt:    now.Add(22 * time.Hour).Unix(),
		ExpiresIn:    7200,
		ExpirySource: "upstream",
		QBBrowser:    qbbrowser.Credentials{OpenID: "standalone-synthetic", QBAccessToken: "access", WXRefreshToken: "refresh"},
	}
	if err := app.db.SetAccountCredential(ctx, qbStandalone.ID, qbStandalone.LoginBuffer, standaloneCreds.ToMap()); err != nil {
		t.Fatal(err)
	}
	qbStandalone, _ = app.db.GetAccount(ctx, qbStandalone.ID)
	putNativeSession(t, app, qbStandalone, now.Add(6*24*time.Hour).Unix())

	app.refreshCredentials = func(context.Context, protocol.LoginBufferCredentials) (protocol.LoginBufferCredentials, error) {
		t.Fatal("OAuth refresh must not run when OAuth is not due or for bridge-only qbbrowser")
		return protocol.LoginBufferCredentials{}, nil
	}

	var mu sync.Mutex
	renewedIDs := map[int64]int{}
	app.renewNativeSession = func(_ context.Context, acc *store.WechatAccount, proxy string, maxAge, pskAhead time.Duration, force bool) (bool, error) {
		mu.Lock()
		renewedIDs[acc.ID]++
		mu.Unlock()
		return true, nil
	}

	app.refreshDueAccountsAt(ctx, now.Add(20*time.Hour))
	if renewedIDs[qbBridge.ID] != 1 || renewedIDs[qbStandalone.ID] != 1 {
		t.Fatalf("expected both bridge and standby standalone QQBrowser to renew natively: %v", renewedIDs)
	}

	// Standby native AutoAuth rejection (-13) must NOT expire an alive standalone QQBrowser account;
	// only bridge-only expires when PSK is exhausted.
	putNativeSession(t, app, qbBridge, now.Add(-time.Hour).Unix())
	putNativeSession(t, app, qbStandalone, now.Add(-time.Hour).Unix())
	app.renewNativeSession = func(_ context.Context, acc *store.WechatAccount, _ string, _ time.Duration, _ time.Duration, _ bool) (bool, error) {
		putNativeSession(t, app, acc, now.Add(-time.Hour).Unix(), time.Now().Unix())
		return false, &protocol.AutoAuthRejectedError{Stage: "business", Code: -13}
	}
	app.refreshDueAccountsAt(ctx, now.Add(20*time.Hour))
	gotBridge, _ := app.db.GetAccount(ctx, qbBridge.ID)
	gotStandalone, _ := app.db.GetAccount(ctx, qbStandalone.ID)
	if accountStatus(gotBridge) != "expired" {
		t.Fatalf("bridge-only qbbrowser with exhausted PSK and -13 should expire, got %s", accountStatus(gotBridge))
	}
	if accountStatus(gotStandalone) != "alive" || !app.keepAliveInBackoff(qbStandalone.ID, time.Now()) {
		t.Fatalf("standby native failure must keep standalone qbbrowser alive and schedule backoff: status=%s backoff=%v",
			accountStatus(gotStandalone), app.keepAliveInBackoff(qbStandalone.ID, time.Now()))
	}
}
