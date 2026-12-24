package store_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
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
	if version != 7 {
		t.Fatalf("user_version = %d, want 7", version)
	}

	for _, table := range []string{"users", "sessions", "notes", "audit_log", "api_tokens", "share_links", "tags", "note_tags", "settings"} {
		var name string
		err := db.QueryRow("SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?", table).Scan(&name)
		if err != nil {
			t.Errorf("table %q: %v", table, err)
		}
	}
}

func TestSchemaHasFullNotesColumns(t *testing.T) {
	db := openTestDB(t)

	type column struct {
		typ     string
		notNull bool
		dflt    string
		hasDflt bool
	}
	want := map[string]column{
		"id":                {typ: "TEXT"},
		"user_id":           {typ: "TEXT", notNull: true},
		"title":             {typ: "TEXT", notNull: true, dflt: "''", hasDflt: true},
		"created_at":        {typ: "TEXT", notNull: true},
		"updated_at":        {typ: "TEXT", notNull: true},
		"revision":          {typ: "INTEGER", notNull: true, dflt: "0", hasDflt: true},
		"body_text":         {typ: "TEXT", notNull: true, dflt: "''", hasDflt: true},
		"rendered_revision": {typ: "INTEGER"},
		"render_status":     {typ: "TEXT", notNull: true, dflt: "'queued'", hasDflt: true},
		"render_error":      {typ: "TEXT"},
		"render_started_at": {typ: "TEXT"},
		"deleted_at":        {typ: "TEXT"},
		"size_bytes":        {typ: "INTEGER", notNull: true, dflt: "0", hasDflt: true},
		"has_mermaid":       {typ: "INTEGER", notNull: true, dflt: "0", hasDflt: true},
	}

	rows, err := db.Query("PRAGMA table_info(notes)")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	got := map[string]column{}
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
		got[name] = column{typ: typ, notNull: notNull != 0, dflt: dflt.String, hasDflt: dflt.Valid}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Errorf("notes has %d columns, want %d", len(got), len(want))
	}

	for name, w := range want {
		g, ok := got[name]
		if !ok {
			t.Errorf("notes is missing column %q", name)
			continue
		}
		if !strings.EqualFold(g.typ, w.typ) {
			t.Errorf("notes.%s type = %q, want %q", name, g.typ, w.typ)
		}
		if g.notNull != w.notNull {
			t.Errorf("notes.%s NOT NULL = %v, want %v", name, g.notNull, w.notNull)
		}
		if g.hasDflt != w.hasDflt {
			t.Errorf("notes.%s has default %q, want default=%v", name, g.dflt, w.hasDflt)
		} else if w.hasDflt && g.dflt != w.dflt {
			t.Errorf("notes.%s default = %q, want %q", name, g.dflt, w.dflt)
		}
	}

	var ddl string
	if err := db.QueryRow("SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'notes'").Scan(&ddl); err != nil {
		t.Fatal(err)
	}
	for _, check := range []string{
		"CHECK (render_status IN ('queued', 'rendering', 'ready', 'failed'))",
		"CHECK (has_mermaid IN (0, 1))",
	} {
		if !strings.Contains(ddl, check) {
			t.Errorf("notes DDL is missing %q", check)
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
	if version != 7 {
		t.Fatalf("user_version after reopen = %d, want 7", version)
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

func TestOpenRelativePath(t *testing.T) {
	dir := t.TempDir()
	oldwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("Chdir: %v", err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(oldwd); err != nil {
			t.Errorf("restore cwd: %v", err)
		}
	})
	if err := os.Mkdir("data", 0o755); err != nil {
		t.Fatalf("Mkdir data: %v", err)
	}

	db, err := store.Open("data/notebook.db")
	if err != nil {
		t.Fatalf("Open relative path: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if _, err := os.Stat("data/notebook.db"); err != nil {
		t.Fatalf("database file not created next to cwd: %v", err)
	}
	if err := db.CreateUser(context.Background(), store.User{ID: "01J", Username: "alice", Hash: "x"}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
}

func TestCreateUserDefaultsCreatedAt(t *testing.T) {
	db := openTestDB(t)
	before := time.Now().UTC().Truncate(time.Second)
	if err := db.CreateUser(context.Background(), store.User{ID: "01J", Username: "alice", Hash: "x"}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	after := time.Now().UTC()

	got, err := db.UserByName(context.Background(), "alice")
	if err != nil {
		t.Fatalf("UserByName: %v", err)
	}
	if got.CreatedAt.IsZero() {
		t.Fatal("CreatedAt = zero, want current time")
	}
	if got.CreatedAt.Location() != time.UTC {
		t.Fatalf("CreatedAt location = %v, want UTC", got.CreatedAt.Location())
	}
	if got.CreatedAt.Before(before) || got.CreatedAt.After(after) {
		t.Fatalf("CreatedAt = %v, want between %v and %v", got.CreatedAt, before, after)
	}
}

func TestUserByNameLastLoginRoundTrip(t *testing.T) {
	db := openTestDB(t)
	created := time.Date(2026, 12, 14, 9, 30, 0, 0, time.UTC)
	login := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	want := store.User{ID: "01J", Username: "alice", Hash: "x", Role: "user", CreatedAt: created, LastLoginAt: login}
	if err := db.CreateUser(context.Background(), want); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	got, err := db.UserByName(context.Background(), "alice")
	if err != nil {
		t.Fatalf("UserByName: %v", err)
	}
	if !got.LastLoginAt.Equal(login) {
		t.Fatalf("LastLoginAt = %v, want %v", got.LastLoginAt, login)
	}
	if got.LastLoginAt.Location() != time.UTC {
		t.Fatalf("LastLoginAt location = %v, want UTC", got.LastLoginAt.Location())
	}
}

func TestMigrateRejectsNewerVersion(t *testing.T) {
	db := openTestDB(t)
	if _, err := db.Exec(context.Background(), "PRAGMA user_version = 99"); err != nil {
		t.Fatalf("set user_version: %v", err)
	}
	if err := db.Migrate(); err == nil {
		t.Fatal("Migrate with newer user_version: want error, got nil")
	}
}
