package store_test

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"notebook/internal/store"
	"notebook/internal/testpg"
)

func openTestDB(t *testing.T) *store.DB {
	t.Helper()
	return testpg.Open(t)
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
	if err := db.QueryRow("SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != store.SchemaVersion {
		t.Fatalf("schema version = %d, want %d", version, store.SchemaVersion)
	}

	rows, err := db.Query("SELECT table_name FROM information_schema.tables WHERE table_schema = current_schema() AND table_type = 'BASE TABLE'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	sort.Strings(tables)

	want := []string{"api_tokens", "audit_log", "note_tags", "notes", "schema_migrations", "sessions", "settings", "share_links", "tag_share_links", "tags", "users"}
	if strings.Join(tables, ",") != strings.Join(want, ",") {
		t.Fatalf("tables = %v, want %v", tables, want)
	}
}

func TestMigrateConcurrentOnFreshSchema(t *testing.T) {
	dsn := testpg.DSN(t)
	db, err := store.Open(dsn)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- db.Migrate()
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Migrate: %v", err)
		}
	}

	var version int
	if err := db.QueryRow("SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != store.SchemaVersion {
		t.Fatalf("schema version = %d, want %d", version, store.SchemaVersion)
	}
}

func TestSchemaHasFullNotesColumns(t *testing.T) {
	db := openTestDB(t)

	type column struct {
		typ     string
		notNull bool
		hasDflt bool
	}
	want := map[string]column{
		"id":                {typ: "text", notNull: true},
		"user_id":           {typ: "text", notNull: true},
		"title":             {typ: "text", notNull: true, hasDflt: true},
		"created_at":        {typ: "timestamp with time zone", notNull: true},
		"updated_at":        {typ: "timestamp with time zone", notNull: true},
		"revision":          {typ: "integer", notNull: true, hasDflt: true},
		"body_text":         {typ: "text", notNull: true, hasDflt: true},
		"rendered_revision": {typ: "integer"},
		"render_status":     {typ: "text", notNull: true, hasDflt: true},
		"render_error":      {typ: "text"},
		"render_started_at": {typ: "timestamp with time zone"},
		"deleted_at":        {typ: "timestamp with time zone"},
		"size_bytes":        {typ: "bigint", notNull: true, hasDflt: true},
		"has_mermaid":       {typ: "boolean", notNull: true, hasDflt: true},
	}

	rows, err := db.Query(`
		SELECT column_name, data_type, is_nullable = 'NO', column_default IS NOT NULL
		FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = 'notes'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	got := map[string]column{}
	for rows.Next() {
		var (
			name string
			c    column
		)
		if err := rows.Scan(&name, &c.typ, &c.notNull, &c.hasDflt); err != nil {
			t.Fatal(err)
		}
		got[name] = c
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
		if g.typ != w.typ {
			t.Errorf("notes.%s type = %q, want %q", name, g.typ, w.typ)
		}
		if g.notNull != w.notNull {
			t.Errorf("notes.%s NOT NULL = %v, want %v", name, g.notNull, w.notNull)
		}
		if g.hasDflt != w.hasDflt {
			t.Errorf("notes.%s has default = %v, want %v", name, g.hasDflt, w.hasDflt)
		}
	}

	var checkDefs []string
	crows, err := db.Query(`
		SELECT pg_get_constraintdef(c.oid)
		FROM pg_constraint c
		JOIN pg_class t ON t.oid = c.conrelid
		JOIN pg_namespace n ON n.oid = t.relnamespace
		WHERE c.contype = 'c' AND n.nspname = current_schema() AND t.relname = 'notes'`)
	if err != nil {
		t.Fatal(err)
	}
	defer crows.Close()
	for crows.Next() {
		var def string
		if err := crows.Scan(&def); err != nil {
			t.Fatal(err)
		}
		checkDefs = append(checkDefs, def)
	}
	if err := crows.Err(); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, def := range checkDefs {
		if strings.Contains(def, "render_status") && strings.Contains(def, "'queued'") {
			found = true
		}
	}
	if !found {
		t.Errorf("notes CHECK constraints %v missing render_status enum", checkDefs)
	}
}

func TestSessionsForeignKeyEnforced(t *testing.T) {
	db := openTestDB(t)
	now := time.Now().UTC()
	_, err := db.Exec(context.Background(),
		"INSERT INTO sessions (id, user_id, created_at, expires_at) VALUES ($1, $2, $3, $4)",
		"s1", "no-such-user", now, now.Add(7*24*time.Hour))
	if err == nil {
		t.Fatal("inserting a session for an unknown user must fail the foreign key")
	}
}

func TestMigratePersistsAcrossReopen(t *testing.T) {
	dsn := testpg.DSN(t)
	ctx := context.Background()

	first, err := store.Open(dsn)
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

	second, err := store.Open(dsn)
	if err != nil {
		t.Fatalf("second Open: %v", err)
	}
	t.Cleanup(func() { second.Close() })
	if err := second.Migrate(); err != nil {
		t.Fatalf("second Migrate (must be a no-op): %v", err)
	}
	var version int
	if err := second.QueryRow("SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != store.SchemaVersion {
		t.Fatalf("schema version after reopen = %d, want %d", version, store.SchemaVersion)
	}
	if _, err := second.UserByName(ctx, "alice"); err != nil {
		t.Fatalf("row did not survive reopen: %v", err)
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
	if _, err := db.Exec(context.Background(), "DELETE FROM schema_migrations"); err != nil {
		t.Fatalf("clear schema_migrations: %v", err)
	}
	if _, err := db.Exec(context.Background(), "INSERT INTO schema_migrations (version) VALUES (-1)"); err != nil {
		t.Fatalf("set version: %v", err)
	}
	if err := db.Migrate(); err == nil {
		t.Fatal("Migrate with negative schema version: want error, got nil")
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
	if _, err := db.Exec(context.Background(), "DELETE FROM schema_migrations"); err != nil {
		t.Fatalf("clear schema_migrations: %v", err)
	}
	if _, err := db.Exec(context.Background(), "INSERT INTO schema_migrations (version) VALUES (99)"); err != nil {
		t.Fatalf("set version: %v", err)
	}
	if err := db.Migrate(); err == nil {
		t.Fatal("Migrate with newer schema version: want error, got nil")
	}
}

func TestNoteRoundTripPreservesTimeAndBool(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	if err := db.CreateUser(ctx, store.User{ID: "u1", Username: "alice", Hash: "x"}); err != nil {
		t.Fatal(err)
	}
	created := time.Date(2026, 12, 14, 9, 30, 0, 0, time.UTC)
	updated := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	deleted := time.Date(2026, 12, 16, 11, 0, 0, 0, time.UTC)
	want := store.Note{
		ID: "n1", UserID: "u1", Title: "t", CreatedAt: created, UpdatedAt: updated,
		Revision: 1, BodyText: "body", DeletedAt: &deleted, SizeBytes: 42, HasMermaid: true,
	}
	if err := db.UpsertNote(ctx, want); err != nil {
		t.Fatal(err)
	}
	got, err := db.NoteByID(ctx, "n1")
	if err != nil {
		t.Fatal(err)
	}
	if !got.CreatedAt.Equal(created) || got.CreatedAt.Location() != time.UTC {
		t.Fatalf("CreatedAt = %v, want %v UTC", got.CreatedAt, created)
	}
	if !got.UpdatedAt.Equal(updated) || got.UpdatedAt.Location() != time.UTC {
		t.Fatalf("UpdatedAt = %v, want %v UTC", got.UpdatedAt, updated)
	}
	if got.DeletedAt == nil || !got.DeletedAt.Equal(deleted) || got.DeletedAt.Location() != time.UTC {
		t.Fatalf("DeletedAt = %v, want %v UTC", got.DeletedAt, deleted)
	}
	if !got.HasMermaid {
		t.Fatal("HasMermaid = false, want true")
	}
	if got.SizeBytes != 42 {
		t.Fatalf("SizeBytes = %d, want 42", got.SizeBytes)
	}
}

func TestTagDuplicateAndForeignGet(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	if err := db.CreateUser(ctx, store.User{ID: "u1", Username: "alice", Hash: "x"}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateUser(ctx, store.User{ID: "u2", Username: "bob", Hash: "x"}); err != nil {
		t.Fatal(err)
	}
	tag, err := db.CreateTag(ctx, "u1", "Work")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateTag(ctx, "u1", "work"); !errors.Is(err, store.ErrDuplicate) {
		t.Fatalf("duplicate folded tag err = %v, want ErrDuplicate", err)
	}
	if _, err := db.GetTag(ctx, "u2", tag.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("foreign GetTag err = %v, want ErrNotFound", err)
	}
}

func TestNoteTagsForeignKeys(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	if err := db.CreateUser(ctx, store.User{ID: "u1", Username: "alice", Hash: "x"}); err != nil {
		t.Fatal(err)
	}
	work, err := db.CreateTag(ctx, "u1", "work")
	if err != nil {
		t.Fatal(err)
	}
	life, err := db.CreateTag(ctx, "u1", "life")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	note := store.Note{
		ID: "n1", UserID: "u1", Title: "t", CreatedAt: now, UpdatedAt: now,
		Revision: 1, BodyText: "b",
	}
	if err := db.UpsertNoteWithTags(ctx, note, []string{work.ID, life.ID}); err != nil {
		t.Fatal(err)
	}
	share, err := db.CreateTagShare(ctx, "u1", work.ID, "hash-work", now, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = share

	if _, err := db.Exec(ctx, "DELETE FROM notes WHERE id = $1", "n1"); err == nil {
		t.Fatal("deleting a note with note_tags links must fail the foreign key")
	}

	if _, err := db.Exec(ctx, "DELETE FROM tags WHERE id = $1", work.ID); err != nil {
		t.Fatalf("delete tag: %v", err)
	}
	var tagShares, links int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM tag_share_links WHERE tag_id = $1", work.ID).Scan(&tagShares); err != nil {
		t.Fatal(err)
	}
	if tagShares != 0 {
		t.Fatalf("tag_share_links after tag delete = %d, want 0", tagShares)
	}
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM note_tags WHERE note_id = $1", "n1").Scan(&links); err != nil {
		t.Fatal(err)
	}
	if links != 1 {
		t.Fatalf("note_tags after tag delete = %d, want 1", links)
	}

	if _, err := db.Exec(ctx, "DELETE FROM note_tags WHERE note_id = $1", "n1"); err != nil {
		t.Fatalf("delete links: %v", err)
	}
	if _, err := db.Exec(ctx, "DELETE FROM notes WHERE id = $1", "n1"); err != nil {
		t.Fatalf("delete note after clearing links: %v", err)
	}
}
