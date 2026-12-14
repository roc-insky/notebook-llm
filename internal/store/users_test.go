package store_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"notebook/internal/store"
)

func openTestDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "notebook.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close db: %v", err)
		}
	})
	if err := db.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return db
}

func TestCreateUserRejectsDuplicate(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	u := store.User{ID: "01J", Username: "alice", Hash: "x", Role: "user"}
	if err := db.CreateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	err := db.CreateUser(ctx, u)
	if err == nil {
		t.Fatal("want unique violation")
	}
	if !errors.Is(err, store.ErrDuplicate) {
		t.Fatalf("err = %v, want errors.Is(err, store.ErrDuplicate)", err)
	}
}

func TestCreateUserRejectsDuplicateUsernameWithDifferentID(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	first := store.User{ID: "01JAAA", Username: "alice", Hash: "x", Role: "user"}
	if err := db.CreateUser(ctx, first); err != nil {
		t.Fatal(err)
	}
	second := store.User{ID: "01JBBB", Username: "alice", Hash: "y", Role: "user"}
	if err := db.CreateUser(ctx, second); !errors.Is(err, store.ErrDuplicate) {
		t.Fatalf("err = %v, want ErrDuplicate", err)
	}
}

func TestCreateUserRejectsEmptyIdentity(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	if err := db.CreateUser(ctx, store.User{Username: "alice"}); err == nil {
		t.Fatal("empty ID: want error, got nil")
	}
	if err := db.CreateUser(ctx, store.User{ID: "01J"}); err == nil {
		t.Fatal("empty username: want error, got nil")
	}
}

func TestCreateUserDefaultsRoleToUser(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	if err := db.CreateUser(ctx, store.User{ID: "01J", Username: "alice", Hash: "x"}); err != nil {
		t.Fatal(err)
	}
	got, err := db.UserByName(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if got.Role != "user" {
		t.Fatalf("role = %q, want user", got.Role)
	}
}

func TestUserByNameRoundTrip(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	created := time.Date(2026, 12, 14, 9, 30, 0, 0, time.UTC)
	want := store.User{
		ID:        "01JUSER0000000000000000000",
		Username:  "alice",
		Hash:      "$argon2id$v=19$m=65536,t=3,p=4$c2FsdA$aGFzaA",
		Role:      "admin",
		Disabled:  true,
		CreatedAt: created,
	}
	if err := db.CreateUser(ctx, want); err != nil {
		t.Fatal(err)
	}

	got, err := db.UserByName(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != want.ID || got.Username != want.Username || got.Hash != want.Hash || got.Role != want.Role {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if !got.Disabled {
		t.Fatal("Disabled = false, want true")
	}
	if !got.CreatedAt.Equal(created) {
		t.Fatalf("CreatedAt = %v, want %v", got.CreatedAt, created)
	}
	if got.CreatedAt.Location() != time.UTC {
		t.Fatalf("CreatedAt location = %v, want UTC", got.CreatedAt.Location())
	}
	if !got.LastLoginAt.IsZero() {
		t.Fatalf("LastLoginAt = %v, want zero", got.LastLoginAt)
	}
}

func TestUserByNameNotFound(t *testing.T) {
	db := openTestDB(t)
	_, err := db.UserByName(context.Background(), "nobody")
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("err = %v, want errors.Is(err, sql.ErrNoRows)", err)
	}
}

func TestSetUserDisabled(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	if err := db.CreateUser(ctx, store.User{ID: "01J", Username: "alice", Hash: "x", Role: "user"}); err != nil {
		t.Fatal(err)
	}

	if err := db.SetUserDisabled(ctx, "01J", true); err != nil {
		t.Fatal(err)
	}
	got, err := db.UserByName(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if !got.Disabled {
		t.Fatal("Disabled = false after SetUserDisabled(true)")
	}

	if err := db.SetUserDisabled(ctx, "01J", false); err != nil {
		t.Fatal(err)
	}
	got, err = db.UserByName(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if got.Disabled {
		t.Fatal("Disabled = true after SetUserDisabled(false)")
	}

	if err := db.SetUserDisabled(ctx, "missing", true); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing user: err = %v, want ErrNotFound", err)
	}
}

func TestMigrateIsIdempotentAndVersioned(t *testing.T) {
	db := openTestDB(t)
	for i := 0; i < 2; i++ {
		if err := db.Migrate(); err != nil {
			t.Fatalf("Migrate call %d: %v", i+2, err)
		}
	}

	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 1 {
		t.Fatalf("user_version = %d, want 1", version)
	}

	for _, table := range []string{"users", "sessions", "notes", "audit_log"} {
		var name string
		err := db.QueryRow("SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?", table).Scan(&name)
		if err != nil {
			t.Errorf("table %q: %v", table, err)
		}
	}
}

func TestSchemaHasFullNotesColumns(t *testing.T) {
	db := openTestDB(t)
	want := map[string]string{
		"id":                "TEXT",
		"user_id":           "TEXT",
		"title":             "TEXT",
		"created_at":        "TEXT",
		"updated_at":        "TEXT",
		"revision":          "INTEGER",
		"body_text":         "TEXT",
		"rendered_revision": "INTEGER",
		"render_status":     "TEXT",
		"render_error":      "TEXT",
		"render_started_at": "TEXT",
		"deleted_at":        "TEXT",
		"size_bytes":        "INTEGER",
		"has_mermaid":       "INTEGER",
	}

	rows, err := db.Query("PRAGMA table_info(notes)")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	got := map[string]string{}
	for rows.Next() {
		var (
			cid     int
			name    string
			typ     string
			notNull int
			dflt    sql.NullString
			pk      int
		)
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			t.Fatal(err)
		}
		got[name] = typ
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	for name, typ := range want {
		actual, ok := got[name]
		if !ok {
			t.Errorf("notes is missing column %q", name)
			continue
		}
		if !strings.EqualFold(actual, typ) {
			t.Errorf("notes.%s type = %q, want %q", name, actual, typ)
		}
	}
}

func TestOpenEnablesPragmas(t *testing.T) {
	db := openTestDB(t)

	var journal string
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&journal); err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(journal, "wal") {
		t.Fatalf("journal_mode = %q, want wal", journal)
	}

	var foreignKeys int
	if err := db.QueryRow("PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
		t.Fatal(err)
	}
	if foreignKeys != 1 {
		t.Fatalf("foreign_keys = %d, want 1", foreignKeys)
	}

	var busyTimeout int
	if err := db.QueryRow("PRAGMA busy_timeout").Scan(&busyTimeout); err != nil {
		t.Fatal(err)
	}
	if busyTimeout != 5000 {
		t.Fatalf("busy_timeout = %d, want 5000", busyTimeout)
	}
}

func TestSessionsForeignKeyEnforced(t *testing.T) {
	db := openTestDB(t)
	_, err := db.Exec(context.Background(),
		"INSERT INTO sessions (id, user_id, created_at, expires_at) VALUES (?, ?, ?, ?)",
		"s1", "no-such-user", "2026-12-14T09:00:00Z", "2026-12-21T09:00:00Z")
	if err == nil {
		t.Fatal("inserting a session for an unknown user must fail the foreign key")
	}
}

func TestMigratePersistsAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reopen.db")
	ctx := context.Background()

	first, err := store.Open(path)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	if err := first.Migrate(); err != nil {
		t.Fatalf("first Migrate: %v", err)
	}
	if err := first.CreateUser(ctx, store.User{ID: "01J", Username: "alice", Hash: "x", Role: "user"}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("close first: %v", err)
	}

	second, err := store.Open(path)
	if err != nil {
		t.Fatalf("second Open: %v", err)
	}
	t.Cleanup(func() { second.Close() })
	if err := second.Migrate(); err != nil {
		t.Fatalf("second Migrate (must be a no-op): %v", err)
	}
	var version int
	if err := second.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 1 {
		t.Fatalf("user_version after reopen = %d, want 1", version)
	}
	if _, err := second.UserByName(ctx, "alice"); err != nil {
		t.Fatalf("row did not survive reopen: %v", err)
	}
}

func TestOpenHandlesPathWithSpacesAndReservedChars(t *testing.T) {
	path := filepath.Join(t.TempDir(), "note book ?#.db")
	db, err := store.Open(path)
	if err != nil {
		t.Fatalf("Open(%q): %v", path, err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if err := db.CreateUser(context.Background(), store.User{ID: "01J", Username: "alice", Hash: "x"}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
}

func TestOpenMemoryDatabase(t *testing.T) {
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:): %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	ctx := context.Background()
	if err := db.CreateUser(ctx, store.User{ID: "01J", Username: "alice", Hash: "x"}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if _, err := db.UserByName(ctx, "alice"); err != nil {
		t.Fatalf("UserByName: %v", err)
	}
}

func TestCreateUserInvalidRoleIsNotDuplicate(t *testing.T) {
	db := openTestDB(t)
	err := db.CreateUser(context.Background(), store.User{ID: "01J", Username: "alice", Hash: "x", Role: "root"})
	if err == nil {
		t.Fatal("invalid role: want error, got nil")
	}
	if errors.Is(err, store.ErrDuplicate) {
		t.Fatalf("invalid role reported as duplicate: %v", err)
	}
}

func TestMigrateRejectsNegativeVersion(t *testing.T) {
	db := openTestDB(t)
	if _, err := db.Exec(context.Background(), "PRAGMA user_version = -1"); err != nil {
		t.Fatalf("set user_version: %v", err)
	}
	if err := db.Migrate(); err == nil {
		t.Fatal("Migrate with negative user_version: want error, got nil")
	}
}
