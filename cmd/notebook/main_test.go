package main

import (
	"bytes"
	"context"
	"database/sql"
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
	"notebook/internal/backup"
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

// writePendingDBReadyRestore builds the directory state left by a restore
// that crashed after the database commit but before the swap: the old tree is
// already at the backup path, the data directory is missing, the stage holds
// the restored tree, and the journal is db_ready.
func writePendingDBReadyRestore(t *testing.T, parent string) (dataDir, backupDir, stageDir, noteRel string) {
	t.Helper()
	dataDir = filepath.Join(parent, "data")
	backupDir = filepath.Join(parent, "data.bak-20260101T000000Z")
	stageDir = filepath.Join(parent, ".notebook-restore-manual")
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backupDir, "old.txt"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	doc := note.Doc{Front: note.Front{
		ID: note.NewID(), Title: "恢复", Owner: "u-test", Revision: 1,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}, Body: "body\n"}
	writeNoteFile(t, stageDir, "u-test", doc)
	noteRel = filepath.Join("notes", "u-test", doc.Front.ID, "note.md")
	// The journal is validated on recovery: the snapshot must be a real
	// directory next to the data dir.
	if err := os.MkdirAll(filepath.Join(parent, "snapshot"), 0o700); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(backup.RestoreLog{
		Phase:     backup.RestorePhaseDBReady,
		DataDir:   dataDir,
		Snapshot:  filepath.Join(parent, "snapshot"),
		StageDir:  stageDir,
		BackupDir: backupDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dataDir+".restore.json", b, 0o600); err != nil {
		t.Fatal(err)
	}
	return dataDir, backupDir, stageDir, noteRel
}

func assertPendingRestoreCompleted(t *testing.T, dataDir, backupDir, noteRel string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(dataDir, noteRel)); err != nil {
		t.Fatalf("pending restore not completed: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(backupDir, "old.txt")); err != nil || string(b) != "old" {
		t.Fatalf("old tree not preserved: %q, %v", b, err)
	}
	if _, err := os.Stat(dataDir + ".restore.json"); !os.IsNotExist(err) {
		t.Fatalf("restore log still present: %v", err)
	}
}

// TestBackupCommandCompletesPendingRestore is the CLI-level check that a
// command touching the data directory finishes an interrupted restore before
// using it: backup recovers the swap, then snapshots the recovered tree.
func TestBackupCommandCompletesPendingRestore(t *testing.T) {
	dsn := testpg.DSN(t)
	parent := t.TempDir()
	dataDir, backupDir, _, noteRel := writePendingDBReadyRestore(t, parent)

	var stdout, stderr bytes.Buffer
	if code := run([]string{"backup", "-data", dataDir, "-db", dsn}, &stdout, &stderr); code != 0 {
		t.Fatalf("backup exit %d: %s", code, stderr.String())
	}
	if _, err := os.Stat(filepath.Join(dataDir, noteRel)); err != nil {
		t.Fatalf("pending restore not completed before backup: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(backupDir, "old.txt")); err != nil || string(b) != "old" {
		t.Fatalf("old tree not preserved: %q, %v", b, err)
	}
	if _, err := os.Stat(dataDir + ".restore.json"); !os.IsNotExist(err) {
		t.Fatalf("restore log still present: %v", err)
	}
	snap := strings.Fields(stdout.String())[0]
	if _, err := os.Stat(filepath.Join(snap, "notebook.dump")); err != nil {
		t.Fatalf("backup snapshot after recovery: %v", err)
	}
}

// TestOpenStoreRecoversPendingRestore covers the openStore path shared by the
// user, render, and reindex verbs.
func TestOpenStoreRecoversPendingRestore(t *testing.T) {
	dsn := testpg.DSN(t)
	parent := t.TempDir()
	dataDir, backupDir, _, noteRel := writePendingDBReadyRestore(t, parent)

	var stdout, stderr bytes.Buffer
	if code := run([]string{"user", "list", "-data", dataDir, "-db", dsn}, &stdout, &stderr); code != 0 {
		t.Fatalf("user list exit %d: %s", code, stderr.String())
	}
	if _, err := os.Stat(filepath.Join(dataDir, noteRel)); err != nil {
		t.Fatalf("pending restore not completed by openStore: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(backupDir, "old.txt")); err != nil || string(b) != "old" {
		t.Fatalf("old tree not preserved: %q, %v", b, err)
	}
	if _, err := os.Stat(dataDir + ".restore.json"); !os.IsNotExist(err) {
		t.Fatalf("restore log still present: %v", err)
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
		{"migrate-sqlite", "-data", dir, "-db", dsn},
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

// TestMigrateSQLiteCommand covers the CLI wiring: usage text, the required
// database URL, the end-to-end run, and the lock is released afterwards.
func TestMigrateSQLiteCommand(t *testing.T) {
	t.Setenv("NOTEBOOK_DATABASE_URL", "")

	var stdout, stderr bytes.Buffer
	if code := run([]string{"help"}, &stdout, &stderr); code != 0 {
		t.Fatalf("help exit %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "notebook migrate-sqlite [-data DIR] -db DSN") {
		t.Fatalf("usage is missing migrate-sqlite: %s", stdout.String())
	}
	if strings.Contains(stdout.String(), "migrate-sqlite -old") {
		t.Fatalf("usage still advertises the retired -old flag: %s", stdout.String())
	}

	dir := t.TempDir()
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"migrate-sqlite", "-data", dir}, &stdout, &stderr); code != 1 {
		t.Fatalf("migrate-sqlite without -db exit = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "database URL required") {
		t.Fatalf("migrate-sqlite without -db stderr = %q, want the database URL error", stderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("migrate-sqlite without -db wrote to stdout: %q", stdout.String())
	}

	dsn := testpg.DSN(t)
	userID := "u-cmd"
	noteID := note.NewID()
	tagID := note.NewID()
	now := time.Now().UTC().Truncate(time.Second)
	body := "cmd body\n"

	db, err := sql.Open("sqlite", filepath.Join(dir, "notebook.db"))
	if err != nil {
		t.Fatalf("open fixture sqlite: %v", err)
	}
	schema, err := os.ReadFile(filepath.Join("..", "..", "internal", "migrate", "testdata", "schema_v7.sql"))
	if err != nil {
		db.Close()
		t.Fatalf("read schema fixture: %v", err)
	}
	if _, err := db.Exec(string(schema)); err != nil {
		db.Close()
		t.Fatalf("create fixture schema: %v", err)
	}
	createdAt := now.Format(time.RFC3339Nano)
	if _, err := db.Exec(`INSERT INTO users (id, username, pass_hash, role, disabled, created_at, last_login_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		userID, "cmd", "hash", "user", 0, createdAt, nil); err != nil {
		db.Close()
		t.Fatalf("seed user: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO notes (id, user_id, title, created_at, updated_at, revision, body_text, rendered_revision, render_status, render_error, render_started_at, deleted_at, size_bytes, has_mermaid) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		noteID, userID, "Cmd", createdAt, createdAt, 2, body, nil, "queued", nil, nil, nil, len(body), 0); err != nil {
		db.Close()
		t.Fatalf("seed note: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO tags (id, user_id, name, name_key) VALUES (?, ?, ?, ?)`,
		tagID, userID, "CmdTag", "cmdtag"); err != nil {
		db.Close()
		t.Fatalf("seed tag: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO note_tags (user_id, note_id, tag_id) VALUES (?, ?, ?)`,
		userID, noteID, tagID); err != nil {
		db.Close()
		t.Fatalf("seed note_tags: %v", err)
	}
	if _, err := db.Exec("PRAGMA user_version = 7"); err != nil {
		db.Close()
		t.Fatalf("set fixture user_version: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close fixture sqlite: %v", err)
	}

	doc := note.Doc{
		Front: note.Front{
			ID: noteID, Title: "Cmd", Owner: userID,
			CreatedAt: now, UpdatedAt: now, Revision: 2,
		},
		Body: body,
	}
	content, err := note.Encode(doc)
	if err != nil {
		t.Fatalf("encode note: %v", err)
	}
	s := string(content)
	closing := strings.Index(s, "\n---\n")
	if closing < 0 {
		t.Fatalf("encoded note lacks closing delimiter: %q", s)
	}
	content = []byte(s[:closing] + "\ntagIds:\n  - " + tagID + "\n" + s[closing+1:])
	noteDir, err := note.NoteDir(dir, userID, noteID)
	if err != nil {
		t.Fatalf("note dir: %v", err)
	}
	if err := os.MkdirAll(noteDir, 0o700); err != nil {
		t.Fatalf("mkdir note dir: %v", err)
	}
	notePath := filepath.Join(noteDir, "note.md")
	if err := os.WriteFile(notePath, content, 0o600); err != nil {
		t.Fatalf("write note: %v", err)
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"migrate-sqlite", "-data", dir, "-db", dsn}, &stdout, &stderr); code != 0 {
		t.Fatalf("migrate-sqlite exit %d: %s", code, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("migrate-sqlite stderr = %q, want empty", stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"users=1", "notes=1", "tags=1", "note_tags=1",
		"associations=1", "ignored_unknown=0", "ignored_foreign=0",
		"file_only=0", "dropped_db_only=0", "missing_note_files=0",
		"stripped_files=1", "archive: ",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("migrate-sqlite stdout missing %q:\n%s", want, out)
		}
	}
	if !strings.Contains(out, "notebook.db.migrated-") {
		t.Errorf("migrate-sqlite stdout missing archive name:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(dir, "notebook.db")); !os.IsNotExist(err) {
		t.Fatalf("old database still at notebook.db (stat error %v)", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read data dir: %v", err)
	}
	archiveFound := false
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "notebook.db.migrated-") {
			archiveFound = true
		}
	}
	if !archiveFound {
		t.Fatalf("no archived old database in %s", dir)
	}

	raw, err := os.ReadFile(notePath)
	if err != nil {
		t.Fatalf("read migrated note: %v", err)
	}
	if _, present, err := note.LegacyTagIDs(raw); err != nil || present {
		t.Fatalf("note still has legacy tagIds (present=%t err=%v)", present, err)
	}
	migratedDoc, err := note.Read(notePath)
	if err != nil {
		t.Fatalf("parse migrated note: %v", err)
	}
	if migratedDoc.Front.Title != "Cmd" || migratedDoc.Front.Revision != 2 || migratedDoc.Body != body {
		t.Fatalf("migrated note changed: %+v body %q", migratedDoc.Front, migratedDoc.Body)
	}

	pgDB, err := store.Open(dsn)
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	defer pgDB.Close()
	ctx := context.Background()
	for table, want := range map[string]int{
		"users": 1, "notes": 1, "tags": 1, "note_tags": 1, "sessions": 0,
		"audit_log": 0, "api_tokens": 0, "share_links": 0,
		"tag_share_links": 0, "settings": 0,
	} {
		var got int
		if err := pgDB.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&got); err != nil {
			t.Fatalf("count pg %s: %v", table, err)
		}
		if got != want {
			t.Errorf("pg %s has %d rows, want %d", table, got, want)
		}
	}
	var gotTagID string
	if err := pgDB.QueryRowContext(ctx, `SELECT tag_id FROM note_tags WHERE user_id = $1 AND note_id = $2`, userID, noteID).Scan(&gotTagID); err != nil {
		t.Fatalf("read migrated note_tags: %v", err)
	}
	if gotTagID != tagID {
		t.Errorf("migrated note_tags tag_id = %q, want %q", gotTagID, tagID)
	}

	lock, err := datalock.Acquire(dir)
	if err != nil {
		t.Fatalf("migrate-sqlite did not release the data lock: %v", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatalf("release lock: %v", err)
	}
}

// TestReindexCommandRecoversPendingRestore checks reindex, which takes the
// data lock and opens the store itself rather than through openStore.
func TestReindexCommandRecoversPendingRestore(t *testing.T) {
	dsn := testpg.DSN(t)
	db, err := store.Open(dsn)
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	if err := db.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := db.CreateUser(context.Background(), store.User{ID: "u-test", Username: "reindexer", Hash: "x", Role: store.RoleUser}); err != nil {
		t.Fatalf("create user: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}
	parent := t.TempDir()
	dataDir, backupDir, _, noteRel := writePendingDBReadyRestore(t, parent)

	var stdout, stderr bytes.Buffer
	if code := run([]string{"reindex", "-data", dataDir, "-db", dsn}, &stdout, &stderr); code != 0 {
		t.Fatalf("reindex exit %d: %s", code, stderr.String())
	}
	assertPendingRestoreCompleted(t, dataDir, backupDir, noteRel)
	if !strings.Contains(stdout.String(), "scanned=") {
		t.Fatalf("reindex stdout = %q, want scanned counts", stdout.String())
	}
}

// TestPurgeCommandRecoversPendingRestore checks purge, which takes the data
// lock before handing the directory to backup.Purge.
func TestPurgeCommandRecoversPendingRestore(t *testing.T) {
	dsn := testpg.DSN(t)
	parent := t.TempDir()
	dataDir, backupDir, _, noteRel := writePendingDBReadyRestore(t, parent)

	var stdout, stderr bytes.Buffer
	if code := run([]string{"purge", "-data", dataDir, "-db", dsn, "-older-than", "0"}, &stdout, &stderr); code != 0 {
		t.Fatalf("purge exit %d: %s", code, stderr.String())
	}
	assertPendingRestoreCompleted(t, dataDir, backupDir, noteRel)
	if !strings.Contains(stdout.String(), "purged notes=") {
		t.Fatalf("purge stdout = %q, want purge counts", stdout.String())
	}
}

// TestRestoreCommandRecoversPendingRestore checks that restore finishes an
// earlier interrupted restore before it validates the new snapshot argument.
// The new snapshot path is missing on purpose, so the command fails after the
// recovery and the recovered data directory stays.
func TestRestoreCommandRecoversPendingRestore(t *testing.T) {
	dsn := testpg.DSN(t)
	parent := t.TempDir()
	dataDir, backupDir, _, noteRel := writePendingDBReadyRestore(t, parent)

	var stdout, stderr bytes.Buffer
	code := run([]string{"restore", "-data", dataDir, "-db", dsn, filepath.Join(parent, "missing-snapshot")}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("restore with missing snapshot exit = %d, want 1 (stderr %s)", code, stderr.String())
	}
	assertPendingRestoreCompleted(t, dataDir, backupDir, noteRel)
	if !strings.Contains(stderr.String(), "snapshot") {
		t.Fatalf("restore stderr = %q, want snapshot error", stderr.String())
	}
}

// TestMigrateSQLiteCommandRecoversPendingRestore checks that migrate-sqlite
// finishes an earlier interrupted restore before it looks for the old SQLite
// database. There is no notebook.db in the recovered tree, so the command
// fails after the recovery and the recovered data directory stays.
func TestMigrateSQLiteCommandRecoversPendingRestore(t *testing.T) {
	dsn := testpg.DSN(t)
	parent := t.TempDir()
	dataDir, backupDir, _, noteRel := writePendingDBReadyRestore(t, parent)

	var stdout, stderr bytes.Buffer
	code := run([]string{"migrate-sqlite", "-data", dataDir, "-db", dsn}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("migrate-sqlite without old db exit = %d, want 1 (stderr %s)", code, stderr.String())
	}
	assertPendingRestoreCompleted(t, dataDir, backupDir, noteRel)
	if !strings.Contains(stderr.String(), "migrate-sqlite") {
		t.Fatalf("migrate-sqlite stderr = %q, want migrate error", stderr.String())
	}
}

// TestDataLockRechecksPendingRestoreAfterAcquire plants a pending restore
// journal only after the command has taken the data lock. The command must
// release the lock, recover the journal, and retry instead of proceeding on a
// half-restored directory.
func TestDataLockRechecksPendingRestoreAfterAcquire(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     func(dataDir, dsn string) []string
		wantCode int
	}{
		{"backup", func(dataDir, dsn string) []string {
			return []string{"backup", "-data", dataDir, "-db", dsn}
		}, 0},
		{"openStore", func(dataDir, dsn string) []string {
			return []string{"user", "list", "-data", dataDir, "-db", dsn}
		}, 0},
		{"purge", func(dataDir, dsn string) []string {
			return []string{"purge", "-data", dataDir, "-db", dsn, "-older-than", "0"}
		}, 0},
		{"migrate-sqlite", func(dataDir, dsn string) []string {
			return []string{"migrate-sqlite", "-data", dataDir, "-db", dsn}
		}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dsn := testpg.DSN(t)
			parent := t.TempDir()
			dataDir, backupDir, _, noteRel := writePendingDBReadyRestore(t, parent)
			journalPath := dataDir + ".restore.json"
			saved, err := os.ReadFile(journalPath)
			if err != nil {
				t.Fatalf("read pending journal: %v", err)
			}
			if err := os.Remove(journalPath); err != nil {
				t.Fatalf("remove pending journal: %v", err)
			}

			origHook := dataLockAcquiredHook
			wrote := false
			dataLockAcquiredHook = func() {
				if wrote {
					return
				}
				wrote = true
				if err := os.WriteFile(journalPath, saved, 0o600); err != nil {
					t.Fatalf("plant pending journal after lock: %v", err)
				}
			}
			t.Cleanup(func() { dataLockAcquiredHook = origHook })

			var stdout, stderr bytes.Buffer
			code := run(tc.args(dataDir, dsn), &stdout, &stderr)
			if code != tc.wantCode {
				t.Fatalf("%s exit = %d, want %d (stderr %s)", tc.name, code, tc.wantCode, stderr.String())
			}
			if !wrote {
				t.Fatal("data lock hook never ran")
			}
			assertPendingRestoreCompleted(t, dataDir, backupDir, noteRel)
		})
	}
}

// TestRestoreCommandRetriesAfterPendingRestore checks the restore command's
// retry when RestoreWithOptions finds a journal that appeared after the
// command's initial pending check.
func TestRestoreCommandRetriesAfterPendingRestore(t *testing.T) {
	dsn := testpg.DSN(t)
	origRestore := restoreWithOptions
	calls := 0
	restoreWithOptions = func(ctx context.Context, cfg config.Config, snapshot string, opts backup.RestoreOptions) error {
		calls++
		if calls == 1 {
			return backup.ErrPendingRestore
		}
		return nil
	}
	t.Cleanup(func() { restoreWithOptions = origRestore })

	parent := t.TempDir()
	dataDir := filepath.Join(parent, "data")
	var stdout, stderr bytes.Buffer
	code := run([]string{"restore", "-data", dataDir, "-db", dsn, filepath.Join(parent, "snapshot")}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("restore exit = %d, want 0 (stderr %s)", code, stderr.String())
	}
	if calls != 2 {
		t.Fatalf("restore attempts = %d, want 2", calls)
	}
	if !strings.Contains(stdout.String(), "restored ") {
		t.Fatalf("restore stdout = %q, want restored line", stdout.String())
	}
}
