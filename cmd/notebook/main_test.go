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
	"notebook/internal/httpapi"
	"notebook/internal/note"
	"notebook/internal/store"
)

// TestUserAddGeneratedPasswordLogsIn is required test (g): the password printed
// by `user add` must be the credential the HTTP login accepts.
func TestUserAddGeneratedPasswordLogsIn(t *testing.T) {
	dir := t.TempDir()
	var stdout, stderr bytes.Buffer
	if code := run([]string{"user", "add", "-data", dir, "-username", "alice", "-admin"}, &stdout, &stderr); code != 0 {
		t.Fatalf("user add exit %d, stderr %s", code, stderr.String())
	}
	pw := strings.TrimSpace(stdout.String())
	if len(pw) != 20 {
		t.Fatalf("stdout password length = %d (%q), want 20", len(pw), pw)
	}
	if strings.Contains(stderr.String(), pw) {
		t.Fatal("password printed to stderr")
	}

	db, err := openStore(dir)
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

	ts := httptest.NewServer(httpapi.New(config.Config{DataDir: dir}, httpapi.Deps{DB: db}))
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
	var stdout, stderr bytes.Buffer
	if code := run([]string{"user", "add", "-data", dir, "-username", "bob", "-password", "hunter2-long"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d, stderr %s", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "" {
		t.Fatalf("stdout = %q, want empty when -password is given", stdout.String())
	}
	db, err := openStore(dir)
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
	if code := run([]string{"user", "add", "-data", dir, "-username", "bob"}, &stdout, &stderr); code != 1 {
		t.Fatalf("duplicate user add exit = %d, want 1", code)
	}
}

func TestUserDisableRefusesLastAdmin(t *testing.T) {
	dir := t.TempDir()
	var stdout, stderr bytes.Buffer
	if code := run([]string{"user", "add", "-data", dir, "-username", "alice", "-admin", "-password", "alice-pass"}, &stdout, &stderr); code != 0 {
		t.Fatalf("add alice exit %d: %s", code, stderr.String())
	}
	if code := run([]string{"user", "disable", "-data", dir, "-username", "alice"}, &stdout, &stderr); code != 1 {
		t.Fatalf("disable last admin exit = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "last enabled admin") {
		t.Fatalf("stderr = %q, want the last-admin refusal", stderr.String())
	}
	if code := run([]string{"user", "add", "-data", dir, "-username", "bob", "-admin", "-password", "bob-pass"}, &stdout, &stderr); code != 0 {
		t.Fatalf("add bob exit %d: %s", code, stderr.String())
	}
	if code := run([]string{"user", "disable", "-data", dir, "-username", "alice"}, &stdout, &stderr); code != 0 {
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
	doc := note.Doc{Front: note.Front{
		ID: note.NewID(), Title: "标题", Owner: "u-test", Revision: 1,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}, Body: "# 标题\n\n**正文**\n"}
	writeNoteFile(t, dir, "u-test", doc)

	var stdout, stderr bytes.Buffer
	if code := run([]string{"reindex", "-data", dir}, &stdout, &stderr); code != 0 {
		t.Fatalf("reindex exit %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "inserted=1") {
		t.Fatalf("stdout = %q, want inserted=1", stdout.String())
	}
	db, err := openStore(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer db.Close()
	row, err := db.NoteByID(context.Background(), doc.Front.ID)
	if err != nil {
		t.Fatalf("NoteByID: %v", err)
	}
	if strings.Contains(row.BodyText, "**") {
		t.Fatalf("body_text = %q, want plain text", row.BodyText)
	}

	stdout.Reset()
	if code := run([]string{"reindex", "-data", dir}, &stdout, &stderr); code != 0 {
		t.Fatalf("second reindex exit %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "inserted=0 updated=0") {
		t.Fatalf("second run stdout = %q, want no changes", stdout.String())
	}
}

func TestRenderCommandsQueue(t *testing.T) {
	dir := t.TempDir()
	db, err := openStore(dir)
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
	if code := run([]string{"render", "-data", dir}, &stdout, &stderr); code != 2 {
		t.Fatalf("render without flags exit = %d, want 2", code)
	}
	if code := run([]string{"render", "-data", dir, "-stale"}, &stdout, &stderr); code != 0 {
		t.Fatalf("render -stale exit %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "queued=1") {
		t.Fatalf("stdout = %q, want queued=1", stdout.String())
	}
}

func TestBackupAndRestoreCommands(t *testing.T) {
	dir := t.TempDir()
	doc := note.Doc{Front: note.Front{
		ID: note.NewID(), Title: "备份", Owner: "u-test", Revision: 2,
		CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}, Body: "正文\n"}
	writeNoteFile(t, dir, "u-test", doc)

	var stdout, stderr bytes.Buffer
	if code := run([]string{"reindex", "-data", dir}, &stdout, &stderr); code != 0 {
		t.Fatalf("reindex exit %d: %s", code, stderr.String())
	}
	stdout.Reset()
	if code := run([]string{"backup", "-data", dir}, &stdout, &stderr); code != 0 {
		t.Fatalf("backup exit %d: %s", code, stderr.String())
	}
	snap := strings.Fields(stdout.String())[0]
	if _, err := os.Stat(filepath.Join(snap, "notebook.db")); err != nil {
		t.Fatalf("snapshot db: %v", err)
	}

	fresh := t.TempDir()
	stdout.Reset()
	if code := run([]string{"restore", "-data", fresh, snap}, &stdout, &stderr); code != 0 {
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
	rdb, err := openStore(fresh)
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
