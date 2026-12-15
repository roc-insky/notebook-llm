package store

// Share links are capability URLs: the token in the path is the only
// credential, so it must be unguessable and short-lived. Only sha256(token) is
// stored, exactly like API tokens; the raw value is returned once, at creation.
//
// A share link is single-note and read-only. It is not an API credential: it is
// resolved by the anonymous /s/ routes and never accepted as a bearer token.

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
	// ShareTokenPrefix marks a share token so a leaked string is recognisable
	// and so tokens cannot be confused with API tokens ("nb_").
	ShareTokenPrefix = "sh_"
	// ShareTTL is how long a share link stays usable. Fixed on purpose: a
	// capability link that lives longer than a coffee break starts to look
	// like an unmanaged public page.
	ShareTTL = 30 * time.Minute
)

// ShareLink is one share row without the secret.
type ShareLink struct {
	ID        string
	UserID    string
	NoteID    string
	CreatedAt time.Time
	ExpiresAt time.Time
}

// CreateShareLink issues a share link for one note and returns the raw token.
// The raw value is never stored; only its SHA-256 is.
func (db *DB) CreateShareLink(ctx context.Context, userID, noteID string, ttl time.Duration) (string, ShareLink, error) {
	if userID == "" {
		return "", ShareLink{}, errors.New("store: CreateShareLink: empty user id")
	}
	if noteID == "" {
		return "", ShareLink{}, errors.New("store: CreateShareLink: empty note id")
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return "", ShareLink{}, fmt.Errorf("store: CreateShareLink: random: %w", err)
	}
	token := ShareTokenPrefix + base64.RawURLEncoding.EncodeToString(secret)
	hash := hashShareToken(token)
	id := "s-" + hash[:24]
	now := time.Now().UTC()
	expires := now.Add(ttl)

	if _, err := db.Exec(ctx,
		`INSERT INTO share_links (id, user_id, note_id, token_hash, created_at, expires_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		id, userID, noteID, hash, formatTime(now), formatTime(expires)); err != nil {
		return "", ShareLink{}, fmt.Errorf("store: CreateShareLink: %w", err)
	}
	return token, ShareLink{ID: id, UserID: userID, NoteID: noteID, CreatedAt: now, ExpiresAt: expires}, nil
}

// ResolveShareLink maps a raw token to its row. Unknown, malformed, expired,
// revoked, and disabled-owner tokens all report ErrNotFound so the caller
// cannot tell them apart.
func (db *DB) ResolveShareLink(ctx context.Context, raw string) (ShareLink, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || !strings.HasPrefix(raw, ShareTokenPrefix) {
		return ShareLink{}, ErrNotFound
	}

	var (
		link      ShareLink
		created   string
		expires   string
		disabled  int
		revokedAt sql.NullString
	)
	err := db.QueryRowContext(ctx,
		`SELECT s.id, s.user_id, s.note_id, s.created_at, s.expires_at, u.disabled, s.revoked_at
		   FROM share_links s JOIN users u ON u.id = s.user_id
		  WHERE s.token_hash = ?`, hashShareToken(raw)).
		Scan(&link.ID, &link.UserID, &link.NoteID, &created, &expires, &disabled, &revokedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ShareLink{}, ErrNotFound
		}
		return ShareLink{}, fmt.Errorf("store: ResolveShareLink: %w", err)
	}
	if disabled != 0 || revokedAt.Valid {
		return ShareLink{}, ErrNotFound
	}
	// Compared as parsed instants rather than text: formatTime has second
	// precision, and the boundary (expires_at == now) must fail closed.
	expiresAt, err := parseTime(expires)
	if err != nil {
		return ShareLink{}, fmt.Errorf("store: ResolveShareLink: %w", err)
	}
	if !expiresAt.After(time.Now().UTC()) {
		return ShareLink{}, ErrNotFound
	}
	if link.CreatedAt, err = parseTime(created); err != nil {
		return ShareLink{}, fmt.Errorf("store: ResolveShareLink: %w", err)
	}
	link.ExpiresAt = expiresAt
	return link, nil
}

// ListShareLinks returns the still-usable links for one note of one user,
// newest first. Expired and revoked rows are omitted: the list is what the
// owner can still hand out.
func (db *DB) ListShareLinks(ctx context.Context, userID, noteID string) ([]ShareLink, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT id, user_id, note_id, created_at, expires_at
		   FROM share_links
		  WHERE user_id = ? AND note_id = ? AND revoked_at IS NULL AND expires_at > ?
		  ORDER BY created_at DESC, id DESC`, userID, noteID, formatTime(time.Now().UTC()))
	if err != nil {
		return nil, fmt.Errorf("store: ListShareLinks: %w", err)
	}
	defer rows.Close()

	var links []ShareLink
	for rows.Next() {
		var (
			link    ShareLink
			created string
			expires string
		)
		if err := rows.Scan(&link.ID, &link.UserID, &link.NoteID, &created, &expires); err != nil {
			return nil, fmt.Errorf("store: ListShareLinks: %w", err)
		}
		if link.CreatedAt, err = parseTime(created); err != nil {
			return nil, fmt.Errorf("store: ListShareLinks: %w", err)
		}
		if link.ExpiresAt, err = parseTime(expires); err != nil {
			return nil, fmt.Errorf("store: ListShareLinks: %w", err)
		}
		links = append(links, link)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: ListShareLinks: %w", err)
	}
	return links, nil
}

// RevokeShareLink marks one link as revoked. A link that is already revoked, or
// one belonging to another user or note, reports ErrNotFound so the caller
// cannot probe ids.
func (db *DB) RevokeShareLink(ctx context.Context, userID, noteID, shareID string) error {
	res, err := db.Exec(ctx,
		`UPDATE share_links SET revoked_at = ?
		  WHERE id = ? AND user_id = ? AND note_id = ? AND revoked_at IS NULL`,
		formatTime(time.Now().UTC()), shareID, userID, noteID)
	if err != nil {
		return fmt.Errorf("store: RevokeShareLink: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: RevokeShareLink: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("%w: share link %q", ErrNotFound, shareID)
	}
	return nil
}

// DeleteExpiredShareLinks drops rows that expired before `before`. Expired rows
// are already unusable; this only keeps the table from growing forever.
func (db *DB) DeleteExpiredShareLinks(ctx context.Context, before time.Time) (int64, error) {
	res, err := db.Exec(ctx, "DELETE FROM share_links WHERE expires_at <= ?", formatTime(before))
	if err != nil {
		return 0, fmt.Errorf("store: DeleteExpiredShareLinks: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("store: DeleteExpiredShareLinks: %w", err)
	}
	return n, nil
}

// hashShareToken is the on-disk form of a share token. The token carries 256
// bits of randomness, so a fast hash is enough.
func hashShareToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}
