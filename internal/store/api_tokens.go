package store

// API tokens are long-lived bearer credentials for scripts and editors. They
// live apart from sessions: a session expires, a token lives until it is
// revoked. Only sha256(token) is stored, so a database leak cannot be replayed
// against the API; the raw value is returned exactly once, at creation.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// APITokenPrefix marks a notebook token so a leaked string is recognisable.
	APITokenPrefix = "nb_"
	// APITokenNameMaxRunes bounds the label a user gives a token.
	APITokenNameMaxRunes = 80
	// apiTokenPrefixRunes is how much of the raw value the list shows: the
	// scheme prefix plus eight random characters, enough to tell tokens apart.
	apiTokenPrefixRunes = len(APITokenPrefix) + 8
	// apiTokenTouchInterval throttles last_used_at writes. A busy script must
	// not turn every authenticated request into an UPDATE.
	apiTokenTouchInterval = 5 * time.Minute
)

// APIToken is one token row without the secret.
type APIToken struct {
	ID         string
	Name       string
	Prefix     string
	CreatedAt  time.Time
	LastUsedAt *time.Time
}

// CreateAPIToken issues a token for userID and returns the raw value. The raw
// value is never stored; only its SHA-256 is.
func (db *DB) CreateAPIToken(ctx context.Context, userID, name string) (string, APIToken, error) {
	if userID == "" {
		return "", APIToken{}, errors.New("store: CreateAPIToken: empty user id")
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", APIToken{}, fmt.Errorf("store: CreateAPIToken: random: %w", err)
	}
	token := APITokenPrefix + base64.RawURLEncoding.EncodeToString(raw)
	hash := hashAPIToken(token)
	id := "t-" + hash[:24]
	now := time.Now().UTC()
	prefix := token[:apiTokenPrefixRunes]

	if _, err := db.Exec(ctx,
		`INSERT INTO api_tokens (id, user_id, name, token_hash, prefix, created_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		id, userID, name, hash, prefix, formatTime(now)); err != nil {
		return "", APIToken{}, fmt.Errorf("store: CreateAPIToken: %w", err)
	}
	return token, APIToken{ID: id, Name: name, Prefix: prefix, CreatedAt: now}, nil
}

// ListAPITokens returns userID's live tokens, newest first. Revoked tokens are
// omitted: the account page lists what can still be used.
func (db *DB) ListAPITokens(ctx context.Context, userID string) ([]APIToken, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT id, name, prefix, created_at, last_used_at
		   FROM api_tokens
		  WHERE user_id = ? AND revoked_at IS NULL
		  ORDER BY created_at DESC`, userID)
	if err != nil {
		return nil, fmt.Errorf("store: ListAPITokens: %w", err)
	}
	defer rows.Close()

	var tokens []APIToken
	for rows.Next() {
		var (
			tok      APIToken
			created  string
			lastUsed sql.NullString
		)
		if err := rows.Scan(&tok.ID, &tok.Name, &tok.Prefix, &created, &lastUsed); err != nil {
			return nil, fmt.Errorf("store: ListAPITokens: %w", err)
		}
		if tok.CreatedAt, err = parseTime(created); err != nil {
			return nil, fmt.Errorf("store: ListAPITokens: %w", err)
		}
		if lastUsed.Valid {
			t, err := parseTime(lastUsed.String)
			if err != nil {
				return nil, fmt.Errorf("store: ListAPITokens: %w", err)
			}
			tok.LastUsedAt = &t
		}
		tokens = append(tokens, tok)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: ListAPITokens: %w", err)
	}
	return tokens, nil
}

// RevokeAPIToken marks id as revoked. Revoking an already revoked token, or one
// owned by another user, reports ErrNotFound so the caller cannot probe ids.
func (db *DB) RevokeAPIToken(ctx context.Context, userID, id string) error {
	res, err := db.Exec(ctx,
		`UPDATE api_tokens SET revoked_at = ?
		  WHERE id = ? AND user_id = ? AND revoked_at IS NULL`,
		formatTime(time.Now().UTC()), id, userID)
	if err != nil {
		return fmt.Errorf("store: RevokeAPIToken: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: RevokeAPIToken: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("%w: api token %q", ErrNotFound, id)
	}
	return nil
}

// UserByAPIToken resolves a raw token to its owner and refreshes last_used_at
// when it is stale. Unknown, revoked and disabled-owner tokens all report
// ErrNotFound so the HTTP layer cannot distinguish them. The bookkeeping write
// is best effort: a valid credential stays valid even if it fails.
func (db *DB) UserByAPIToken(ctx context.Context, raw string) (User, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return User{}, ErrNotFound
	}

	var (
		tokenID  string
		u        User
		disabled int
		lastUsed sql.NullString
	)
	err := db.QueryRowContext(ctx,
		`SELECT t.id, u.id, u.username, u.role, u.disabled, t.last_used_at
		   FROM api_tokens t JOIN users u ON u.id = t.user_id
		  WHERE t.token_hash = ? AND t.revoked_at IS NULL`, hashAPIToken(raw)).
		Scan(&tokenID, &u.ID, &u.Username, &u.Role, &disabled, &lastUsed)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return User{}, ErrNotFound
		}
		return User{}, fmt.Errorf("store: UserByAPIToken: %w", err)
	}
	if disabled != 0 {
		return User{}, ErrNotFound
	}

	now := time.Now().UTC()
	touch := !lastUsed.Valid
	if lastUsed.Valid {
		if t, err := parseTime(lastUsed.String); err == nil && now.Sub(t) >= apiTokenTouchInterval {
			touch = true
		}
	}
	if touch {
		_, _ = db.Exec(ctx, "UPDATE api_tokens SET last_used_at = ? WHERE id = ?", formatTime(now), tokenID)
	}
	return u, nil
}

// hashAPIToken is the on-disk form of a token. Tokens carry 256 bits of
// randomness, so a fast hash is enough; the lookup is by exact hash, which is
// constant-time at the index level and never compares secrets character by
// character.
func hashAPIToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}
