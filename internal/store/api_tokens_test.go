package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"notebook/internal/store"
)

func TestAPITokenLifecycle(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	u := store.User{ID: "u-alice", Username: "alice", Hash: "x", Role: store.RoleUser}
	if err := db.CreateUser(ctx, u); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	raw, tok, err := db.CreateAPIToken(ctx, u.ID, "daily")
	if err != nil {
		t.Fatalf("CreateAPIToken: %v", err)
	}
	if !strings.HasPrefix(raw, store.APITokenPrefix) {
		t.Fatalf("raw token %q missing prefix %q", raw, store.APITokenPrefix)
	}
	if tok.Prefix != raw[:len(store.APITokenPrefix)+8] {
		t.Fatalf("prefix = %q, want the token's first characters", tok.Prefix)
	}

	list, err := db.ListAPITokens(ctx, u.ID)
	if err != nil {
		t.Fatalf("ListAPITokens: %v", err)
	}
	if len(list) != 1 || list[0].ID != tok.ID || list[0].Name != "daily" {
		t.Fatalf("ListAPITokens = %+v, want one row for %q", list, tok.ID)
	}
	if list[0].LastUsedAt != nil {
		t.Fatalf("LastUsedAt = %v before first use, want nil", list[0].LastUsedAt)
	}

	got, err := db.UserByAPIToken(ctx, raw)
	if err != nil {
		t.Fatalf("UserByAPIToken: %v", err)
	}
	if got.ID != u.ID || got.Username != u.Username {
		t.Fatalf("UserByAPIToken = %+v, want %+v", got, u)
	}

	list, err = db.ListAPITokens(ctx, u.ID)
	if err != nil {
		t.Fatalf("ListAPITokens after use: %v", err)
	}
	if len(list) != 1 || list[0].LastUsedAt == nil {
		t.Fatalf("LastUsedAt not recorded after a use: %+v", list)
	}

	if err := db.RevokeAPIToken(ctx, u.ID, tok.ID); err != nil {
		t.Fatalf("RevokeAPIToken: %v", err)
	}
	if _, err := db.UserByAPIToken(ctx, raw); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("UserByAPIToken after revoke: err = %v, want ErrNotFound", err)
	}
	list, err = db.ListAPITokens(ctx, u.ID)
	if err != nil {
		t.Fatalf("ListAPITokens after revoke: %v", err)
	}
	if len(list) != 0 {
		t.Fatalf("ListAPITokens after revoke = %+v, want empty", list)
	}
	if err := db.RevokeAPIToken(ctx, u.ID, tok.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("second RevokeAPIToken: err = %v, want ErrNotFound", err)
	}
}

func TestAPITokenLookupRejectsUnknownAndEmpty(t *testing.T) {
	db := openTestDB(t)
	for _, raw := range []string{"", "   ", store.APITokenPrefix + "nope"} {
		if _, err := db.UserByAPIToken(context.Background(), raw); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("UserByAPIToken(%q): err = %v, want ErrNotFound", raw, err)
		}
	}
}

func TestAPITokenRejectedWhenUserDisabled(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	u := store.User{ID: "u-bob", Username: "bob", Hash: "x", Role: store.RoleUser}
	if err := db.CreateUser(ctx, u); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	raw, _, err := db.CreateAPIToken(ctx, u.ID, "bot")
	if err != nil {
		t.Fatalf("CreateAPIToken: %v", err)
	}
	if err := db.SetUserDisabled(ctx, u.ID, true); err != nil {
		t.Fatalf("SetUserDisabled: %v", err)
	}
	if _, err := db.UserByAPIToken(ctx, raw); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("UserByAPIToken for disabled user: err = %v, want ErrNotFound", err)
	}
}

func TestRevokeAPITokenIsScopedToOwner(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	for _, id := range []string{"u-alice", "u-bob"} {
		if err := db.CreateUser(ctx, store.User{ID: id, Username: id, Hash: "x", Role: store.RoleUser}); err != nil {
			t.Fatalf("CreateUser %q: %v", id, err)
		}
	}
	raw, tok, err := db.CreateAPIToken(ctx, "u-alice", "alice-token")
	if err != nil {
		t.Fatalf("CreateAPIToken: %v", err)
	}
	if err := db.RevokeAPIToken(ctx, "u-bob", tok.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("RevokeAPIToken by another user: err = %v, want ErrNotFound", err)
	}
	if _, err := db.UserByAPIToken(ctx, raw); err != nil {
		t.Fatalf("token was revoked by a non-owner: %v", err)
	}
}

func TestMigrateAddsAPITokensToV1Database(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	// Rewind to the v1 shape: drop the v2 table and lower the version, then
	// prove Migrate recreates it and lands on the current version.
	if _, err := db.Exec(ctx, "DROP TABLE api_tokens"); err != nil {
		t.Fatalf("drop api_tokens: %v", err)
	}
	if _, err := db.Exec(ctx, "PRAGMA user_version = 1"); err != nil {
		t.Fatalf("set user_version: %v", err)
	}
	if err := db.Migrate(); err != nil {
		t.Fatalf("Migrate from v1: %v", err)
	}
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 6 {
		t.Fatalf("user_version = %d after migrating a v1 database, want 6", version)
	}
	u := store.User{ID: "u-carol", Username: "carol", Hash: "x", Role: store.RoleUser}
	if err := db.CreateUser(ctx, u); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if _, _, err := db.CreateAPIToken(ctx, u.ID, "after-migrate"); err != nil {
		t.Fatalf("CreateAPIToken after migration: %v", err)
	}
}
