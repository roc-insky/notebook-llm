package store_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"notebook/internal/store"
)

// TestMigrateQueuesExistingArtifacts checks the one-time v5 migration: live
// notes whose artifact may predate the current-note marker are queued so the
// worker republishes them, while deleted notes and failures without an
// artifact are left alone.
func TestMigrateQueuesExistingArtifacts(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	deleted := now.Add(time.Minute)
	rows := []store.Note{
		{ID: "01LIVE", UserID: "u1", Title: "live", CreatedAt: now, UpdatedAt: now, Revision: 1},
		{ID: "01FAILEDOLD", UserID: "u1", Title: "failed old", CreatedAt: now, UpdatedAt: now, Revision: 1},
		{ID: "01FAILEDNEW", UserID: "u1", Title: "failed new", CreatedAt: now, UpdatedAt: now, Revision: 1},
		{ID: "01TRASH", UserID: "u1", Title: "trash", CreatedAt: now, UpdatedAt: now, Revision: 1, DeletedAt: &deleted},
	}
	for _, n := range rows {
		if err := db.UpsertNote(ctx, n); err != nil {
			t.Fatalf("UpsertNote %s: %v", n.ID, err)
		}
	}
	// Simulate the v4 states: three rows already have an artifact from an old
	// renderer, and one failure never produced one.
	for _, stmt := range []string{
		`UPDATE notes SET render_status = 'ready', rendered_revision = 1 WHERE id IN ('01LIVE', '01TRASH')`,
		`UPDATE notes SET render_status = 'failed', rendered_revision = 1, render_error = 'old failure' WHERE id = '01FAILEDOLD'`,
		`UPDATE notes SET render_status = 'failed', rendered_revision = NULL, render_error = 'boom' WHERE id = '01FAILEDNEW'`,
	} {
		if _, err := db.Exec(ctx, stmt); err != nil {
			t.Fatalf("prepare v4 state: %v", err)
		}
	}
	if _, err := db.Exec(ctx, "PRAGMA user_version = 4"); err != nil {
		t.Fatalf("set user_version: %v", err)
	}
	if err := db.Migrate(); err != nil {
		t.Fatalf("Migrate to v5: %v", err)
	}

	type state struct {
		status   string
		rendered sql.NullInt64
		errText  sql.NullString
	}
	read := func(id string) state {
		t.Helper()
		var st state
		if err := db.QueryRowContext(ctx,
			"SELECT render_status, rendered_revision, render_error FROM notes WHERE id = ?", id).
			Scan(&st.status, &st.rendered, &st.errText); err != nil {
			t.Fatalf("read state %s: %v", id, err)
		}
		return st
	}

	live := read("01LIVE")
	if live.status != "queued" || live.rendered.Valid {
		t.Fatalf("live old artifact state = %+v, want queued with no rendered_revision", live)
	}
	failedOld := read("01FAILEDOLD")
	if failedOld.status != "queued" || failedOld.rendered.Valid || failedOld.errText.Valid {
		t.Fatalf("failed old artifact state = %+v, want queued with error cleared", failedOld)
	}
	failedNew := read("01FAILEDNEW")
	if failedNew.status != "failed" || failedNew.rendered.Valid || !failedNew.errText.Valid || failedNew.errText.String != "boom" {
		t.Fatalf("failed without artifact state = %+v, want failed with original error", failedNew)
	}
	trash := read("01TRASH")
	if trash.status != "ready" || !trash.rendered.Valid || trash.rendered.Int64 != 1 {
		t.Fatalf("deleted old artifact state = %+v, want untouched", trash)
	}
}
