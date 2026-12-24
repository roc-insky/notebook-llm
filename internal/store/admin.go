package store

// Admin-facing store methods: user administration and the audit trail.
//
// These live in their own file because they are the only writes the service
// makes on somebody else's behalf. Two rules apply. A password reset writes its
// audit row in the same transaction as the password change and session
// revocation, so a reset is either fully recorded or not applied at all. Every
// other audit row is a best-effort record appended after the mutation
// succeeded: a failed insert is logged, never turned into an error that would
// claim the change did not happen.

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

// Audit actions recorded by the admin endpoints. They are constants so the
// handler and its tests cannot drift apart.
const (
	AuditCreateUser    = "create_user"
	AuditResetPassword = "reset_password"
	AuditDisableUser   = "disable_user"
	AuditEnableUser    = "enable_user"
	AuditUploadPolicy  = "upload_policy"
)

// ErrLastAdmin reports a disable that would leave the service with no enabled
// administrator. The HTTP layer maps it to 409.
var ErrLastAdmin = errors.New("store: last enabled admin")

// auditMaxLimit caps ListAudit; the HTTP layer clamps to the same number.
const auditMaxLimit = 200

// ListUsers returns every account ordered by username. It selects pass_hash
// because User carries it, but callers in the HTTP layer never serialise a
// User directly.
func (db *DB) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := db.QueryContext(ctx,
		"SELECT id, username, pass_hash, role, disabled, created_at, last_login_at FROM users ORDER BY username")
	if err != nil {
		return nil, fmt.Errorf("store: list users: %w", err)
	}
	defer rows.Close()

	users := make([]User, 0, 8)
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list users: scan: %w", err)
		}
		users = append(users, u)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list users: %w", err)
	}
	return users, nil
}

// UserByID returns one account. A missing id returns ErrNotFound.
func (db *DB) UserByID(ctx context.Context, id string) (User, error) {
	row := db.QueryRowContext(ctx,
		"SELECT id, username, pass_hash, role, disabled, created_at, last_login_at FROM users WHERE id = ?", id)
	u, err := scanUser(row)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, fmt.Errorf("%w: user %q: %w", ErrNotFound, id, err)
	}
	if err != nil {
		return User{}, fmt.Errorf("store: user %q: %w", id, err)
	}
	return u, nil
}

// SetUserPassword replaces one account's password hash. A missing id returns
// ErrNotFound. It deliberately does not touch sessions: the caller revokes
// them, because only the caller knows whether this was an administrative reset
// (revoke) or a self-service change (keep the current session).
func (db *DB) SetUserPassword(ctx context.Context, id, hash string) error {
	if hash == "" {
		return errors.New("store: set password: empty hash")
	}
	res, err := db.Exec(ctx, "UPDATE users SET pass_hash = ? WHERE id = ?", hash, id)
	if err != nil {
		return fmt.Errorf("store: set password for user %q: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: set password for user %q: %w", id, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: user %q", ErrNotFound, id)
	}
	return nil
}

// ResetUserPassword replaces one account's password hash, revokes every session
// and records the reset audit row in one transaction. The three writes stand or
// fall together: a reset must never leave the account logged out with the old
// password, nor keep old sessions alive under a new one, nor apply a change the
// audit trail does not record.
func (db *DB) ResetUserPassword(ctx context.Context, id, hash, actorID string) error {
	if hash == "" {
		return errors.New("store: reset password: empty hash")
	}
	if actorID == "" {
		return errors.New("store: reset password: empty actor")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: reset password for user %q: %w", id, err)
	}
	defer tx.Rollback() // no-op after a successful commit

	res, err := tx.ExecContext(ctx, "UPDATE users SET pass_hash = ? WHERE id = ?", hash, id)
	if err != nil {
		return fmt.Errorf("store: reset password for user %q: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: reset password for user %q: %w", id, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: user %q", ErrNotFound, id)
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE user_id = ?", id); err != nil {
		return fmt.Errorf("store: reset password for user %q: revoke sessions: %w", id, err)
	}
	if err := appendAudit(ctx, tx, actorID, AuditResetPassword, id); err != nil {
		return fmt.Errorf("store: reset password for user %q: %w", id, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: reset password for user %q: %w", id, err)
	}
	return nil
}

// SetUserDisabledGuarded flips the disabled flag, refusing to disable the last
// enabled administrator (ErrLastAdmin) and reporting an unknown id as
// ErrNotFound.
//
// The guard is part of the UPDATE rather than a preceding COUNT: the row only
// matches when the requested state is "enabled", the target is not an
// administrator, the target is already disabled, or a second enabled
// administrator exists. SQLite serializes writers, so two concurrent disables
// cannot both observe "another admin exists" and leave nobody in charge; the
// correctness does not depend on the pool being one connection. An UPDATE that
// matches no row is either an unknown id or the refused last admin, so the
// same transaction reads the row back to tell those apart.
func (db *DB) SetUserDisabledGuarded(ctx context.Context, id string, disabled bool) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: set disabled for user %q: %w", id, err)
	}
	defer tx.Rollback() // no-op after a successful commit

	// The third parameter is the requested flag again: when it is 0 (enable)
	// the guard clause is true and the row always matches.
	res, err := tx.ExecContext(ctx, `
		UPDATE users SET disabled = ?
		 WHERE id = ?
		   AND (? = 0 OR role <> ? OR disabled = 1
		        OR (SELECT COUNT(*) FROM users WHERE role = ? AND disabled = 0) > 1)`,
		boolToInt(disabled), id, boolToInt(disabled), RoleAdmin, RoleAdmin)
	if err != nil {
		return fmt.Errorf("store: set disabled for user %q: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: set disabled for user %q: %w", id, err)
	}
	if n == 0 {
		var role string
		var current int
		scanErr := tx.QueryRowContext(ctx,
			"SELECT role, disabled FROM users WHERE id = ?", id).Scan(&role, &current)
		switch {
		case errors.Is(scanErr, sql.ErrNoRows):
			return fmt.Errorf("%w: user %q: %w", ErrNotFound, id, scanErr)
		case scanErr != nil:
			return fmt.Errorf("store: set disabled for user %q: %w", id, scanErr)
		case boolToInt(disabled) == current:
			// Already in the requested state. SQLite may or may not count an
			// UPDATE that stores the value a row already holds, so treat a
			// zero count as the successful no-op it is.
		default:
			return fmt.Errorf("%w: user %q", ErrLastAdmin, id)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: set disabled for user %q: %w", id, err)
	}
	return nil
}

// AuditEntry is one row of the audit trail, already parsed.
type AuditEntry struct {
	At       time.Time
	ActorID  string
	Action   string
	TargetID string
}

// auditWriter is satisfied by *sql.DB and *sql.Tx. It lets a caller that owns a
// transaction reuse the audit insert without this file exposing its SQL.
type auditWriter interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// appendAudit inserts one audit row through ex.
func appendAudit(ctx context.Context, ex auditWriter, actorID, action, targetID string) error {
	if actorID == "" || action == "" || targetID == "" {
		return errors.New("store: append audit: empty field")
	}
	id, err := newAuditID()
	if err != nil {
		return fmt.Errorf("store: append audit: %w", err)
	}
	if _, err := ex.ExecContext(ctx,
		"INSERT INTO audit_log (id, actor_id, action, target_id, at) VALUES (?, ?, ?, ?, ?)",
		id, actorID, action, targetID, formatTime(time.Now().UTC())); err != nil {
		return fmt.Errorf("store: append audit %q: %w", action, err)
	}
	return nil
}

// AppendAudit records one administrative action outside any transaction.
// Callers invoke it only after the mutation succeeded and never roll back on its
// failure.
func (db *DB) AppendAudit(ctx context.Context, actorID, action, targetID string) error {
	return appendAudit(ctx, db.DB, actorID, action, targetID)
}

// ListAudit returns the newest audit rows, up to limit (capped at 200). Ties on
// the second-precision at column fall back to insertion order via rowid, so two
// actions in the same second still read newest-first.
func (db *DB) ListAudit(ctx context.Context, limit int) ([]AuditEntry, error) {
	if limit <= 0 || limit > auditMaxLimit {
		limit = auditMaxLimit
	}
	rows, err := db.QueryContext(ctx,
		"SELECT at, actor_id, action, target_id FROM audit_log ORDER BY at DESC, rowid DESC LIMIT ?", limit)
	if err != nil {
		return nil, fmt.Errorf("store: list audit: %w", err)
	}
	defer rows.Close()

	entries := make([]AuditEntry, 0, limit)
	for rows.Next() {
		var (
			at             string
			actor, act, tg string
		)
		if err := rows.Scan(&at, &actor, &act, &tg); err != nil {
			return nil, fmt.Errorf("store: list audit: scan: %w", err)
		}
		t, err := parseTime(at)
		if err != nil {
			return nil, fmt.Errorf("store: list audit: bad at %q: %w", at, err)
		}
		entries = append(entries, AuditEntry{At: t, ActorID: actor, Action: act, TargetID: tg})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list audit: %w", err)
	}
	return entries, nil
}

// newAuditID returns a random primary key for an audit row. The table has no
// natural key, and a random one keeps concurrent inserts from colliding.
func newAuditID() (string, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("random: %w", err)
	}
	return hex.EncodeToString(raw), nil
}
