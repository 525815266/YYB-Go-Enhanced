package protocol

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"yyb_go/internal/store"
)

func TestNativeSessionNeedsRenewal(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "yyb.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	status := "alive"
	creds := LoginBufferCredentials{Provider: "ldplayer", OpenID: "ldplayer:synthetic-due"}
	acc, err := db.UpsertAccount(ctx, creds.OpenID, "synthetic-ticket", nil, nil, nil, nil, creds.ToMap(), &status)
	if err != nil {
		t.Fatal(err)
	}
	pool := NewPool(DefaultConfig(), db)
	now := time.Now()

	st := syntheticNativeSession()
	st.PSK.ExpiredAt = now.Add(7 * 24 * time.Hour).Unix()
	if err := db.PutSessionForAccount(ctx, acc, st.Session.UIN, st.toBlob(), st.PSK.ExpiredAt, ""); err != nil {
		t.Fatal(err)
	}

	// Just saved: neither 18h session age nor 24h PSK lead time has elapsed.
	if pool.NativeSessionNeedsRenewal(ctx, acc.ID, "", now, 18*time.Hour, 24*time.Hour) {
		t.Fatal("freshly established native session should not need renewal")
	}
	// Once 18h elapses since session UpdatedAt, proactive renewal becomes due.
	if !pool.NativeSessionNeedsRenewal(ctx, acc.ID, "", now.Add(19*time.Hour), 18*time.Hour, 24*time.Hour) {
		t.Fatal("aged native session should become due at 18h")
	}

	// Even if UpdatedAt is fresh, a PSK expiring within 24h triggers renewal.
	st.PSK.ExpiredAt = now.Add(12 * time.Hour).Unix()
	if err := db.PutSessionForAccount(ctx, acc, st.Session.UIN, st.toBlob(), st.PSK.ExpiredAt, ""); err != nil {
		t.Fatal(err)
	}
	if !pool.NativeSessionNeedsRenewal(ctx, acc.ID, "", now, 18*time.Hour, 24*time.Hour) {
		t.Fatal("native session with PSK expiring within 24h should need renewal")
	}

	// Spent AutoKey (AttemptedAt != 0) is not eligible for native renewal.
	st.AutoAuth.AttemptedAt = now.Unix()
	if err := db.PutSessionForAccount(ctx, acc, st.Session.UIN, st.toBlob(), st.PSK.ExpiredAt, ""); err != nil {
		t.Fatal(err)
	}
	if pool.NativeSessionNeedsRenewal(ctx, acc.ID, "", now.Add(24*time.Hour), 18*time.Hour, 24*time.Hour) {
		t.Fatal("consumed AutoKey must not be scheduled for native renewal")
	}
}

func TestAliveLDPlayerNeverReplaysSingleShotTicketAfterSessionPrepared(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "yyb.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	status := "alive"
	creds := LoginBufferCredentials{Provider: "ldplayer", OpenID: "ldplayer:synthetic-single-shot"}
	acc, err := db.UpsertAccount(ctx, creds.OpenID, "consumed-ticket", nil, nil, nil, nil, creds.ToMap(), &status)
	if err != nil {
		t.Fatal(err)
	}
	st := syntheticNativeSession()
	// Expired PSK and consumed AutoAuth key simulate an exhausted native session
	// on an alive LDPlayer account whose single-shot LoginBuffer was already used.
	st.PSK.ExpiredAt = time.Now().Add(-time.Hour).Unix()
	st.AutoAuth.AttemptedAt = time.Now().Add(-time.Hour).Unix()
	if err := db.PutSessionForAccount(ctx, acc, st.Session.UIN, st.toBlob(), time.Now().Add(time.Hour).Unix(), ""); err != nil {
		t.Fatal(err)
	}

	pool := NewPool(DefaultConfig(), db)
	if _, err := pool.state(ctx, acc.LoginBuffer, acc.ID, "", false, acc); !errors.Is(err, ErrCachedSessionUnavailable) {
		t.Fatalf("expected ErrCachedSessionUnavailable instead of replaying ManualAuth, got %v", err)
	}

	fetchCalled := false
	original := &ShortlinkRejectedError{Code: -14}
	_, err = pool.RecoverCodeSession(ctx, acc, "wx3bb18aff4f2fe45f", "", false, original, func(context.Context) (string, error) {
		fetchCalled = true
		return "", errors.New("fetch must not be called for ldplayer")
	})
	if fetchCalled || !errors.Is(err, original) {
		t.Fatalf("ldplayer -14 recovery should not invoke ticket fetch; err=%v", err)
	}
}

func TestRenewNativeSessionSkipsFreshAndRejectsExpiredAccount(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "yyb.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	status := "alive"
	creds := LoginBufferCredentials{Provider: "ldplayer", OpenID: "ldplayer:synthetic-renew"}
	acc, err := db.UpsertAccount(ctx, creds.OpenID, "ticket", nil, nil, nil, nil, creds.ToMap(), &status)
	if err != nil {
		t.Fatal(err)
	}
	st := syntheticNativeSession()
	st.PSK.ExpiredAt = time.Now().Add(7 * 24 * time.Hour).Unix()
	if err := db.PutSessionForAccount(ctx, acc, st.Session.UIN, st.toBlob(), st.PSK.ExpiredAt, ""); err != nil {
		t.Fatal(err)
	}
	pool := NewPool(DefaultConfig(), db)

	renewed, err := pool.RenewNativeSession(ctx, acc, "", 18*time.Hour, 24*time.Hour, false)
	if err != nil || renewed {
		t.Fatalf("expected fresh session to skip renewal: renewed=%v err=%v", renewed, err)
	}

	if err := db.SetAccountStatus(ctx, acc.ID, "expired"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.RenewNativeSession(ctx, acc, "", 18*time.Hour, 24*time.Hour, true); !errors.Is(err, ErrCachedSessionUnavailable) {
		t.Fatalf("expected ErrCachedSessionUnavailable for expired account, got %v", err)
	}
}
