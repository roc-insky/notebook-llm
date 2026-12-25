package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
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
			"VALUES ($1, $2, $3, $4, $5, $6, $7)",
		u.ID, u.Username, u.Hash, role, u.Disabled, timeValue(createdAt), nullableTime(&u.LastLoginAt))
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
		"SELECT id, username, pass_hash, role, disabled, created_at, last_login_at FROM users WHERE username = $1", name)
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
	res, err := db.Exec(ctx, "UPDATE users SET disabled = $1 WHERE id = $2", v, id)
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
		lastLogin sql.NullTime
	)
	if err := row.Scan(&u.ID, &u.Username, &u.Hash, &u.Role, &u.Disabled, &u.CreatedAt, &lastLogin); err != nil {
		return User{}, err
	}
	u.CreatedAt = u.CreatedAt.UTC()
	if lastLogin.Valid {
		u.LastLoginAt = lastLogin.Time.UTC()
	}
	return u, nil
}
