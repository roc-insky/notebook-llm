package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	sqlite3 "modernc.org/sqlite"
)

// Roles accepted by the users.role CHECK constraint.
const (
	RoleUser  = "user"
	RoleAdmin = "admin"
)

// User is an account. CreatedAt is set by the caller; LastLoginAt may be zero,
// which is stored as NULL.
type User struct {
	ID          string
	Username    string
	Hash        string
	Role        string
	Disabled    bool
	CreatedAt   time.Time
	LastLoginAt time.Time
}

// CreateUser inserts u. A duplicate id or username returns an error satisfying
// errors.Is(err, ErrDuplicate). An empty Role defaults to RoleUser and a zero
// CreatedAt defaults to the current time (UTC).
func (db *DB) CreateUser(ctx context.Context, u User) error {
	if u.ID == "" {
		return errors.New("store: create user: empty id")
	}
	if u.Username == "" {
		return errors.New("store: create user: empty username")
	}
	role := u.Role
	if role == "" {
		role = RoleUser
	}
	createdAt := u.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}

	_, err := db.Exec(ctx,
		"INSERT INTO users (id, username, pass_hash, role, disabled, created_at, last_login_at) "+
			"VALUES (?, ?, ?, ?, ?, ?, ?)",
		u.ID, u.Username, u.Hash, role, boolToInt(u.Disabled), formatTime(createdAt), formatNullableTime(u.LastLoginAt))
	if err != nil {
		if isUniqueViolation(err) {
			return fmt.Errorf("%w: user %q", ErrDuplicate, u.Username)
		}
		return fmt.Errorf("store: create user %q: %w", u.Username, err)
	}
	return nil
}

// UserByName returns the account with the given username. A missing user
// returns an error satisfying errors.Is(err, ErrNotFound) and
// errors.Is(err, sql.ErrNoRows).
func (db *DB) UserByName(ctx context.Context, name string) (User, error) {
	row := db.QueryRowContext(ctx,
		"SELECT id, username, pass_hash, role, disabled, created_at, last_login_at FROM users WHERE username = ?", name)
	u, err := scanUser(row)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, fmt.Errorf("%w: user %q: %w", ErrNotFound, name, err)
	}
	if err != nil {
		return User{}, fmt.Errorf("store: user %q: %w", name, err)
	}
	return u, nil
}

// SetUserDisabled flips the disabled flag. A missing user returns ErrNotFound.
func (db *DB) SetUserDisabled(ctx context.Context, id string, v bool) error {
	res, err := db.Exec(ctx, "UPDATE users SET disabled = ? WHERE id = ?", boolToInt(v), id)
	if err != nil {
		return fmt.Errorf("store: set disabled for user %q: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: set disabled for user %q: %w", id, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: user %q", ErrNotFound, id)
	}
	return nil
}

// rowScanner is satisfied by *sql.Row and *sql.Rows.
type rowScanner interface {
	Scan(dest ...any) error
}

func scanUser(row rowScanner) (User, error) {
	var (
		u         User
		disabled  int
		createdAt string
		lastLogin sql.NullString
	)
	if err := row.Scan(&u.ID, &u.Username, &u.Hash, &u.Role, &disabled, &createdAt, &lastLogin); err != nil {
		return User{}, err
	}
	u.Disabled = disabled != 0

	t, err := parseTime(createdAt)
	if err != nil {
		return User{}, fmt.Errorf("bad created_at %q: %w", createdAt, err)
	}
	u.CreatedAt = t

	if lastLogin.Valid {
		t, err := parseTime(lastLogin.String)
		if err != nil {
			return User{}, fmt.Errorf("bad last_login_at %q: %w", lastLogin.String, err)
		}
		u.LastLoginAt = t
	}
	return u, nil
}

// SQLite result codes for the duplicate cases this package maps to
// ErrDuplicate. modernc.org/sqlite exposes Code() but not the lib constants.
const (
	sqliteConstraintPrimaryKey = 1555 // SQLITE_CONSTRAINT_PRIMARYKEY
	sqliteConstraintUnique     = 2067 // SQLITE_CONSTRAINT_UNIQUE
)

func isUniqueViolation(err error) bool {
	var se *sqlite3.Error
	if errors.As(err, &se) {
		if code := se.Code(); code == sqliteConstraintUnique || code == sqliteConstraintPrimaryKey {
			return true
		}
	}
	// Belt and braces: a wrapped driver error may only leave the message.
	return strings.Contains(err.Error(), "UNIQUE constraint failed")
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
