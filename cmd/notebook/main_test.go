package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"notebook/internal/auth"
	"notebook/internal/config"
	"notebook/internal/datalock"
	"notebook/internal/httpapi"
	"notebook/internal/note"
	"notebook/internal/store"
	"notebook/internal/testpg"
)

// TestUserAddGeneratedPasswordLogsIn is required test (g): the password printed
// by `user add` must be the credential the HTTP login accepts.
func TestUserAddGeneratedPasswordLogsIn(t *testing.T) {
	dir := t.TempDir()
	dsn := testpg.DSN(t)
	var stdout, stderr bytes.Buffer
	if code := run([]string{"user", "add", "-data", dir, "-db", dsn, "-username", "alice", "-admin"}, &stdout, &stderr); code != 0 {
		t.Fatalf("user add exit %d, stderr %s", code, stderr.String())
	}
	pw := strings.TrimSpace(stdout.String())
	if len(pw) != 20 {
		t.Fatalf("stdout password length = %d (%q), want 20", len(pw), pw)
	}
	if strings.Contains(stderr.String(), pw) {
		t.Fatal("password printed to stderr")
	}

	db, err := openStore(config.Config{DataDir: dir, DatabaseURL: dsn})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer db.Close()
	u, err := db.UserByName(context.Background(), "alice")
	if err != nil {
		t.Fatalf("UserByName: %v", err)
	}
	if u.Role != store.RoleAdmin {
		t.Fatalf("role = %q, want admin", u.Role)
	}
	if !auth.VerifyPassword(u.Hash, pw) {
		t.Fatal("printed password does not verify against the stored hash")
	}

	ts := httptest.NewServer(httpapi.New(config.Config{DataDir: dir}, httpapi.Deps{DB: db.DB}))
	defer ts.Close()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookie jar: %v", err)
	}
	client := &http.Client{Jar: jar}
	creds, _ := json.Marshal(map[string]string{"username": "alice", "password": pw})
	resp, err := client.Post(ts.URL+"/api/login", "application/json", bytes.NewReader(creds))
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("login status = %d, want 204", resp.StatusCode)
	}
	if len(resp.Cookies()) == 0 {
		t.Fatal("login set no session cookie")
	}
	me, err := client.Get(ts.URL + "/api/me")
	if err != nil {
		t.Fatalf("me: %v", err)
	}
	defer me.Body.Close()
	if me.StatusCode != http.StatusOK {
		t.Fatalf("me status = %d, want 200", me.StatusCode)
	}
	var who struct {
		Username string `json:"username"`
		Role     string `json:"role"`
	}
	if err := json.NewDecoder(me.Body).Decode(&who); err != nil {
		t.Fatalf("decode me: %v", err)
	}
	if who.Username != "alice" || who.Role != store.RoleAdmin {
		t.Fatalf("me = %+v, want alice/admin", who)
	}

	bad, _ := json.Marshal(map[string]string{"username": "alice", "password": "wrong-password"})
	badResp, err := http.Post(ts.URL+"/api/login", "application/json", bytes.NewReader(bad))
	if err != nil {
		t.Fatalf("bad login: %v", err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong password status = %d, want 401", badResp.StatusCode)
	}
}

func TestUserAddExplicitPasswordIsNotPrinted(t *testing.T) {
	dir := t.TempDir()
	dsn := testpg.DSN(t)
	var stdout, stderr bytes.Buffer
	if code := run([]string{"user", "add", "-data", dir, "-db", dsn, "-username", "bob", "-password", "hunter2-long"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d, stderr %s", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "" {
		t.Fatalf("stdout = %q, want empty when -password is given", stdout.String())
	}
	db, err := openStore(config.Config{DataDir: dir, DatabaseURL: dsn})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer db.Close()
	u, err := db.UserByName(context.Background(), "bob")
	if err != nil {
		t.Fatalf("UserByName: %v", err)
	}
	if !auth.VerifyPassword(u.Hash, "hunter2-long") {
		t.Fatal("explicit password does not verify")
	}
	// Release the data-directory lock before invoking the CLI again: even in one
	// process a second open of the same directory is a separate lock holder.
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	if code := run([]string{"user", "add", "-data", dir, "-db", dsn, "-username", "bob"}, &stdout, &stderr); code != 1 {
		t.Fatalf("duplicate user add exit = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "already exists") {
		t.Fatalf("duplicate user add stderr = %q", stderr.String())
	}
}

func TestUserDisableRefusesLastAdmin(t *testing.T) {
	dir := t.TempDir()
	dsn := testpg.DSN(t)
	var stdout, stderr bytes.Buffer
	if code := run([]string{"user", "add", "-data", dir, "-db", dsn, "-username", "alice", "-admin", "-password", "alice-pass"}, &stdout, &stderr); code != 0 {
		t.Fatalf("add alice exit %d: %s", code, stderr.String())
	}
	if code := run([]string{"user", "disable", "-data", dir, "-db", dsn, "-username", "alice"}, &stdout, &stderr); code != 1 {
		t.Fatalf("disable last admin exit = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "last enabled admin") {
		t.Fatalf("stderr = %q, want the last-admin refusal", stderr.String())
	}
	if code := run([]string{"user", "add", "-data", dir, "-db", dsn, "-username", "bob", "-admin", "-password", "bob-pass"}, &stdout, &stderr); code != 0 {
		t.Fatalf("add bob exit %d: %s", code, stderr.String())
	}
	if code := run([]string{"user", "disable", "-data", dir, "-db", dsn, "-username", "alice"}, &stdout, &stderr); code != 0 {
		t.Fatalf("disable with two admins exit = %d, stderr %s", code, stderr.String())
	}
}

func TestUnknownCommandIsUsageError(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"bogus"}, &stdout, &stderr); code != 2 {
		t.Fatalf("exit = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "unknown command") {
		t.Fatalf("stderr = %q", stderr.String())
	}
}

func TestReindexCommandBuildsIndex(t *testing.T) {
	dir := t.TempDir()
	dsn := testpg.DSN(t)
	doc := note.Doc{Front: note.Front{
		ID: note.NewID(), Title: "标题", Owner: "u-test", Revision: 1,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}, Body: "# 标题\n\n**正文**\n"}
	writeNoteFile(t, dir, "u-test", doc)

	var stdout, stderr bytes.Buffer
	if code := run([]string{"reindex", "-data", dir, "-db", dsn}, &stdout, &stderr); code != 0 {
		t.Fatalf("reindex exit %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "inserted=1") {
		t.Fatalf("stdout = %q, want inserted=1", stdout.String())
	}
	db, err := openStore(config.Config{DataDir: dir, DatabaseURL: dsn})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	row, err := db.NoteByID(context.Background(), doc.Front.ID)
	if err != nil {
		t.Fatalf("NoteByID: %v", err)
	}
	if strings.Contains(row.BodyText, "**") {
		t.Fatalf("body_text = %q, want plain text", row.BodyText)
	}
	// The CLI takes the data-directory lock, so release ours before the rerun.
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	stdout.Reset()
	if code := run([]string{"reindex", "-data", dir, "-db", dsn}, &stdout, &stderr); code != 0 {
		t.Fatalf("second reindex exit %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "inserted=0 updated=0") {
		t.Fatalf("second run stdout = %q, want no changes", stdout.String())
	}
}

func TestReindexCommandKeepsTaggedRows(t *testing.T) {
	dir := t.TempDir()
	dsn := testpg.DSN(t)
	doc := note.Doc{Front: note.Front{
		ID: note.NewID(), Title: "tagged", Owner: "u-test", Revision: 1,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}, Body: "body"}
	writeNoteFile(t, dir, "u-test", doc)

	var stdout, stderr bytes.Buffer
	if code := run([]string{"reindex", "-data", dir, "-db", dsn}, &stdout, &stderr); code != 0 {
		t.Fatalf("initial reindex exit %d: %s", code, stderr.String())
	}

	ctx := context.Background()
	db, err := openStore(config.Config{DataDir: dir, DatabaseURL: dsn})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := db.CreateUser(ctx, store.User{ID: "u-test", Username: "testuser", Hash: "x", Role: store.RoleUser}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	tag, err := db.CreateTag(ctx, "u-test", "Keep")
	if err != nil {
		t.Fatalf("CreateTag: %v", err)
	}
	if err := db.ReplaceNoteTags(ctx, "u-test", doc.Front.ID, []string{tag.ID}); err != nil {
		t.Fatalf("ReplaceNoteTags: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	// The source file disappears; the linked row must survive reindex.
	if err := os.RemoveAll(filepath.Join(dir, "notes", "u-test", doc.Front.ID)); err != nil {
		t.Fatalf("remove note dir: %v", err)
	}

	for _, args := range [][]string{
		{"reindex", "-data", dir, "-db", dsn, "-dry-run"},
		{"reindex", "-data", dir, "-db", dsn},
	} {
		stdout.Reset()
		stderr.Reset()
		if code := run(args, &stdout, &stderr); code != 0 {
			t.Fatalf("%v exit %d: %s", args, code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "kept-tagged=1") || !strings.Contains(stdout.String(), "deleted=0") {
			t.Fatalf("%v stdout = %q, want kept-tagged=1 and deleted=0", args, stdout.String())
		}
	}

	db, err = openStore(config.Config{DataDir: dir, DatabaseURL: dsn})
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer db.Close()
	row, err := db.NoteByID(ctx, doc.Front.ID)
	if err != nil {
		t.Fatalf("NoteByID after reindex: %v", err)
	}
	if len(row.TagIDs) != 1 || row.TagIDs[0] != tag.ID {
		t.Fatalf("kept row tags = %v, want [%s]", row.TagIDs, tag.ID)
	}
}

func TestRenderCommandsQueue(t *testing.T) {
	dir := t.TempDir()
	dsn := testpg.DSN(t)
	db, err := openStore(config.Config{DataDir: dir, DatabaseURL: dsn})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	now := time.Now().UTC()
	if err := db.UpsertNote(context.Background(), store.Note{
		ID: note.NewID(), UserID: "u-test", Title: "n", CreatedAt: now, UpdatedAt: now,
		Revision: 1, BodyText: "body",
	}); err != nil {
		t.Fatalf("UpsertNote: %v", err)
	}
	db.Close()

	var stdout, stderr bytes.Buffer
	if code := run([]string{"render", "-data", dir, "-db", dsn}, &stdout, &stderr); code != 2 {
		t.Fatalf("render without flags exit = %d, want 2", code)
	}
	if code := run([]string{"render", "-data", dir, "-db", dsn, "-stale"}, &stdout, &stderr); code != 0 {
		t.Fatalf("render -stale exit %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "queued=1") {
		t.Fatalf("stdout = %q, want queued=1", stdout.String())
	}
}

func TestBackupAndRestoreCommands(t *testing.T) {
	dir := t.TempDir()
	dsn := testpg.DSN(t)
	doc := note.Doc{Front: note.Front{
		ID: note.NewID(), Title: "备份", Owner: "u-test", Revision: 2,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}, Body: "正文\n"}
	writeNoteFile(t, dir, "u-test", doc)

	var stdout, stderr bytes.Buffer
	if code := run([]string{"reindex", "-data", dir, "-db", dsn}, &stdout, &stderr); code != 0 {
		t.Fatalf("reindex exit %d: %s", code, stderr.String())
	}
	stdout.Reset()
	if code := run([]string{"backup", "-data", dir, "-db", dsn}, &stdout, &stderr); code != 0 {
		t.Fatalf("backup exit %d: %s", code, stderr.String())
	}
	snap := strings.Fields(stdout.String())[0]
	if _, err := os.Stat(filepath.Join(snap, "notebook.dump")); err != nil {
		t.Fatalf("snapshot dump: %v", err)
	}

	fresh := t.TempDir()
	stdout.Reset()
	if code := run([]string{"restore", "-data", fresh, "-db", dsn, snap}, &stdout, &stderr); code != 0 {
		t.Fatalf("restore exit %d: %s", code, stderr.String())
	}
	notePath := filepath.Join(fresh, "notes", "u-test", doc.Front.ID, "note.md")
	if _, err := os.Stat(notePath); err != nil {
		t.Fatalf("restored note.md: %v", err)
	}
	restored, err := note.Read(notePath)
	if err != nil {
		t.Fatalf("read restored note: %v", err)
	}
	if restored.Front.ID != doc.Front.ID || restored.Front.Revision != 2 {
		t.Fatalf("restored front = %+v", restored.Front)
	}
	rdb, err := openStore(config.Config{DataDir: fresh, DatabaseURL: dsn})
	if err != nil {
		t.Fatalf("open restored store: %v", err)
	}
	defer rdb.Close()
	if _, err := rdb.NoteByID(context.Background(), doc.Front.ID); err != nil {
		t.Fatalf("restored row: %v", err)
	}

	if code := run([]string{"restore"}, &stdout, &stderr); code != 2 {
		t.Fatalf("restore without path exit = %d, want 2", code)
	}
}

func writeNoteFile(t *testing.T, dataDir, userID string, doc note.Doc) {
	t.Helper()
	dir, err := note.NoteDir(dataDir, userID, doc.Front.ID)
	if err != nil {
		t.Fatalf("NoteDir: %v", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if _, err := note.WriteAtomic(filepath.Join(dir, "note.md"), doc); err != nil {
		t.Fatalf("write note: %v", err)
	}
}

// TestSecondProcessLockIsRefused is review item 2 at the CLI level: while a
// serve process holds the data directory, every verb that opens the store must
// fail fast with a clear message and leave the database untouched instead of
// stealing the in-flight render or the store.
func TestSecondProcessLockIsRefused(t *testing.T) {
	dir := t.TempDir()
	dsn := testpg.DSN(t)
	now := time.Now().UTC()
	doc := note.Doc{Front: note.Front{
		ID: note.NewID(), Title: "锁定", Owner: "u-test", Revision: 1,
		CreatedAt: now, UpdatedAt: now,
	}, Body: "正文\n"}
	writeNoteFile(t, dir, "u-test", doc)

	var stdout, stderr bytes.Buffer
	if code := run([]string{"reindex", "-data", dir, "-db", dsn}, &stdout, &stderr); code != 0 {
		t.Fatalf("reindex exit %d: %s", code, stderr.String())
	}

	// Stand in for the running server: take the exclusive data-directory lock.
	held, err := datalock.Acquire(dir)
	if err != nil {
		t.Fatalf("hold lock: %v", err)
	}
	defer held.Close()

	// An in-flight render is exactly the state a second process used to steal
	// by resetting it on startup.
	raw, err := store.Open(dsn)
	if err != nil {
		t.Fatalf("raw open: %v", err)
	}
	if _, err := raw.Exec(context.Background(),
		"UPDATE notes SET render_status = 'rendering', rendered_revision = NULL WHERE id = $1",
		doc.Front.ID); err != nil {
		t.Fatalf("mark rendering: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("raw close: %v", err)
	}

	for _, args := range [][]string{
		{"reindex", "-data", dir, "-db", dsn},
		{"render", "-data", dir, "-db", dsn, "-stale"},
		{"user", "list", "-data", dir, "-db", dsn},
		{"backup", "-data", dir, "-db", dsn},
		{"purge", "-data", dir, "-db", dsn},
	} {
		stdout.Reset()
		stderr.Reset()
		if code := run(args, &stdout, &stderr); code != 1 {
			t.Fatalf("%v exit = %d, want 1 (stderr %q)", args, code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "another notebook process holds") {
			t.Fatalf("%v stderr = %q, want the data-directory lock message", args, stderr.String())
		}
		if stdout.Len() != 0 {
			t.Fatalf("%v wrote to stdout while refused: %q", args, stdout.String())
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "backups")); !os.IsNotExist(err) {
		t.Fatalf("backup ran on a locked data directory (stat error %v)", err)
	}

	// The refused verbs did not reset the interrupted render.
	raw, err = store.Open(dsn)
	if err != nil {
		t.Fatalf("raw reopen: %v", err)
	}
	defer raw.Close()
	var status string
	if err := raw.QueryRow("SELECT render_status FROM notes WHERE id = $1", doc.Front.ID).Scan(&status); err != nil {
		t.Fatalf("read render_status: %v", err)
	}
	if status != "rendering" {
		t.Fatalf("render_status = %q, want the in-flight rendering row untouched", status)
	}

	// Once the holder exits the same verb works again.
	if err := held.Close(); err != nil {
		t.Fatalf("release lock: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"reindex", "-data", dir, "-db", dsn}, &stdout, &stderr); code != 0 {
		t.Fatalf("reindex after release exit %d: %s", code, stderr.String())
	}
}

// TestReindexDryRunCreatesNothing is review item 5: a dry run must be read-only,
// including on a data directory that has no store yet.
func TestReindexDryRunCreatesNothing(t *testing.T) {
	dir := t.TempDir()
	dsn := testpg.DSN(t)
	// Dry-run never migrates, so the schema must already be current.
	db, err := store.Open(dsn)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if err := db.Migrate(); err != nil {
		db.Close()
		t.Fatalf("store.Migrate: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"reindex", "-data", dir, "-db", dsn, "-dry-run"}, &stdout, &stderr); code != 0 {
		t.Fatalf("dry-run exit %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "dry-run ") {
		t.Fatalf("stdout = %q, want the dry-run prefix", stdout.String())
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	if len(entries) != 0 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("dry run created %v, want an untouched directory", names)
	}

	// A note tree without a store is still scanned, without creating one.
	now := time.Now().UTC()
	doc := note.Doc{Front: note.Front{
		ID: note.NewID(), Title: "试运行", Owner: "u-test", Revision: 1,
		CreatedAt: now, UpdatedAt: now,
	}, Body: "正文\n"}
	writeNoteFile(t, dir, "u-test", doc)
	stdout.Reset()
	if code := run([]string{"reindex", "-data", dir, "-db", dsn, "-dry-run"}, &stdout, &stderr); code != 0 {
		t.Fatalf("dry-run over a tree exit %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "inserted=1") {
		t.Fatalf("stdout = %q, want the tree scan to count the note", stdout.String())
	}
	entries, err = os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != "notes" {
		t.Fatalf("dry run changed the data directory: %v", entries)
	}
}

// TestRestoreAcceptsForceBeforeAndAfterSnapshot is review item 6: Go's flag
// package stops at the first positional, so 'restore <snapshot> -force' used to
// silently ignore -force. Both orders must work and agree with the help text.
func TestRestoreAcceptsForceBeforeAndAfterSnapshot(t *testing.T) {
	src := t.TempDir()
	dsn := testpg.DSN(t)
	now := time.Now().UTC()
	doc := note.Doc{Front: note.Front{
		ID: note.NewID(), Title: "恢复", Owner: "u-test", Revision: 1,
		CreatedAt: now, UpdatedAt: now,
	}, Body: "正文\n"}
	writeNoteFile(t, src, "u-test", doc)

	var stdout, stderr bytes.Buffer
	if code := run([]string{"reindex", "-data", src, "-db", dsn}, &stdout, &stderr); code != 0 {
		t.Fatalf("reindex exit %d: %s", code, stderr.String())
	}
	stdout.Reset()
	if code := run([]string{"backup", "-data", src, "-db", dsn}, &stdout, &stderr); code != 0 {
		t.Fatalf("backup exit %d: %s", code, stderr.String())
	}
	snap := strings.Fields(stdout.String())[0]

	orders := []struct {
		name string
		args func(target string) []string
	}{
		{"flags-first", func(target string) []string {
			return []string{"restore", "-force", "-data", target, "-db", dsn, snap}
		}},
		{"flags-after-snapshot", func(target string) []string {
			return []string{"restore", "-data", target, "-db", dsn, snap, "-force"}
		}},
	}
	for _, o := range orders {
		t.Run(o.name, func(t *testing.T) {
			target := t.TempDir()
			if err := os.WriteFile(filepath.Join(target, "keep.txt"), []byte("keep"), 0o600); err != nil {
				t.Fatal(err)
			}
			stdout.Reset()
			stderr.Reset()
			if code := run([]string{"restore", "-data", target, "-db", dsn, snap}, &stdout, &stderr); code != 1 {
				t.Fatalf("restore without -force exit = %d, want 1 (stderr %q)", code, stderr.String())
			}
			if !strings.Contains(stderr.String(), "not empty") {
				t.Fatalf("stderr = %q, want the not-empty refusal", stderr.String())
			}
			if strings.HasPrefix(stderr.String(), "notebook: restore: restore:") {
				t.Fatalf("doubled restore prefix: %q", stderr.String())
			}

			stdout.Reset()
			stderr.Reset()
			if code := run(o.args(target), &stdout, &stderr); code != 0 {
				t.Fatalf("restore with -force exit = %d: %s", code, stderr.String())
			}
			if _, err := os.Stat(filepath.Join(target, "notes")); err != nil {
				t.Fatalf("restored notes: %v", err)
			}
			if _, err := os.Stat(filepath.Join(target, "keep.txt")); !os.IsNotExist(err) {
				t.Fatalf("-force left the old content in place (stat error %v)", err)
			}
			if !strings.Contains(stdout.String(), "restored ") {
				t.Fatalf("stdout = %q, want the restored line", stdout.String())
			}
		})
	}
}
