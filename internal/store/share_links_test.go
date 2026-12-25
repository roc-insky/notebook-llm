package store_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	"notebook/internal/store"
)

func hashHex(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func hashPrefix(raw string) string { return hashHex(raw)[:24] }

func TestShareLinkLifecycle(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	u := store.User{ID: "u-alice", Username: "alice", Hash: "x", Role: store.RoleUser}
	if err := db.CreateUser(ctx, u); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	raw, link, err := db.CreateShareLink(ctx, u.ID, "01JNOTE", store.ShareTTL)
	if err != nil {
		t.Fatalf("CreateShareLink: %v", err)
	}
	if !strings.HasPrefix(raw, store.ShareTokenPrefix) {
		t.Fatalf("token %q missing prefix", raw)
	}
	if link.ID != "s-"+hashPrefix(raw) {
		t.Fatalf("id = %q, want s-%s", link.ID, hashPrefix(raw))
	}
	if link.UserID != u.ID || link.NoteID != "01JNOTE" {
		t.Fatalf("link = %+v", link)
	}

	// The raw token never lands in the table: only its sha256 hex does.
	var stored string
	if err := db.QueryRowContext(ctx, "SELECT token_hash FROM share_links WHERE id = $1", link.ID).Scan(&stored); err != nil {
		t.Fatalf("select token_hash: %v", err)
	}
	if stored == raw || stored != hashHex(raw) {
		t.Fatalf("token_hash = %q, want sha256 hex", stored)
	}

	got, err := db.ResolveShareLink(ctx, raw)
	if err != nil {
		t.Fatalf("ResolveShareLink: %v", err)
	}
	if got.ID != link.ID || got.NoteID != link.NoteID {
		t.Fatalf("resolved %+v, want %+v", got, link)
	}

	list, err := db.ListShareLinks(ctx, u.ID, "01JNOTE")
	if err != nil {
		t.Fatalf("ListShareLinks: %v", err)
	}
	if len(list) != 1 || list[0].ID != link.ID {
		t.Fatalf("list = %+v", list)
	}

	if err := db.RevokeShareLink(ctx, u.ID, "01JNOTE", link.ID); err != nil {
		t.Fatalf("RevokeShareLink: %v", err)
	}
	if _, err := db.ResolveShareLink(ctx, raw); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("resolve after revoke: err = %v, want ErrNotFound", err)
	}
	if list, _ := db.ListShareLinks(ctx, u.ID, "01JNOTE"); len(list) != 0 {
		t.Fatalf("list after revoke = %+v", list)
	}
	if err := db.RevokeShareLink(ctx, u.ID, "01JNOTE", link.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("revoke twice: err = %v, want ErrNotFound", err)
	}
}

func TestShareLinkRejectsDeadTokens(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	u := store.User{ID: "u-alice", Username: "alice", Hash: "x", Role: store.RoleUser}
	if err := db.CreateUser(ctx, u); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	expired, _, err := db.CreateShareLink(ctx, u.ID, "01JNOTE", -time.Minute)
	if err != nil {
		t.Fatalf("CreateShareLink: %v", err)
	}
	if _, err := db.ResolveShareLink(ctx, expired); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expired token: err = %v, want ErrNotFound", err)
	}

	// ttl 0 puts expires_at exactly on the creation second. The boundary must
	// fail closed: <= now is expired, not > now.
	sameSecond, _, err := db.CreateShareLink(ctx, u.ID, "01JNOTE", 0)
	if err != nil {
		t.Fatalf("CreateShareLink: %v", err)
	}
	if _, err := db.ResolveShareLink(ctx, sameSecond); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("same-second token: err = %v, want ErrNotFound", err)
	}

	for _, raw := range []string{"sh_nope", "", "nb_x"} {
		if _, err := db.ResolveShareLink(ctx, raw); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("ResolveShareLink(%q): err = %v, want ErrNotFound", raw, err)
		}
	}

	live, _, err := db.CreateShareLink(ctx, u.ID, "01JNOTE", store.ShareTTL)
	if err != nil {
		t.Fatalf("CreateShareLink: %v", err)
	}
	if err := db.SetUserDisabledGuarded(ctx, u.ID, true); err != nil {
		t.Fatalf("SetUserDisabledGuarded: %v", err)
	}
	if _, err := db.ResolveShareLink(ctx, live); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("disabled owner: err = %v, want ErrNotFound", err)
	}
}

func TestShareLinkOwnershipScoping(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	alice := store.User{ID: "u-alice", Username: "alice", Hash: "x", Role: store.RoleUser}
	bob := store.User{ID: "u-bob", Username: "bob", Hash: "x", Role: store.RoleUser}
	for _, u := range []store.User{alice, bob} {
		if err := db.CreateUser(ctx, u); err != nil {
			t.Fatalf("CreateUser(%s): %v", u.ID, err)
		}
	}

	_, link, err := db.CreateShareLink(ctx, alice.ID, "01JNOTE", store.ShareTTL)
	if err != nil {
		t.Fatalf("CreateShareLink: %v", err)
	}

	// Another user sees nothing under the same note id, and cannot revoke.
	if list, err := db.ListShareLinks(ctx, bob.ID, "01JNOTE"); err != nil || len(list) != 0 {
		t.Fatalf("bob list = %+v, err = %v, want empty", list, err)
	}
	if err := db.RevokeShareLink(ctx, bob.ID, "01JNOTE", link.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("bob revoke: err = %v, want ErrNotFound", err)
	}
	// Alice's link is untouched by bob's failed revoke.
	if list, err := db.ListShareLinks(ctx, alice.ID, "01JNOTE"); err != nil || len(list) != 1 {
		t.Fatalf("alice list = %+v, err = %v, want one link", list, err)
	}
}

func TestDeleteExpiredShareLinks(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	u := store.User{ID: "u-alice", Username: "alice", Hash: "x", Role: store.RoleUser}
	if err := db.CreateUser(ctx, u); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	_, oldLink, err := db.CreateShareLink(ctx, u.ID, "01JNOTE", -25*time.Hour)
	if err != nil {
		t.Fatalf("CreateShareLink(old): %v", err)
	}
	_, recentLink, err := db.CreateShareLink(ctx, u.ID, "01JNOTE", -time.Hour)
	if err != nil {
		t.Fatalf("CreateShareLink(recent): %v", err)
	}
	_, liveLink, err := db.CreateShareLink(ctx, u.ID, "01JNOTE", store.ShareTTL)
	if err != nil {
		t.Fatalf("CreateShareLink(live): %v", err)
	}

	n, err := db.DeleteExpiredShareLinks(ctx, time.Now().UTC().Add(-24*time.Hour))
	if err != nil {
		t.Fatalf("DeleteExpiredShareLinks: %v", err)
	}
	if n != 1 {
		t.Fatalf("deleted %d rows, want 1", n)
	}
	// The window is about age, not validity: a link that expired an hour ago
	// must survive until it is 24h old. ResolveShareLink cannot tell the
	// difference (both are 404), so count rows by id.
	for _, tc := range []struct {
		name string
		id   string
		want int
	}{
		{"old", oldLink.ID, 0},
		{"recent", recentLink.ID, 1},
		{"live", liveLink.ID, 1},
	} {
		var rows int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM share_links WHERE id = $1", tc.id).Scan(&rows); err != nil {
			t.Fatalf("count %s: %v", tc.name, err)
		}
		if rows != tc.want {
			t.Fatalf("%s rows = %d, want %d", tc.name, rows, tc.want)
		}
	}
}
