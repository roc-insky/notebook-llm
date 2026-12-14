package store

// Self-service account operations. These live apart from admin.go because the
// actor and the target are the same account: no administrator is involved.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// AuditChangePassword records a user changing their own password.
const AuditChangePassword = "change_password"

// ChangeUserPassword replaces id's password hash, revokes every session of that
// user except keepSession, and records a self-targeted change_password audit
// row. keepSession is the raw cookie token of the session that asked for the
// change; the hash comparison happens inside the transaction, so a caller can
// never lose the cookie it is using. An empty keepSession revokes every
// session.
//
// The three writes share one transaction. A password change must never leave
// other sessions alive under the new secret, nor apply without the audit row
// that explains it.
func (db *DB) ChangeUserPassword(ctx context.Context, id, hash, keepSession string) error {
	if hash == "" {
		return errors.New("store: change password: empty hash")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: change password for user %q: %w", id, err)
	}
	defer tx.Rollback() // no-op after a successful commit

	res, err := tx.ExecContext(ctx, "UPDATE users SET pass_hash = ? WHERE id = ?", hash, id)
	if err != nil {
		return fmt.Errorf("store: change password for user %q: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: change password for user %q: %w", id, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: user %q", ErrNotFound, id)
	}

	query := "DELETE FROM sessions WHERE user_id = ?"
	args := []any{id}
	if keepSession != "" {
		query += " AND id <> ?"
		args = append(args, hashSessionToken(keepSession))
	}
	if _, err := tx.ExecContext(ctx, query, args...); err != nil {
		return fmt.Errorf("store: change password for user %q: revoke sessions: %w", id, err)
	}
	if err := appendAudit(ctx, tx, id, AuditChangePassword, id); err != nil {
		return fmt.Errorf("store: change password for user %q: %w", id, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: change password for user %q: %w", id, err)
	}
	return nil
}

// LastAudit returns the newest audit row for action targeting targetID. The
// account page uses it to report the last administrator reset without reading
// the whole audit log. A missing row is (zero, false, nil).
func (db *DB) LastAudit(ctx context.Context, action, targetID string) (AuditEntry, bool, error) {
	var (
		entry AuditEntry
		at    string
	)
	err := db.QueryRowContext(ctx,
		"SELECT at, actor_id, action, target_id FROM audit_log "+
			"WHERE action = ? AND target_id = ? ORDER BY at DESC, rowid DESC LIMIT 1",
		action, targetID).Scan(&at, &entry.ActorID, &entry.Action, &entry.TargetID)
	if errors.Is(err, sql.ErrNoRows) {
		return AuditEntry{}, false, nil
	}
	if err != nil {
		return AuditEntry{}, false, fmt.Errorf("store: last audit %q for %q: %w", action, targetID, err)
	}
	entry.At, err = parseTime(at)
	if err != nil {
		return AuditEntry{}, false, fmt.Errorf("store: last audit %q for %q: %w", action, targetID, err)
	}
	return entry, true, nil
}
