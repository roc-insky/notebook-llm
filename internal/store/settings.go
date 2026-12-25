package store

import (
	"context"
	"database/sql"
	"errors"
)

// Setting returns one settings row. A missing key is (zero, false, nil), not
// an error, so callers can fall back to defaults.
func (db *DB) Setting(ctx context.Context, key string) (string, bool, error) {
	var value string
	err := db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = $1`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return value, true, nil
}

// SetSetting inserts or replaces one settings row.
func (db *DB) SetSetting(ctx context.Context, key, value string) error {
	_, err := db.ExecContext(ctx,
		`INSERT INTO settings(key, value) VALUES($1, $2)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}
