package store_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"notebook/internal/store"
)

func hashSessionToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func newSessionUser(t *testing.T, db *store.DB, id, name string) store.User {
	t.Helper()
	u := store.User{ID: id, Username: name, Hash: "x", Role: store.RoleUser, CreatedAt: time.Now().UTC()}
	if err := db.CreateUser(context.Background(), u); err != nil {
		t.Fatalf("CreateUser %q: %v", name, err)
	}
	return u
}

func TestCreateSessionStoresHashNotToken(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	u := newSessionUser(t, db, "u1", "alice")

	token, err := db.CreateSession(ctx, u.ID, time.Hour)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if token == "" {
		t.Fatal("empty token")
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		t.Fatalf("token %q is not raw base64url: %v", token, err)
	}
	if len(raw) != 32 {
		t.Fatalf("token decodes to %d bytes, want 32", len(raw))
	}

	var id, storedToken string
	if err := db.QueryRowContext(ctx, "SELECT id FROM sessions WHERE user_id = ?", u.ID).Scan(&id); err != nil {
		t.Fatalf("query session: %v", err)
	}
	if id != hashSessionToken(token) {
		t.Fatalf("stored id = %q, want sha256(token) %q", id, hashSessionToken(token))
	}
	if id == token {
		t.Fatal("plaintext token stored in the database")
	}
	// The token must not appear in any column, not just id.
	if err := db.QueryRowContext(ctx, "SELECT id || user_id || created_at || expires_at || ua FROM sessions").Scan(&storedToken); err != nil {
		t.Fatalf("query session row: %v", err)
	}
	if storedToken == token {
		t.Fatal("token recoverable from the session row")
	}
}

func TestCreateSessionRejectsBadInput(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	if _, err := db.CreateSession(ctx, "", time.Hour); err == nil {
		t.Fatal("empty user id must fail")
	}
	if _, err := db.CreateSession(ctx, "nobody", time.Hour); err == nil {
		t.Fatal("missing user must fail (foreign key)")
	}
	u := newSessionUser(t, db, "u1", "alice")
	if _, err := db.CreateSession(ctx, u.ID, 0); err == nil {
		t.Fatal("zero ttl must fail")
	}
	if _, err := db.CreateSession(ctx, u.ID, -time.Hour); err == nil {
		t.Fatal("negative ttl must fail")
	}
}

func TestSessionTokensAreUnique(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	u := newSessionUser(t, db, "u1", "alice")

	a, err := db.CreateSession(ctx, u.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	b, err := db.CreateSession(ctx, u.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Fatal("two sessions share a token")
	}
	for _, token := range []string{a, b} {
		if _, err := db.SessionUser(ctx, token); err != nil {
			t.Fatalf("SessionUser(%q): %v", token, err)
		}
	}
}

func TestSessionUserRoundTrip(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	u := newSessionUser(t, db, "u1", "alice")

	token, err := db.CreateSession(ctx, u.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	got, err := db.SessionUser(ctx, token)
	if err != nil {
		t.Fatalf("SessionUser: %v", err)
	}
	if got.ID != u.ID || got.Username != u.Username || got.Role != u.Role {
		t.Fatalf("SessionUser = %+v, want %+v", got, u)
	}
}

func TestSessionUserRejectsUnknownAndEmptyToken(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	for _, token := range []string{"", "not-a-session", "AAAA"} {
		if _, err := db.SessionUser(ctx, token); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("SessionUser(%q) error = %v, want ErrNotFound", token, err)
		}
	}
}

func TestSessionUserRejectsExpiredSession(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	u := newSessionUser(t, db, "u1", "alice")
	token, err := db.CreateSession(ctx, u.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)
	if _, err := db.Exec(ctx, "UPDATE sessions SET expires_at = ? WHERE id = ?", past, hashSessionToken(token)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SessionUser(ctx, token); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expired session error = %v, want ErrNotFound", err)
	}
	// The expired row is removed on the hit rather than lingering forever.
	var n int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions WHERE id = ?", hashSessionToken(token)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("expired session row survived the lookup")
	}
}

func TestSessionUserRejectsDisabledUser(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	u := newSessionUser(t, db, "u1", "alice")
	token, err := db.CreateSession(ctx, u.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetUserDisabled(ctx, u.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SessionUser(ctx, token); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("disabled user session error = %v, want ErrNotFound", err)
	}
}

func TestSessionInfoSlidesExpiryUsingSessionTTL(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	u := newSessionUser(t, db, "u1", "alice")
	token, err := db.CreateSession(ctx, u.ID, store.SessionTTL)
	if err != nil {
		t.Fatal(err)
	}
	id := hashSessionToken(token)

	// A session created five days ago has two days left. A request slides it
	// back to a full seven-day idle window and reports the slide.
	now := time.Now().UTC()
	if _, err := db.Exec(ctx, "UPDATE sessions SET created_at = ?, expires_at = ? WHERE id = ?",
		now.Add(-5*24*time.Hour).Format(time.RFC3339), now.Add(2*24*time.Hour).Format(time.RFC3339), id); err != nil {
		t.Fatal(err)
	}

	before := time.Now().UTC()
	info, err := db.SessionInfo(ctx, token)
	if err != nil {
		t.Fatalf("SessionInfo: %v", err)
	}
	if !info.Slid {
		t.Fatal("SessionInfo did not report the slide")
	}
	if info.TTL < store.SessionTTL-time.Minute || info.TTL > store.SessionTTL+time.Minute {
		t.Fatalf("TTL = %v, want about %v", info.TTL, store.SessionTTL)
	}
	if info.User.ID != u.ID || info.User.Username != u.Username {
		t.Fatalf("User = %+v, want %+v", info.User, u)
	}

	var stored string
	if err := db.QueryRowContext(ctx, "SELECT expires_at FROM sessions WHERE id = ?", id).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	exp, err := time.Parse(time.RFC3339, stored)
	if err != nil {
		t.Fatalf("stored expires_at %q: %v", stored, err)
	}
	low := before.Add(store.SessionTTL - time.Minute)
	high := time.Now().UTC().Add(store.SessionTTL + time.Minute)
	if exp.Before(low) || exp.After(high) {
		t.Fatalf("slid expiry = %v, want about %v", exp, before.Add(store.SessionTTL))
	}

	// A second request within the hour changes nothing and reports no slide.
	info, err = db.SessionInfo(ctx, token)
	if err != nil {
		t.Fatalf("second SessionInfo: %v", err)
	}
	if info.Slid {
		t.Fatal("second SessionInfo reported a slide")
	}
	var again string
	if err := db.QueryRowContext(ctx, "SELECT expires_at FROM sessions WHERE id = ?", id).Scan(&again); err != nil {
		t.Fatal(err)
	}
	if again != stored {
		t.Fatalf("expiry moved to %q, want unchanged %q", again, stored)
	}
}

func TestSessionInfoPreservesShortSessionTTL(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	u := newSessionUser(t, db, "u1", "alice")
	token, err := db.CreateSession(ctx, u.ID, 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	id := hashSessionToken(token)

	// The session was issued with a two-hour TTL and has 30 minutes left.
	// Sliding must give it another two hours, not the global seven-day TTL.
	now := time.Now().UTC()
	if _, err := db.Exec(ctx, "UPDATE sessions SET created_at = ?, expires_at = ? WHERE id = ?",
		now.Add(-90*time.Minute).Format(time.RFC3339), now.Add(30*time.Minute).Format(time.RFC3339), id); err != nil {
		t.Fatal(err)
	}
	before := time.Now().UTC()
	info, err := db.SessionInfo(ctx, token)
	if err != nil {
		t.Fatalf("SessionInfo: %v", err)
	}
	if !info.Slid {
		t.Fatal("SessionInfo did not slide a short-TTL session")
	}
	if info.TTL < 2*time.Hour-time.Minute || info.TTL > 2*time.Hour+time.Minute {
		t.Fatalf("TTL = %v, want about 2h", info.TTL)
	}
	var stored string
	if err := db.QueryRowContext(ctx, "SELECT expires_at FROM sessions WHERE id = ?", id).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	exp, err := time.Parse(time.RFC3339, stored)
	if err != nil {
		t.Fatalf("stored expires_at %q: %v", stored, err)
	}
	if exp.Before(before.Add(time.Hour)) || exp.After(time.Now().UTC().Add(2*time.Hour+time.Minute)) {
		t.Fatalf("slid expiry = %v, want about %v", exp, before.Add(2*time.Hour))
	}
}

func TestSessionInfoDoesNotSlideWithinThreshold(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	u := newSessionUser(t, db, "u1", "alice")
	token, err := db.CreateSession(ctx, u.ID, store.SessionTTL)
	if err != nil {
		t.Fatal(err)
	}
	id := hashSessionToken(token)
	now := time.Now().UTC()
	steady := now.Add(store.SessionTTL - 30*time.Minute).Format(time.RFC3339)
	if _, err := db.Exec(ctx, "UPDATE sessions SET created_at = ?, expires_at = ? WHERE id = ?",
		now.Add(-30*time.Minute).Format(time.RFC3339), steady, id); err != nil {
		t.Fatal(err)
	}
	info, err := db.SessionInfo(ctx, token)
	if err != nil {
		t.Fatalf("SessionInfo: %v", err)
	}
	if info.Slid {
		t.Fatal("SessionInfo slid an expiry that was less than an hour behind")
	}
	var stored string
	if err := db.QueryRowContext(ctx, "SELECT expires_at FROM sessions WHERE id = ?", id).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != steady {
		t.Fatalf("expiry moved to %q, want unchanged %q", stored, steady)
	}
}

func TestDeleteSession(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	u := newSessionUser(t, db, "u1", "alice")
	token, err := db.CreateSession(ctx, u.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	other, err := db.CreateSession(ctx, u.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteSession(ctx, token); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if _, err := db.SessionUser(ctx, token); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("deleted session error = %v, want ErrNotFound", err)
	}
	if _, err := db.SessionUser(ctx, other); err != nil {
		t.Fatalf("other session was deleted: %v", err)
	}
	// Deleting again is a no-op, not an error: logout may race with expiry.
	if err := db.DeleteSession(ctx, token); err != nil {
		t.Fatalf("second DeleteSession: %v", err)
	}
	if err := db.DeleteSession(ctx, ""); err != nil {
		t.Fatalf("DeleteSession(empty): %v", err)
	}
}

func TestDeleteExpiredSessions(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	u := newSessionUser(t, db, "u1", "alice")

	live, err := db.CreateSession(ctx, u.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	expired, err := db.CreateSession(ctx, u.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)
	if _, err := db.Exec(ctx, "UPDATE sessions SET created_at = ?, expires_at = ? WHERE id = ?",
		past, past, hashSessionToken(expired)); err != nil {
		t.Fatal(err)
	}

	removed, err := db.DeleteExpiredSessions(ctx, time.Now().UTC())
	if err != nil {
		t.Fatalf("DeleteExpiredSessions: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed %d sessions, want 1", removed)
	}
	if _, err := db.SessionUser(ctx, live); err != nil {
		t.Fatalf("live session was deleted: %v", err)
	}
	if _, err := db.SessionUser(ctx, expired); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expired session survived: %v", err)
	}
	// Idempotent: nothing left to remove.
	if removed, err := db.DeleteExpiredSessions(ctx, time.Now().UTC()); err != nil || removed != 0 {
		t.Fatalf("second sweep = %d, %v; want 0, nil", removed, err)
	}
}

func TestDeleteUserSessions(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	alice := newSessionUser(t, db, "u1", "alice")
	bob := newSessionUser(t, db, "u2", "bob")

	aliceTokens := make([]string, 2)
	for i := range aliceTokens {
		token, err := db.CreateSession(ctx, alice.ID, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		aliceTokens[i] = token
	}
	bobToken, err := db.CreateSession(ctx, bob.ID, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	if err := db.DeleteUserSessions(ctx, alice.ID); err != nil {
		t.Fatalf("DeleteUserSessions: %v", err)
	}
	for _, token := range aliceTokens {
		if _, err := db.SessionUser(ctx, token); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("alice session survived: %v", err)
		}
	}
	if _, err := db.SessionUser(ctx, bobToken); err != nil {
		t.Fatalf("bob session was deleted: %v", err)
	}
	// Idempotent.
	if err := db.DeleteUserSessions(ctx, alice.ID); err != nil {
		t.Fatalf("second DeleteUserSessions: %v", err)
	}
}
