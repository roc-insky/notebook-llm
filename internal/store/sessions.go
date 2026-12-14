package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

// SessionTTL is the idle timeout for a login session. Every authenticated
// request slides it forward, so an active client stays logged in while an
// abandoned one expires after a week.
const SessionTTL = 7 * 24 * time.Hour

// sessionSlideThreshold is the minimum movement of expires_at that justifies a
// write. Sliding on every request would turn each authenticated GET into an
// UPDATE; an hour of slack is invisible to users and keeps reads read-only.
const sessionSlideThreshold = time.Hour

// CreateSession issues a new session for userID and returns the raw bearer
// token. Only sha256(token) is stored, so a database leak does not leak usable
// cookies.
func (db *DB) CreateSession(ctx context.Context, userID string, ttl time.Duration) (string, error) {
	if userID == "" {
		return "", errors.New("store: CreateSession: empty user id")
	}
	if ttl <= 0 {
		return "", errors.New("store: CreateSession: non-positive ttl")
	}

	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("store: CreateSession: random: %w", err)
	}
	token := base64.RawURLEncoding.EncodeToString(raw)

	now := time.Now().UTC()
	if _, err := db.Exec(ctx,
		"INSERT INTO sessions (id, user_id, created_at, expires_at, ua) VALUES (?, ?, ?, ?, '')",
		hashSessionToken(token), userID, formatTime(now), formatTime(now.Add(ttl))); err != nil {
		return "", fmt.Errorf("store: CreateSession: %w", err)
	}
	return token, nil
}

// Session is a resolved, live session. TTL is the idle window the session was
// issued with (derived from created_at/expires_at), which the HTTP layer needs
// to re-issue the cookie with the same lifetime when the expiry slides. Slid
// reports whether this lookup moved expires_at.
type Session struct {
	User User
	TTL  time.Duration
	Slid bool
}

// SessionInfo resolves a raw token to its session and slides the idle expiry
// when it has drifted far enough to matter. Unknown, expired and disabled
// sessions all report ErrNotFound so callers cannot distinguish them. An
// expired row is deleted on the way out.
func (db *DB) SessionInfo(ctx context.Context, token string) (Session, error) {
	var (
		u        User
		created  string
		expires  string
		disabled int
	)
	if token == "" {
		return Session{}, ErrNotFound
	}
	err := db.QueryRowContext(ctx,
		`SELECT s.created_at, s.expires_at, u.id, u.username, u.role, u.disabled
		   FROM sessions s JOIN users u ON u.id = s.user_id
		  WHERE s.id = ?`, hashSessionToken(token)).
		Scan(&created, &expires, &u.ID, &u.Username, &u.Role, &disabled)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Session{}, ErrNotFound
		}
		return Session{}, fmt.Errorf("store: SessionInfo: %w", err)
	}

	now := time.Now().UTC()
	exp, err := parseTime(expires)
	if err != nil {
		return Session{}, fmt.Errorf("store: SessionInfo: %w", err)
	}
	createdAt, err := parseTime(created)
	if err != nil {
		return Session{}, fmt.Errorf("store: SessionInfo: %w", err)
	}
	if !exp.After(now) {
		// Reap the dead row while it is in hand: sessions are otherwise only
		// deleted by logout or the startup sweep.
		if _, err := db.Exec(ctx, "DELETE FROM sessions WHERE id = ? AND expires_at <= ?",
			hashSessionToken(token), formatTime(now)); err != nil {
			return Session{}, fmt.Errorf("store: SessionInfo: delete expired: %w", err)
		}
		return Session{}, ErrNotFound
	}
	if disabled != 0 {
		return Session{}, ErrNotFound
	}

	// Preserve the session's own idle window rather than assuming SessionTTL:
	// a short-lived session must not be promoted to a week by one request.
	ttl := exp.Sub(createdAt)
	if ttl <= 0 || ttl > SessionTTL {
		ttl = SessionTTL
	}
	info := Session{
		User: User{ID: u.ID, Username: u.Username, Role: u.Role},
		TTL:  ttl,
	}

	// Slide only when the stored expiry is more than an hour behind the ideal
	// idle deadline; this keeps the common case write-free.
	if target := now.Add(ttl); target.Sub(exp) > sessionSlideThreshold {
		if _, err := db.Exec(ctx, "UPDATE sessions SET expires_at = ? WHERE id = ?",
			formatTime(target), hashSessionToken(token)); err != nil {
			return Session{}, fmt.Errorf("store: SessionInfo: slide: %w", err)
		}
		info.Slid = true
	}
	return info, nil
}

// SessionUser is SessionInfo without the slide metadata.
func (db *DB) SessionUser(ctx context.Context, token string) (User, error) {
	info, err := db.SessionInfo(ctx, token)
	if err != nil {
		return User{}, err
	}
	return info.User, nil
}

// DeleteExpiredSessions removes every session whose idle deadline has passed,
// returning how many rows went away. The server sweeps at startup so rows left
// behind by a previous process do not accumulate.
func (db *DB) DeleteExpiredSessions(ctx context.Context, now time.Time) (int64, error) {
	res, err := db.Exec(ctx, "DELETE FROM sessions WHERE expires_at <= ?", formatTime(now.UTC()))
	if err != nil {
		return 0, fmt.Errorf("store: DeleteExpiredSessions: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("store: DeleteExpiredSessions: %w", err)
	}
	return n, nil
}

// DeleteSession removes one session. Missing or empty tokens are a no-op so
// logout can race with expiry.
func (db *DB) DeleteSession(ctx context.Context, token string) error {
	if token == "" {
		return nil
	}
	if _, err := db.Exec(ctx, "DELETE FROM sessions WHERE id = ?", hashSessionToken(token)); err != nil {
		return fmt.Errorf("store: DeleteSession: %w", err)
	}
	return nil
}

// DeleteUserSessions removes every session of a user, e.g. when an account is
// disabled or its password changes.
func (db *DB) DeleteUserSessions(ctx context.Context, userID string) error {
	if userID == "" {
		return nil
	}
	if _, err := db.Exec(ctx, "DELETE FROM sessions WHERE user_id = ?", userID); err != nil {
		return fmt.Errorf("store: DeleteUserSessions: %w", err)
	}
	return nil
}

// hashSessionToken is the only representation of a session token the database
// ever sees.
func hashSessionToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}
