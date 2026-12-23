package httpapi

import (
	"errors"
	"net/http"
	"testing"

	"yyb_go/internal/qr"
	"yyb_go/internal/store"
)

func TestReusableUpdateDeviceIdentity(t *testing.T) {
	const (
		accountID     = int64(101)
		validGUID     = "0123456789abcdef0123456789abcdef"
		validPCQimei  = "11223344556677889900aabb3000ccddeeff"
		legacyQimei   = "40c13e04ccc4ffd286e095a9300015718618"
		nonPCQimei    = "7e352738b42accde0cbc6712100016b1ac0f"
		gameAssistTag = "gameassist"
	)
	strPtr := func(s string) *string { return &s }

	app := &App{}
	updateLink := &store.AccountLink{ID: 7, Kind: accountLinkKindUpdate, AccountID: accountID}
	recreatedUpdateLink := &store.AccountLink{ID: 77, Kind: accountLinkKindUpdate, AccountID: accountID}
	multiLink := &store.AccountLink{ID: 8, Kind: accountLinkKindUpdate, AccountID: accountID, AllowMultiChannel: true}
	addLink := &store.AccountLink{ID: 9, Kind: accountLinkKindAdd, AccountID: accountID}

	aliveAppstore := func(qimei string) *store.WechatAccount {
		creds := map[string]any{"device_guid": validGUID}
		if qimei != "" {
			creds["device_qimei36"] = qimei
		}
		return &store.WechatAccount{ID: accountID, OpenID: "wx-alive", Status: strPtr("alive"), Credentials: creds}
	}

	// 1. alive valid PC appstore reuses bound device identity.
	if g, q := app.reusableUpdateDeviceIdentity(updateLink, aliveAppstore(validPCQimei), "appstore"); g != validGUID || q != validPCQimei {
		t.Fatalf("alive valid PC appstore = (%q, %q), want (%q, %q)", g, q, validGUID, validPCQimei)
	}

	// 2. expired appstore returns empty.
	expired := &store.WechatAccount{
		ID:          accountID,
		OpenID:      "wx-expired",
		Status:      strPtr("expired"),
		Credentials: map[string]any{"device_guid": validGUID, "device_qimei36": validPCQimei},
	}
	if g, q := app.reusableUpdateDeviceIdentity(updateLink, expired, "appstore"); g != "" || q != "" {
		t.Fatalf("expired appstore = (%q, %q), want empty", g, q)
	}

	// 3. alive legacy / non-PC / empty qimei appstore returns empty.
	for _, tc := range []struct {
		name  string
		qimei string
	}{
		{name: "legacy", qimei: legacyQimei},
		{name: "non-pc", qimei: nonPCQimei},
		{name: "empty", qimei: ""},
	} {
		if g, q := app.reusableUpdateDeviceIdentity(updateLink, aliveAppstore(tc.qimei), "appstore"); g != "" || q != "" {
			t.Fatalf("alive appstore (%s) = (%q, %q), want empty", tc.name, g, q)
		}
	}

	// 4. cross-channel returns empty.
	if g, q := app.reusableUpdateDeviceIdentity(updateLink, aliveAppstore(validPCQimei), gameAssistTag); g != "" || q != "" {
		t.Fatalf("cross-channel = (%q, %q), want empty", g, q)
	}
	gaAcc := &store.WechatAccount{
		ID:          accountID,
		OpenID:      "ga-alive",
		Status:      strPtr("alive"),
		Credentials: map[string]any{"provider": gameAssistTag, "device_guid": validGUID, "device_qimei36": nonPCQimei},
	}
	if g, q := app.reusableUpdateDeviceIdentity(updateLink, gaAcc, "appstore"); g != "" || q != "" {
		t.Fatalf("cross-channel reverse = (%q, %q), want empty", g, q)
	}
	if g, q := app.reusableUpdateDeviceIdentity(updateLink, gaAcc, gameAssistTag); g != validGUID || q != nonPCQimei {
		t.Fatalf("same-channel gameassist = (%q, %q), want (%q, %q)", g, q, validGUID, nonPCQimei)
	}

	// 5. multi-channel or add link returns empty.
	if g, q := app.reusableUpdateDeviceIdentity(multiLink, aliveAppstore(validPCQimei), "appstore"); g != "" || q != "" {
		t.Fatalf("multi-channel link = (%q, %q), want empty", g, q)
	}
	if g, q := app.reusableUpdateDeviceIdentity(addLink, aliveAppstore(validPCQimei), "appstore"); g != "" || q != "" {
		t.Fatalf("add link = (%q, %q), want empty", g, q)
	}

	// 6. rejected account device skips reuse across both original and recreated update links,
	// and recovers after clearAccountDeviceRejections.
	app.markAccountDeviceRejected(accountID, validGUID)
	if g, q := app.reusableUpdateDeviceIdentity(updateLink, aliveAppstore(validPCQimei), "appstore"); g != "" || q != "" {
		t.Fatalf("rejected account device (original link) = (%q, %q), want empty", g, q)
	}
	if g, q := app.reusableUpdateDeviceIdentity(recreatedUpdateLink, aliveAppstore(validPCQimei), "appstore"); g != "" || q != "" {
		t.Fatalf("rejected account device (recreated link) = (%q, %q), want empty", g, q)
	}
	app.clearAccountDeviceRejections(accountID)
	if g, q := app.reusableUpdateDeviceIdentity(recreatedUpdateLink, aliveAppstore(validPCQimei), "appstore"); g != validGUID || q != validPCQimei {
		t.Fatalf("after clearAccountDeviceRejections = (%q, %q), want (%q, %q)", g, q, validGUID, validPCQimei)
	}
}

func TestHandleLinkCallbackFailureRetiresSubscriptionAndRecords403(t *testing.T) {
	const (
		sessionID = "sess-403"
		accountID = int64(101)
		guid      = "31c51085abcdef0123456789abcdef01"
	)
	updateLink := &store.AccountLink{ID: 42, Kind: accountLinkKindUpdate, AccountID: accountID}
	addLink := &store.AccountLink{ID: 43, Kind: accountLinkKindAdd, AccountID: accountID}

	app := &App{qrSessions: map[string]*qrLoginSession{}}
	login := &qrLoginSession{
		Session: &qr.Session{
			ID:         sessionID,
			Product:    "appstore",
			ClientGUID: guid,
		},
	}
	app.qrSessions[sessionID] = login

	// Non-terminal error leaves session intact and records nothing.
	app.handleLinkCallbackFailure(updateLink, login, errors.New("temporary network error"))
	if app.getQRSession(sessionID) == nil {
		t.Fatal("non-terminal error dropped QR session")
	}
	login.mu.Lock()
	rejected := login.callbackRejected
	login.mu.Unlock()
	if rejected {
		t.Fatal("non-terminal error marked session callbackRejected")
	}
	if app.isAccountDeviceRejected(accountID, guid) {
		t.Fatal("non-terminal error recorded rejected guid")
	}

	// Add link HTTP 403 retires session but does not record rejection against base account.
	cbErr := &qr.AppstoreCallbackError{Status: http.StatusForbidden, Code: qr.AppstoreCodeNoAuth, Reason: "回调请求被拒绝"}
	app.handleLinkCallbackFailure(addLink, login, cbErr)
	if app.isAccountDeviceRejected(accountID, guid) {
		t.Fatal("add link HTTP 403 should not record rejected guid on base account")
	}

	// Update link HTTP 403 account login risk (-105) retires the failed QR session
	// without marking the account's existing device guid as rejected.
	riskErr := &qr.AppstoreCallbackError{
		Status: http.StatusForbidden,
		Code:   qr.AppstoreCodeLoginRisk,
		Reason: "该微信账号存在登录风险，暂时无法登录 PC 应用宝，账号未保存",
	}
	app.handleLinkCallbackFailure(updateLink, login, riskErr)
	login.mu.Lock()
	rejected = login.callbackRejected
	login.mu.Unlock()
	if !rejected {
		t.Fatal("HTTP 403 -105 callback error did not mark session callbackRejected")
	}
	if app.isAccountDeviceRejected(accountID, guid) {
		t.Fatal("HTTP 403 -105 account login risk should not record rejected guid for account")
	}

	// Reset callbackRejected to test confirmed device rejection (-107).
	login.mu.Lock()
	login.callbackRejected = false
	login.mu.Unlock()

	// Update link HTTP 403 AppstoreCallbackError keeps session cached for HTTP 422 replies,
	// marks callbackRejected (excluding it from keepKeys and releasing subscription),
	// and records the rejected guid for the account.
	app.handleLinkCallbackFailure(updateLink, login, cbErr)
	if app.getQRSession(sessionID) == nil {
		t.Fatal("HTTP 403 callback error should keep QR session cached for HTTP 422 replies")
	}
	login.mu.Lock()
	rejected = login.callbackRejected
	login.mu.Unlock()
	if !rejected {
		t.Fatal("HTTP 403 callback error did not mark session callbackRejected")
	}
	if !app.isAccountDeviceRejected(accountID, guid) {
		t.Fatal("HTTP 403 callback error did not record rejected guid for account")
	}
}
