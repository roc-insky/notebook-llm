package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ErrTagShareNotReplaceable reports that a tag share is not an active long
// link. Only a valid, unexpired long link may be replaced.
var ErrTagShareNotReplaceable = errors.New("store: tag share is not replaceable")

// TagShare is one collection capability link. Only the SHA-256 hex digest of
// the raw token is stored; the raw token is shown once when the link is
// created or replaced. A nil ExpiresAt means the link is long-lived.
type TagShare struct {
	ID        string
	UserID    string
	TagID     string
	CreatedAt time.Time
	ExpiresAt *time.Time
}

func tagShareID(tokenHash string) string {
	prefix := tokenHash
	if len(prefix) > 24 {
		prefix = prefix[:24]
	}
	return "ts-" + prefix
}

// CreateTagShare stores a new collection link for the account's tag. The
// caller hashes the raw token first; tokenHash must be unique across all tag
// shares. An unknown or foreign tag returns ErrNotFound.
func (db *DB) CreateTagShare(ctx context.Context, userID, tagID, tokenHash string, now time.Time, expiresAt *time.Time) (TagShare, error) {
	// Timestamps are stored at second precision, so return the same precision
	// the database will read back.
	now = now.UTC().Truncate(time.Second)
	var expiry *time.Time
	if expiresAt != nil {
		e := expiresAt.UTC().Truncate(time.Second)
		expiry = &e
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return TagShare{}, fmt.Errorf("store: create tag share: %w", err)
	}
	defer tx.Rollback()

	var exists int
	err = tx.QueryRowContext(ctx,
		"SELECT 1 FROM tags WHERE id = ? AND user_id = ?", tagID, userID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return TagShare{}, fmt.Errorf("%w: tag %q for user %q", ErrNotFound, tagID, userID)
	}
	if err != nil {
		return TagShare{}, fmt.Errorf("store: create tag share: %w", err)
	}

	share := TagShare{
		ID:        tagShareID(tokenHash),
		UserID:    userID,
		TagID:     tagID,
		CreatedAt: now,
		ExpiresAt: expiry,
	}
	var expires any
	if expiry != nil {
		expires = formatTime(*expiry)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO tag_share_links (id, user_id, tag_id, token_hash, created_at, expires_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		share.ID, userID, tagID, tokenHash, formatTime(now), expires); err != nil {
		if isUniqueViolation(err) {
			return TagShare{}, fmt.Errorf("%w: tag share token", ErrDuplicate)
		}
		return TagShare{}, fmt.Errorf("store: create tag share: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return TagShare{}, fmt.Errorf("store: create tag share: %w", err)
	}
	return share, nil
}

// ListTagShares returns the account tag's unrevoked, unexpired links in
// creation order. An unknown or foreign tag returns ErrNotFound.
func (db *DB) ListTagShares(ctx context.Context, userID, tagID string, now time.Time) ([]TagShare, error) {
	var exists int
	err := db.QueryRowContext(ctx,
		"SELECT 1 FROM tags WHERE id = ? AND user_id = ?", tagID, userID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: tag %q for user %q", ErrNotFound, tagID, userID)
	}
	if err != nil {
		return nil, fmt.Errorf("store: list tag shares: %w", err)
	}
	rows, err := db.QueryContext(ctx,
		`SELECT id, user_id, tag_id, created_at, expires_at
		 FROM tag_share_links
		 WHERE user_id = ? AND tag_id = ? AND revoked_at IS NULL
		 ORDER BY created_at ASC, id ASC`, userID, tagID)
	if err != nil {
		return nil, fmt.Errorf("store: list tag shares: %w", err)
	}
	defer rows.Close()

	now = now.UTC()
	shares := []TagShare{}
	for rows.Next() {
		share, err := scanTagShare(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list tag shares: %w", err)
		}
		if share.ExpiresAt != nil && !share.ExpiresAt.After(now) {
			continue
		}
		shares = append(shares, share)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list tag shares: %w", err)
	}
	return shares, nil
}

// ResolveTagShare returns the live link with tokenHash. Disabled owners,
// revoked links, expired links and links whose tag was deleted all return
// ErrNotFound without revealing which condition failed.
func (db *DB) ResolveTagShare(ctx context.Context, tokenHash string, now time.Time) (TagShare, error) {
	row := db.QueryRowContext(ctx,
		`SELECT l.id, l.user_id, l.tag_id, l.created_at, l.expires_at, l.revoked_at, u.disabled
		 FROM tag_share_links l
		 JOIN users u ON u.id = l.user_id
		 JOIN tags t ON t.id = l.tag_id AND t.user_id = l.user_id
		 WHERE l.token_hash = ?`, tokenHash)
	var (
		share      TagShare
		created    string
		expires    sql.NullString
		revoked    sql.NullString
		disabled   int
		scanTarget = []any{&share.ID, &share.UserID, &share.TagID, &created, &expires, &revoked, &disabled}
	)
	if err := row.Scan(scanTarget...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return TagShare{}, fmt.Errorf("%w: tag share", ErrNotFound)
		}
		return TagShare{}, fmt.Errorf("store: resolve tag share: %w", err)
	}
	if revoked.Valid || disabled != 0 {
		return TagShare{}, fmt.Errorf("%w: tag share", ErrNotFound)
	}
	createdAt, err := parseTime(created)
	if err != nil {
		return TagShare{}, fmt.Errorf("store: resolve tag share: %w", err)
	}
	share.CreatedAt = createdAt
	if expires.Valid {
		expiresAt, err := parseTime(expires.String)
		if err != nil {
			return TagShare{}, fmt.Errorf("store: resolve tag share: %w", err)
		}
		if !expiresAt.After(now.UTC()) {
			return TagShare{}, fmt.Errorf("%w: tag share", ErrNotFound)
		}
		share.ExpiresAt = &expiresAt
	}
	return share, nil
}

// RevokeTagShare revokes one of the account tag's links. Revoking an unknown,
// foreign or already-revoked link returns ErrNotFound.
func (db *DB) RevokeTagShare(ctx context.Context, userID, tagID, shareID string, now time.Time) error {
	res, err := db.ExecContext(ctx,
		`UPDATE tag_share_links SET revoked_at = ?
		 WHERE id = ? AND user_id = ? AND tag_id = ? AND revoked_at IS NULL`,
		formatTime(now), shareID, userID, tagID)
	if err != nil {
		return fmt.Errorf("store: revoke tag share: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: revoke tag share: %w", err)
	}
	if affected == 0 {
		return fmt.Errorf("%w: tag share %q", ErrNotFound, shareID)
	}
	return nil
}

// ReplaceTagShare atomically revokes the specified active long link and
// creates a new long link. Any failure leaves the old link valid.
func (db *DB) ReplaceTagShare(ctx context.Context, userID, tagID, shareID, tokenHash string, now time.Time) (TagShare, error) {
	now = now.UTC().Truncate(time.Second)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return TagShare{}, fmt.Errorf("store: replace tag share: %w", err)
	}
	defer tx.Rollback()

	var expires sql.NullString
	err = tx.QueryRowContext(ctx,
		`SELECT expires_at FROM tag_share_links
		 WHERE id = ? AND user_id = ? AND tag_id = ? AND revoked_at IS NULL`,
		shareID, userID, tagID).Scan(&expires)
	if errors.Is(err, sql.ErrNoRows) {
		return TagShare{}, fmt.Errorf("%w: tag share %q", ErrNotFound, shareID)
	}
	if err != nil {
		return TagShare{}, fmt.Errorf("store: replace tag share: %w", err)
	}
	if expires.Valid {
		expiresAt, err := parseTime(expires.String)
		if err != nil {
			return TagShare{}, fmt.Errorf("store: replace tag share: %w", err)
		}
		if !expiresAt.After(now) {
			return TagShare{}, fmt.Errorf("%w: tag share %q", ErrNotFound, shareID)
		}
		return TagShare{}, fmt.Errorf("%w: tag share %q", ErrTagShareNotReplaceable, shareID)
	}

	replacement := TagShare{
		ID:        tagShareID(tokenHash),
		UserID:    userID,
		TagID:     tagID,
		CreatedAt: now,
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO tag_share_links (id, user_id, tag_id, token_hash, created_at, expires_at)
		 VALUES (?, ?, ?, ?, ?, NULL)`,
		replacement.ID, userID, tagID, tokenHash, formatTime(now)); err != nil {
		if isUniqueViolation(err) {
			return TagShare{}, fmt.Errorf("%w: tag share token", ErrDuplicate)
		}
		return TagShare{}, fmt.Errorf("store: replace tag share: %w", err)
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE tag_share_links SET revoked_at = ?
		 WHERE id = ? AND user_id = ? AND tag_id = ? AND revoked_at IS NULL`,
		formatTime(now), shareID, userID, tagID)
	if err != nil {
		return TagShare{}, fmt.Errorf("store: replace tag share: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return TagShare{}, fmt.Errorf("store: replace tag share: %w", err)
	}
	if affected != 1 {
		return TagShare{}, fmt.Errorf("%w: tag share %q", ErrNotFound, shareID)
	}
	if err := tx.Commit(); err != nil {
		return TagShare{}, fmt.Errorf("store: replace tag share: %w", err)
	}
	return replacement, nil
}

// RevokeAllTagShares revokes every live collection link. It is used when
// replacing the database with restored data so no pre-restore collection
// capability survives activation. Single-note share links are untouched.
func (db *DB) RevokeAllTagShares(ctx context.Context, now time.Time) error {
	if _, err := db.ExecContext(ctx,
		"UPDATE tag_share_links SET revoked_at = ? WHERE revoked_at IS NULL",
		formatTime(now)); err != nil {
		return fmt.Errorf("store: revoke all tag shares: %w", err)
	}
	return nil
}

type tagShareScanner interface {
	Scan(dest ...any) error
}

func scanTagShare(row tagShareScanner) (TagShare, error) {
	var (
		share   TagShare
		created string
		expires sql.NullString
	)
	if err := row.Scan(&share.ID, &share.UserID, &share.TagID, &created, &expires); err != nil {
		return TagShare{}, err
	}
	createdAt, err := parseTime(created)
	if err != nil {
		return TagShare{}, err
	}
	share.CreatedAt = createdAt
	if expires.Valid {
		expiresAt, err := parseTime(expires.String)
		if err != nil {
			return TagShare{}, err
		}
		share.ExpiresAt = &expiresAt
	}
	return share, nil
}
