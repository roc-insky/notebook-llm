package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"notebook/internal/store"
)

func tagShareIDs(shares []store.TagShare) map[string]bool {
	ids := make(map[string]bool, len(shares))
	for _, share := range shares {
		ids[share.ID] = true
	}
	return ids
}

func TestTagShareLifecycle(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	createTagTestUsers(t, db, "u-alice", "u-bob")

	work, err := db.CreateTag(ctx, "u-alice", "Work")
	if err != nil {
		t.Fatalf("CreateTag Work: %v", err)
	}
	home, err := db.CreateTag(ctx, "u-alice", "Home")
	if err != nil {
		t.Fatalf("CreateTag Home: %v", err)
	}
	bobTag, err := db.CreateTag(ctx, "u-bob", "Other")
	if err != nil {
		t.Fatalf("CreateTag Other: %v", err)
	}

	base := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	expires := base.Add(30 * time.Minute)
	shortHash := hashHex("tag-token-short")
	short, err := db.CreateTagShare(ctx, "u-alice", work.ID, shortHash, base, &expires)
	if err != nil {
		t.Fatalf("CreateTagShare short: %v", err)
	}
	if short.ID == "" || short.UserID != "u-alice" || short.TagID != work.ID {
		t.Fatalf("short share = %+v", short)
	}
	if !short.CreatedAt.Equal(base) {
		t.Fatalf("short CreatedAt = %v, want %v", short.CreatedAt, base)
	}
	if short.ExpiresAt == nil || !short.ExpiresAt.Equal(expires) {
		t.Fatalf("short ExpiresAt = %v, want %v", short.ExpiresAt, expires)
	}

	// The raw token never lands in the table: only its sha256 hex does.
	var stored string
	if err := db.QueryRowContext(ctx, "SELECT token_hash FROM tag_share_links WHERE id = $1", short.ID).Scan(&stored); err != nil {
		t.Fatalf("select token_hash: %v", err)
	}
	if stored != shortHash {
		t.Fatalf("token_hash = %q, want sha256 hex %q", stored, shortHash)
	}

	// A 30m link is valid up to, but not at, its expiry instant.
	got, err := db.ResolveTagShare(ctx, shortHash, expires.Add(-time.Second))
	if err != nil {
		t.Fatalf("ResolveTagShare before expiry: %v", err)
	}
	if got.ID != short.ID || got.TagID != work.ID {
		t.Fatalf("resolved %+v, want %+v", got, short)
	}
	if _, err := db.ResolveTagShare(ctx, shortHash, expires); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("ResolveTagShare at expiry: err = %v, want ErrNotFound", err)
	}
	if list, err := db.ListTagShares(ctx, "u-alice", work.ID, expires.Add(-time.Second)); err != nil || len(list) != 1 || list[0].ID != short.ID {
		t.Fatalf("ListTagShares before expiry = %+v, err %v", list, err)
	}
	if list, err := db.ListTagShares(ctx, "u-alice", work.ID, expires); err != nil || len(list) != 0 {
		t.Fatalf("ListTagShares at expiry = %+v, err %v, want empty", list, err)
	}

	// Long links have no expiry.
	longHash := hashHex("tag-token-long")
	long, err := db.CreateTagShare(ctx, "u-alice", work.ID, longHash, base, nil)
	if err != nil {
		t.Fatalf("CreateTagShare long: %v", err)
	}
	if long.ExpiresAt != nil {
		t.Fatalf("long ExpiresAt = %v, want nil", long.ExpiresAt)
	}
	if got, err := db.ResolveTagShare(ctx, longHash, base.Add(100*365*24*time.Hour)); err != nil || got.ID != long.ID {
		t.Fatalf("ResolveTagShare long = %+v, err %v", got, err)
	}
	if list, err := db.ListTagShares(ctx, "u-alice", work.ID, expires); err != nil || len(list) != 1 || list[0].ID != long.ID {
		t.Fatalf("ListTagShares after short expiry = %+v, err %v", list, err)
	}

	// Duplicate token hashes are rejected.
	if _, err := db.CreateTagShare(ctx, "u-alice", home.ID, shortHash, base, nil); !errors.Is(err, store.ErrDuplicate) {
		t.Fatalf("duplicate token hash: err = %v, want ErrDuplicate", err)
	}

	// Another account cannot create, list, replace or revoke using Alice's tag.
	if _, err := db.CreateTagShare(ctx, "u-bob", work.ID, hashHex("bob-token"), base, nil); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("bob CreateTagShare on alice tag: err = %v, want ErrNotFound", err)
	}
	if _, err := db.CreateTagShare(ctx, "u-alice", bobTag.ID, hashHex("alice-token"), base, nil); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("alice CreateTagShare on bob tag: err = %v, want ErrNotFound", err)
	}
	if _, err := db.ListTagShares(ctx, "u-bob", work.ID, base); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("bob ListTagShares alice tag: err = %v, want ErrNotFound", err)
	}
	if err := db.RevokeTagShare(ctx, "u-bob", work.ID, long.ID, base); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("bob RevokeTagShare alice tag: err = %v, want ErrNotFound", err)
	}
	if err := db.RevokeTagShare(ctx, "u-bob", bobTag.ID, long.ID, base); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("bob RevokeTagShare alice share on own tag: err = %v, want ErrNotFound", err)
	}
	if _, err := db.ReplaceTagShare(ctx, "u-bob", work.ID, long.ID, hashHex("bob-replace"), base); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("bob ReplaceTagShare alice tag: err = %v, want ErrNotFound", err)
	}

	// A disabled owner cannot use a live link.
	if err := db.SetUserDisabledGuarded(ctx, "u-alice", true); err != nil {
		t.Fatalf("disable alice: %v", err)
	}
	if _, err := db.ResolveTagShare(ctx, longHash, base); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("ResolveTagShare disabled owner: err = %v, want ErrNotFound", err)
	}
	if err := db.SetUserDisabledGuarded(ctx, "u-alice", false); err != nil {
		t.Fatalf("enable alice: %v", err)
	}
	if _, err := db.ResolveTagShare(ctx, longHash, base); err != nil {
		t.Fatalf("ResolveTagShare re-enabled owner: %v", err)
	}

	otherHash := hashHex("tag-token-other")
	other, err := db.CreateTagShare(ctx, "u-alice", work.ID, otherHash, base, nil)
	if err != nil {
		t.Fatalf("CreateTagShare other: %v", err)
	}

	// A failed replacement leaves the old long link valid.
	if _, err := db.ReplaceTagShare(ctx, "u-alice", work.ID, long.ID, otherHash, base); !errors.Is(err, store.ErrDuplicate) {
		t.Fatalf("ReplaceTagShare duplicate hash: err = %v, want ErrDuplicate", err)
	}
	if _, err := db.ResolveTagShare(ctx, longHash, base); err != nil {
		t.Fatalf("old link after failed duplicate replace: %v", err)
	}
	if _, err := db.ReplaceTagShare(ctx, "u-alice", work.ID, short.ID, hashHex("replace-short"), base); !errors.Is(err, store.ErrTagShareNotReplaceable) {
		t.Fatalf("ReplaceTagShare short: err = %v, want ErrTagShareNotReplaceable", err)
	}
	if _, err := db.ReplaceTagShare(ctx, "u-alice", work.ID, "ts-missing", hashHex("replace-missing"), base); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("ReplaceTagShare missing: err = %v, want ErrNotFound", err)
	}

	// Replacing a long link revokes only that link and creates a new long link.
	newHash := hashHex("tag-token-new")
	replacement, err := db.ReplaceTagShare(ctx, "u-alice", work.ID, long.ID, newHash, base)
	if err != nil {
		t.Fatalf("ReplaceTagShare: %v", err)
	}
	if replacement.ID == "" || replacement.ID == long.ID || replacement.ExpiresAt != nil || replacement.TagID != work.ID {
		t.Fatalf("replacement = %+v", replacement)
	}
	if _, err := db.ResolveTagShare(ctx, longHash, base); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("old link after replace: err = %v, want ErrNotFound", err)
	}
	if got, err := db.ResolveTagShare(ctx, newHash, base.Add(365*24*time.Hour)); err != nil || got.ID != replacement.ID {
		t.Fatalf("new link after replace = %+v, err %v", got, err)
	}
	if _, err := db.ResolveTagShare(ctx, otherHash, base); err != nil {
		t.Fatalf("unrelated long link after replace: %v", err)
	}
	active, err := db.ListTagShares(ctx, "u-alice", work.ID, base)
	if err != nil {
		t.Fatalf("ListTagShares after replace: %v", err)
	}
	activeIDs := tagShareIDs(active)
	if len(activeIDs) != 3 || !activeIDs[replacement.ID] || !activeIDs[other.ID] || !activeIDs[short.ID] {
		t.Fatalf("active shares after replace = %+v, want replacement, other and short", active)
	}

	// Revoking a link invalidates it immediately and is idempotent only on the first call.
	if err := db.RevokeTagShare(ctx, "u-alice", work.ID, replacement.ID, base); err != nil {
		t.Fatalf("RevokeTagShare: %v", err)
	}
	if _, err := db.ResolveTagShare(ctx, newHash, base); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("resolve after revoke: err = %v, want ErrNotFound", err)
	}
	if err := db.RevokeTagShare(ctx, "u-alice", work.ID, replacement.ID, base); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("revoke twice: err = %v, want ErrNotFound", err)
	}

	// Deleting a tag removes its links; recreating the same name never revives them.
	if err := db.DeleteTag(ctx, "u-alice", work.ID); err != nil {
		t.Fatalf("DeleteTag: %v", err)
	}
	if _, err := db.ResolveTagShare(ctx, otherHash, base); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("resolve after tag delete: err = %v, want ErrNotFound", err)
	}
	if _, err := db.ListTagShares(ctx, "u-alice", work.ID, base); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("list after tag delete: err = %v, want ErrNotFound", err)
	}
	var remaining int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM tag_share_links WHERE tag_id = $1", work.ID).Scan(&remaining); err != nil {
		t.Fatalf("count tag_share_links: %v", err)
	}
	if remaining != 0 {
		t.Fatalf("tag_share_links rows after delete = %d, want 0", remaining)
	}
	if _, err := db.CreateTag(ctx, "u-alice", "Work"); err != nil {
		t.Fatalf("recreate Work: %v", err)
	}
	if _, err := db.ResolveTagShare(ctx, otherHash, base); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("resolve after tag recreate: err = %v, want ErrNotFound", err)
	}

	// RevokeAllTagShares invalidates every live collection link, including long ones.
	homeHash := hashHex("tag-token-home")
	homeExpiry := base.Add(30 * time.Minute)
	if _, err := db.CreateTagShare(ctx, "u-alice", home.ID, homeHash, base, &homeExpiry); err != nil {
		t.Fatalf("CreateTagShare home: %v", err)
	}
	workAgain, err := db.ListTags(ctx, "u-alice", "Work")
	if err != nil || len(workAgain) != 1 {
		t.Fatalf("ListTags Work = %+v, err %v", workAgain, err)
	}
	reviveHash := hashHex("tag-token-revive")
	if _, err := db.CreateTagShare(ctx, "u-alice", workAgain[0].ID, reviveHash, base, nil); err != nil {
		t.Fatalf("CreateTagShare recreated Work: %v", err)
	}
	if err := db.RevokeAllTagShares(ctx, base.Add(time.Minute)); err != nil {
		t.Fatalf("RevokeAllTagShares: %v", err)
	}
	for _, hash := range []string{homeHash, reviveHash} {
		if _, err := db.ResolveTagShare(ctx, hash, base.Add(2*time.Minute)); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("resolve %q after RevokeAllTagShares: err = %v, want ErrNotFound", hash, err)
		}
	}
	var live int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM tag_share_links WHERE revoked_at IS NULL").Scan(&live); err != nil {
		t.Fatalf("count live tag_share_links: %v", err)
	}
	if live != 0 {
		t.Fatalf("live tag_share_links after RevokeAllTagShares = %d, want 0", live)
	}
}
