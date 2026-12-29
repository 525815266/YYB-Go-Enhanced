package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
)

func TestDeleteAccountRequiresMatchingRowAndSnapshot(t *testing.T) {
	db, accounts := fleetTestAccounts(t, 2)
	ctx := context.Background()
	original := accounts[1]
	if err := db.SetAccountStatus(ctx, original.ID, "expired"); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteAccountIfUnchanged(ctx, original); !errors.Is(err, ErrAccountAuthorizationChanged) {
		t.Fatal("stale deletion did not detect the new status", err)
	}
	expired, err := db.GetAccount(ctx, original.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteAccountIfUnchanged(ctx, expired); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteAccount(ctx, expired.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("missing row reported as deleted", err)
	}
	next, err := db.UpsertAccount(ctx, "new-identity", "buffer", nil, nil, nil, nil, nil, nil)
	if err != nil || next.ID != expired.ID {
		t.Fatal("expected ID reuse", err)
	}
	if err := db.DeleteAccountIfUnchanged(ctx, expired); !errors.Is(err, ErrAccountAuthorizationChanged) {
		t.Fatal("stale delete did not reject ID reuse", err)
	}
	if actual, err := db.GetAccount(ctx, next.ID); err != nil || actual.OpenID != next.OpenID {
		t.Fatal("new record lost", err)
	}
}

func TestForgetAccountScriptJobsDoesNotRemoveReplacement(t *testing.T) {
	db, accounts := fleetTestAccounts(t, 1)
	ctx := context.Background()
	id := accounts[0].ID
	original, err := db.UpsertAccountScriptJob(ctx, id, "fixture.js", 42, "0 8 * * *")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpsertAccountScriptJob(ctx, id, "fixture.js", 45, "0 9 * * *"); err != nil {
		t.Fatal(err)
	}
	if err := db.ForgetAccountScriptJobs(ctx, []AccountScriptJob{*original}); err != nil {
		t.Fatal(err)
	}
	if job, err := db.GetAccountScriptJob(ctx, id, "fixture.js"); err != nil || job.QLCronID != 45 {
		t.Fatal("new binding lost", err)
	}
}
