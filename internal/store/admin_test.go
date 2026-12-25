package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"notebook/internal/store"
)

// TestSetUserDisabledGuardedWithLargerPool proves the last-admin guard is part
// of the UPDATE, not a SELECT/COUNT pair that needs a one-connection pool. The
// pool is widened and two admins are disabled concurrently: exactly one may
// succeed, and the service is never left without an enabled administrator.
func TestSetUserDisabledGuardedWithLargerPool(t *testing.T) {
	db := openTestDB(t)
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)
	ctx := context.Background()

	create := func(id, name, role string) {
		t.Helper()
		if err := db.CreateUser(ctx, store.User{ID: id, Username: name, Hash: "hash-" + name, Role: role}); err != nil {
			t.Fatalf("CreateUser %q: %v", name, err)
		}
	}
	create("u-root", "root", store.RoleAdmin)
	create("u-bob", "bob", store.RoleAdmin)
	create("u-alice", "alice", store.RoleUser)

	start := make(chan struct{})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for _, id := range []string{"u-root", "u-bob"} {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			<-start
			errs <- db.SetUserDisabledGuarded(ctx, id, true)
		}(id)
	}
	close(start)
	wg.Wait()
	close(errs)

	var succeeded, refused int
	for err := range errs {
		switch {
		case err == nil:
			succeeded++
		case errors.Is(err, store.ErrLastAdmin):
			refused++
		default:
			t.Fatalf("concurrent disable: unexpected error %v", err)
		}
	}
	if succeeded != 1 || refused != 1 {
		t.Fatalf("concurrent disables: %d succeeded, %d refused; want exactly one of each", succeeded, refused)
	}

	var enabledAdmins int
	if err := db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM users WHERE role = $1 AND disabled = false", store.RoleAdmin).Scan(&enabledAdmins); err != nil {
		t.Fatalf("count enabled admins: %v", err)
	}
	if enabledAdmins != 1 {
		t.Fatalf("enabled admins = %d, want 1", enabledAdmins)
	}

	// A member is never part of the guard, and repeating the same state is a
	// successful no-op rather than a bogus lockout error.
	if err := db.SetUserDisabledGuarded(ctx, "u-alice", true); err != nil {
		t.Fatalf("disable member: %v", err)
	}
	if err := db.SetUserDisabledGuarded(ctx, "u-alice", true); err != nil {
		t.Fatalf("disable member again: %v", err)
	}

	// Enabling is always legal, including for the one remaining admin.
	var remaining string
	if err := db.QueryRowContext(ctx,
		"SELECT id FROM users WHERE role = $1 AND disabled = false", store.RoleAdmin).Scan(&remaining); err != nil {
		t.Fatalf("find remaining admin: %v", err)
	}
	if err := db.SetUserDisabledGuarded(ctx, remaining, false); err != nil {
		t.Fatalf("enable already-enabled admin: %v", err)
	}

	// An unknown id is ErrNotFound, never ErrLastAdmin (the guard clause would
	// also match zero rows for it).
	if err := db.SetUserDisabledGuarded(ctx, "u-nope", true); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unknown user: err = %v, want ErrNotFound", err)
	}
}

// TestResetUserPasswordIsAtomic proves password, sessions and audit commit
// together. The audit insert is last, so dropping audit_log makes the whole
// reset fail and roll back: the old hash and the old session must survive.
func TestResetUserPasswordIsAtomic(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	if err := db.CreateUser(ctx, store.User{ID: "u-alice", Username: "alice", Hash: "old-hash", Role: store.RoleUser}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	oldToken, err := db.CreateSession(ctx, "u-alice", store.SessionTTL)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	if err := db.ResetUserPassword(ctx, "u-alice", "new-hash", "u-root"); err != nil {
		t.Fatalf("ResetUserPassword: %v", err)
	}
	u, err := db.UserByID(ctx, "u-alice")
	if err != nil {
		t.Fatalf("UserByID: %v", err)
	}
	if u.Hash != "new-hash" {
		t.Fatalf("hash = %q, want new-hash", u.Hash)
	}
	if _, err := db.SessionUser(ctx, oldToken); err == nil {
		t.Fatal("reset left the old session alive")
	}
	var audits int
	if err := db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM audit_log WHERE action = $1 AND target_id = $2 AND actor_id = $3",
		store.AuditResetPassword, "u-alice", "u-root").Scan(&audits); err != nil {
		t.Fatalf("count audit: %v", err)
	}
	if audits != 1 {
		t.Fatalf("reset audit rows = %d, want 1", audits)
	}

	// A second live session, then an audit failure: the reset must not apply.
	token, err := db.CreateSession(ctx, "u-alice", store.SessionTTL)
	if err != nil {
		t.Fatalf("CreateSession after reset: %v", err)
	}
	if _, err := db.Exec(ctx, "DROP TABLE audit_log"); err != nil {
		t.Fatalf("drop audit_log: %v", err)
	}
	if err := db.ResetUserPassword(ctx, "u-alice", "third-hash", "u-root"); err == nil {
		t.Fatal("reset with a broken audit log returned nil, want an error")
	}
	u, err = db.UserByID(ctx, "u-alice")
	if err != nil {
		t.Fatalf("UserByID after failed reset: %v", err)
	}
	if u.Hash != "new-hash" {
		t.Fatalf("failed reset changed the hash to %q, want new-hash", u.Hash)
	}
	if _, err := db.SessionUser(ctx, token); err != nil {
		t.Fatalf("failed reset revoked a session: %v", err)
	}

	// Arguments are validated before anything opens a transaction.
	if err := db.ResetUserPassword(ctx, "u-alice", "", "u-root"); err == nil {
		t.Fatal("empty hash: want an error")
	}
	if err := db.ResetUserPassword(ctx, "u-alice", "x", ""); err == nil {
		t.Fatal("empty actor: want an error")
	}
}
