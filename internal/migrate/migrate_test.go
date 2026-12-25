package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"notebook/internal/config"
	"notebook/internal/note"
	"notebook/internal/store"
	"notebook/internal/testpg"
)

const (
	alice = "u-alice"
	bob   = "u-bob"
)

type noteFixture struct {
	doc       note.Doc
	pathUser  string
	trash     bool
	tagIDs    []string
	rawLegacy string
	rawBytes  []byte
}

type fixture struct {
	dir string
	old oldData

	alice string
	bob   string

	nKnown    string
	nIgnored  string
	nTrash    string
	nMissing  string
	nOldOnly  string
	nFileOnly string
	nNoFile   string

	tWork string
	tHome string
	tBob  string

	files    []noteFixture
	links    []Link
	dropped  []Link
	missing  []string
	stripped int
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()

	base := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	later := base.Add(2 * time.Hour)
	frac := base.Add(90*time.Minute + 123456*time.Microsecond)

	nKnown := note.NewID()
	nIgnored := note.NewID()
	nTrash := note.NewID()
	nMissing := note.NewID()
	nOldOnly := note.NewID()
	nFileOnly := note.NewID()
	nNoFile := note.NewID()
	tWork := note.NewID()
	tHome := note.NewID()
	tBob := note.NewID()

	intPtr := func(v int) *int { return &v }
	strPtr := func(v string) *string { return &v }

	knownDoc := note.Doc{Front: note.Front{
		ID: nKnown, Title: "Known", Owner: alice, CreatedAt: base, UpdatedAt: frac, Revision: 3,
	}, Body: "known body\n"}
	ignoredDoc := note.Doc{Front: note.Front{
		ID: nIgnored, Title: "Ignored", Owner: alice, CreatedAt: base, UpdatedAt: later, Revision: 1,
	}, Body: "ignored body\n"}
	trashDoc := note.Doc{Front: note.Front{
		ID: nTrash, Title: "Trash", Owner: alice, CreatedAt: base, UpdatedAt: later, Revision: 2,
		DeletedAt: &later,
	}, Body: "trash body\n"}
	missingDoc := note.Doc{Front: note.Front{
		ID: nMissing, Title: "Missing", Owner: alice, CreatedAt: base, UpdatedAt: later, Revision: 1,
	}, Body: ""}
	oldOnlyDoc := note.Doc{Front: note.Front{
		ID: nOldOnly, Title: "OldOnly", Owner: alice, CreatedAt: base, UpdatedAt: later, Revision: 1,
	}, Body: "oldonly body\n"}
	fileOnlyDoc := note.Doc{Front: note.Front{
		ID: nFileOnly, Title: "FileOnly", Owner: alice, CreatedAt: base, UpdatedAt: later, Revision: 4,
	}, Body: "fileonly body\n"}
	noFileDoc := note.Doc{Front: note.Front{
		ID: nNoFile, Title: "NoFile", Owner: bob, CreatedAt: base, UpdatedAt: later, Revision: 1,
	}, Body: ""}

	old := oldData{
		Users: []oldUser{
			{ID: alice, Username: "alice", PassHash: "hash-a", Role: "admin", Disabled: false, CreatedAt: base, LastLoginAt: &later},
			{ID: bob, Username: "bob", PassHash: "hash-b", Role: "user", Disabled: true, CreatedAt: base},
		},
		Sessions: []oldSession{
			{ID: "sess-1", UserID: alice, CreatedAt: base, ExpiresAt: later, UA: "ua/1"},
		},
		AuditLog: []oldAuditEntry{
			{ID: "audit-1", ActorID: alice, Action: "user.create", TargetID: alice, At: frac},
		},
		Notes: []oldNote{
			{ID: nKnown, UserID: alice, Title: knownDoc.Front.Title, CreatedAt: base, UpdatedAt: frac, Revision: 3, BodyText: knownDoc.Body, RenderedRevision: intPtr(2), RenderStatus: "ready", SizeBytes: int64(len(knownDoc.Body)), HasMermaid: true},
			{ID: nIgnored, UserID: alice, Title: ignoredDoc.Front.Title, CreatedAt: base, UpdatedAt: later, Revision: 1, BodyText: ignoredDoc.Body, RenderStatus: "queued", SizeBytes: int64(len(ignoredDoc.Body))},
			{ID: nTrash, UserID: alice, Title: trashDoc.Front.Title, CreatedAt: base, UpdatedAt: later, Revision: 2, BodyText: trashDoc.Body, RenderStatus: "failed", RenderError: strPtr("render boom"), RenderStartedAt: &base, DeletedAt: &later, SizeBytes: int64(len(trashDoc.Body)), HasMermaid: true},
			{ID: nMissing, UserID: alice, Title: missingDoc.Front.Title, CreatedAt: base, UpdatedAt: later, Revision: 1, RenderStatus: "queued"},
			{ID: nOldOnly, UserID: alice, Title: oldOnlyDoc.Front.Title, CreatedAt: base, UpdatedAt: later, Revision: 1, BodyText: oldOnlyDoc.Body, RenderStatus: "queued", SizeBytes: int64(len(oldOnlyDoc.Body))},
			{ID: nFileOnly, UserID: alice, Title: fileOnlyDoc.Front.Title, CreatedAt: base, UpdatedAt: later, Revision: 4, BodyText: fileOnlyDoc.Body, RenderedRevision: intPtr(4), RenderStatus: "ready", SizeBytes: int64(len(fileOnlyDoc.Body))},
			{ID: nNoFile, UserID: bob, Title: noFileDoc.Front.Title, CreatedAt: base, UpdatedAt: later, Revision: 1, RenderStatus: "queued"},
		},
		APITokens: []oldAPIToken{
			{ID: "tok-1", UserID: alice, Name: "reader", TokenHash: "hash-token-1", Prefix: "nbk_1", CreatedAt: base, LastUsedAt: &later},
			{ID: "tok-2", UserID: bob, Name: "revoked", TokenHash: "hash-token-2", Prefix: "nbk_2", CreatedAt: base, RevokedAt: &later},
		},
		ShareLinks: []oldShareLink{
			{ID: "share-1", UserID: alice, NoteID: nKnown, TokenHash: "hash-share-1", CreatedAt: base, ExpiresAt: later},
		},
		Tags: []oldTag{
			{ID: tWork, UserID: alice, Name: "Work", NameKey: "work"},
			{ID: tHome, UserID: alice, Name: "Home", NameKey: "home"},
			{ID: tBob, UserID: bob, Name: "BobTag", NameKey: "bobtag"},
		},
		NoteTags: []oldNoteTag{
			{UserID: alice, NoteID: nKnown, TagID: tWork},
			{UserID: alice, NoteID: nKnown, TagID: tHome},
			{UserID: alice, NoteID: nIgnored, TagID: tWork},
			{UserID: alice, NoteID: nTrash, TagID: tWork},
			{UserID: alice, NoteID: nMissing, TagID: tWork},
			{UserID: alice, NoteID: nOldOnly, TagID: tHome},
		},
		TagShareLinks: []oldTagShareLink{
			{ID: "tagshare-1", UserID: alice, TagID: tWork, TokenHash: "hash-tagshare-1", CreatedAt: base},
			{ID: "tagshare-2", UserID: bob, TagID: tBob, TokenHash: "hash-tagshare-2", CreatedAt: base, ExpiresAt: &later, RevokedAt: &later},
		},
		Settings: []oldSetting{
			{Key: "theme", Value: `"dark"`},
			{Key: "upload", Value: `{"maxSize":123}`},
		},
	}

	f := &fixture{
		dir:       dir,
		old:       old,
		alice:     alice,
		bob:       bob,
		nKnown:    nKnown,
		nIgnored:  nIgnored,
		nTrash:    nTrash,
		nMissing:  nMissing,
		nOldOnly:  nOldOnly,
		nFileOnly: nFileOnly,
		nNoFile:   nNoFile,
		tWork:     tWork,
		tHome:     tHome,
		tBob:      tBob,
		files: []noteFixture{
			{doc: knownDoc, tagIDs: []string{tWork, tHome}},
			{doc: ignoredDoc, tagIDs: []string{tWork, tWork, "unknown-tag-id", tBob}},
			{doc: trashDoc, trash: true, tagIDs: []string{tWork}},
			{doc: oldOnlyDoc},
			{doc: fileOnlyDoc, tagIDs: []string{tHome}},
		},
		links: []Link{
			{UserID: alice, NoteID: nKnown, TagID: tWork},
			{UserID: alice, NoteID: nKnown, TagID: tHome},
			{UserID: alice, NoteID: nIgnored, TagID: tWork},
			{UserID: alice, NoteID: nTrash, TagID: tWork},
			{UserID: alice, NoteID: nFileOnly, TagID: tHome},
		},
		dropped: []Link{
			{UserID: alice, NoteID: nMissing, TagID: tWork},
			{UserID: alice, NoteID: nOldOnly, TagID: tHome},
		},
		missing:  []string{nMissing},
		stripped: 4,
	}
	sort.Slice(f.links, func(i, j int) bool { return lessLink(f.links[i], f.links[j]) })
	sort.Slice(f.dropped, func(i, j int) bool { return lessLink(f.dropped[i], f.dropped[j]) })
	sortOldData(&f.old)
	return f
}

func sortOldData(d *oldData) {
	sort.Slice(d.Users, func(i, j int) bool { return d.Users[i].ID < d.Users[j].ID })
	sort.Slice(d.Sessions, func(i, j int) bool { return d.Sessions[i].ID < d.Sessions[j].ID })
	sort.Slice(d.AuditLog, func(i, j int) bool { return d.AuditLog[i].ID < d.AuditLog[j].ID })
	sort.Slice(d.Notes, func(i, j int) bool { return d.Notes[i].ID < d.Notes[j].ID })
	sort.Slice(d.APITokens, func(i, j int) bool { return d.APITokens[i].ID < d.APITokens[j].ID })
	sort.Slice(d.ShareLinks, func(i, j int) bool { return d.ShareLinks[i].ID < d.ShareLinks[j].ID })
	sort.Slice(d.Tags, func(i, j int) bool { return d.Tags[i].ID < d.Tags[j].ID })
	sort.Slice(d.NoteTags, func(i, j int) bool {
		a := Link{UserID: d.NoteTags[i].UserID, NoteID: d.NoteTags[i].NoteID, TagID: d.NoteTags[i].TagID}
		b := Link{UserID: d.NoteTags[j].UserID, NoteID: d.NoteTags[j].NoteID, TagID: d.NoteTags[j].TagID}
		return lessLink(a, b)
	})
	sort.Slice(d.TagShareLinks, func(i, j int) bool { return d.TagShareLinks[i].ID < d.TagShareLinks[j].ID })
	sort.Slice(d.Settings, func(i, j int) bool { return d.Settings[i].Key < d.Settings[j].Key })
}

func (f *fixture) seed(t *testing.T, userVersion int) {
	t.Helper()
	seedOldDatabase(t, f.dir, f.old, userVersion)
	writeFixtureFiles(t, f.dir, f.files)
}

func (f *fixture) file(id string) *noteFixture {
	for i := range f.files {
		if f.files[i].doc.Front.ID == id {
			return &f.files[i]
		}
	}
	return nil
}

func oldTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

func oldTimePtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return oldTime(*t)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func oldIntPtr(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

func oldStringPtr(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func seedOldDatabase(t *testing.T, dir string, old oldData, userVersion int) {
	t.Helper()
	path := filepath.Join(dir, "notebook.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open fixture sqlite: %v", err)
	}
	defer db.Close()
	seedOldDatabaseInto(t, db, old, userVersion)
}

func seedOldDatabaseInto(t *testing.T, db *sql.DB, old oldData, userVersion int) {
	t.Helper()
	schema, err := os.ReadFile(filepath.Join("testdata", "schema_v7.sql"))
	if err != nil {
		t.Fatalf("read schema fixture: %v", err)
	}
	if _, err := db.Exec(string(schema)); err != nil {
		t.Fatalf("create fixture schema: %v", err)
	}
	mustExec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatalf("seed fixture query %q: %v", query, err)
		}
	}
	for _, r := range old.Users {
		mustExec(`INSERT INTO users (id, username, pass_hash, role, disabled, created_at, last_login_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			r.ID, r.Username, r.PassHash, r.Role, boolInt(r.Disabled), oldTime(r.CreatedAt), oldTimePtr(r.LastLoginAt))
	}
	for _, r := range old.Sessions {
		mustExec(`INSERT INTO sessions (id, user_id, created_at, expires_at, ua) VALUES (?, ?, ?, ?, ?)`,
			r.ID, r.UserID, oldTime(r.CreatedAt), oldTime(r.ExpiresAt), r.UA)
	}
	for _, r := range old.AuditLog {
		mustExec(`INSERT INTO audit_log (id, actor_id, action, target_id, at) VALUES (?, ?, ?, ?, ?)`,
			r.ID, r.ActorID, r.Action, r.TargetID, oldTime(r.At))
	}
	for _, r := range old.Notes {
		mustExec(`INSERT INTO notes (id, user_id, title, created_at, updated_at, revision, body_text, rendered_revision, render_status, render_error, render_started_at, deleted_at, size_bytes, has_mermaid) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			r.ID, r.UserID, r.Title, oldTime(r.CreatedAt), oldTime(r.UpdatedAt), r.Revision, r.BodyText,
			oldIntPtr(r.RenderedRevision), r.RenderStatus, oldStringPtr(r.RenderError), oldTimePtr(r.RenderStartedAt),
			oldTimePtr(r.DeletedAt), r.SizeBytes, boolInt(r.HasMermaid))
	}
	for _, r := range old.APITokens {
		mustExec(`INSERT INTO api_tokens (id, user_id, name, token_hash, prefix, created_at, last_used_at, revoked_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			r.ID, r.UserID, r.Name, r.TokenHash, r.Prefix, oldTime(r.CreatedAt), oldTimePtr(r.LastUsedAt), oldTimePtr(r.RevokedAt))
	}
	for _, r := range old.ShareLinks {
		mustExec(`INSERT INTO share_links (id, user_id, note_id, token_hash, created_at, expires_at, revoked_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			r.ID, r.UserID, r.NoteID, r.TokenHash, oldTime(r.CreatedAt), oldTime(r.ExpiresAt), oldTimePtr(r.RevokedAt))
	}
	for _, r := range old.Tags {
		mustExec(`INSERT INTO tags (id, user_id, name, name_key) VALUES (?, ?, ?, ?)`,
			r.ID, r.UserID, r.Name, r.NameKey)
	}
	for _, r := range old.NoteTags {
		mustExec(`INSERT INTO note_tags (user_id, note_id, tag_id) VALUES (?, ?, ?)`,
			r.UserID, r.NoteID, r.TagID)
	}
	for _, r := range old.TagShareLinks {
		mustExec(`INSERT INTO tag_share_links (id, user_id, tag_id, token_hash, created_at, expires_at, revoked_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			r.ID, r.UserID, r.TagID, r.TokenHash, oldTime(r.CreatedAt), oldTimePtr(r.ExpiresAt), oldTimePtr(r.RevokedAt))
	}
	for _, r := range old.Settings {
		mustExec(`INSERT INTO settings (key, value) VALUES (?, ?)`, r.Key, r.Value)
	}
	if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version = %d", userVersion)); err != nil {
		t.Fatalf("set fixture user_version: %v", err)
	}
}

// seedOldDatabaseWALOnly builds a fixture whose rows exist only in the WAL:
// the writer connection stays open with auto-checkpoint disabled while the
// main database, -wal and -shm files are copied to dir, reproducing the state
// after a hard crash before SQLite could checkpoint.
func seedOldDatabaseWALOnly(t *testing.T, dir string, old oldData, userVersion int) {
	t.Helper()
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "notebook.db")
	db, err := sql.Open("sqlite", src)
	if err != nil {
		t.Fatalf("open fixture sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	defer db.Close()

	var mode string
	if err := db.QueryRow("PRAGMA journal_mode=WAL").Scan(&mode); err != nil {
		t.Fatalf("enable WAL on fixture: %v", err)
	}
	if !strings.EqualFold(mode, "wal") {
		t.Fatalf("fixture journal_mode = %q, want wal", mode)
	}
	if _, err := db.Exec("PRAGMA wal_autocheckpoint=0"); err != nil {
		t.Fatalf("disable fixture auto-checkpoint: %v", err)
	}
	seedOldDatabaseInto(t, db, old, userVersion)

	for _, suffix := range []string{"", "-wal", "-shm"} {
		data, err := os.ReadFile(src + suffix)
		if err != nil {
			t.Fatalf("read WAL fixture %s: %v", src+suffix, err)
		}
		if err := os.WriteFile(filepath.Join(dir, "notebook.db"+suffix), data, 0o600); err != nil {
			t.Fatalf("copy WAL fixture %s: %v", src+suffix, err)
		}
	}
	walInfo, err := os.Stat(filepath.Join(dir, "notebook.db-wal"))
	if err != nil || walInfo.Size() == 0 {
		t.Fatalf("fixture WAL is missing or empty: size=%v err=%v", walInfo, err)
	}
}

func writeFixtureFiles(t *testing.T, dir string, files []noteFixture) {
	t.Helper()
	for _, nf := range files {
		path := noteFixturePath(t, dir, nf)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatalf("create note dir: %v", err)
		}
		content := nf.rawBytes
		if content == nil {
			var err error
			content, err = note.Encode(nf.doc)
			if err != nil {
				t.Fatalf("encode note %s: %v", nf.doc.Front.ID, err)
			}
			if nf.rawLegacy != "" {
				content = insertLegacyTagIDs(t, content, nf.rawLegacy)
			} else if nf.tagIDs != nil {
				content = insertLegacyTagIDs(t, content, formatTagIDsYAML(nf.tagIDs))
			}
		}
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatalf("write note %s: %v", path, err)
		}
	}
}

func noteFixturePath(t *testing.T, dir string, nf noteFixture) string {
	t.Helper()
	user := nf.pathUser
	if user == "" {
		user = nf.doc.Front.Owner
	}
	var (
		noteDir string
		err     error
	)
	if nf.trash {
		noteDir, err = note.TrashDir(dir, user, nf.doc.Front.ID)
	} else {
		noteDir, err = note.NoteDir(dir, user, nf.doc.Front.ID)
	}
	if err != nil {
		t.Fatalf("note fixture path: %v", err)
	}
	return filepath.Join(noteDir, "note.md")
}

func formatTagIDsYAML(ids []string) string {
	var b strings.Builder
	b.WriteString("tagIds:\n")
	for _, id := range ids {
		b.WriteString("  - ")
		b.WriteString(id)
		b.WriteByte('\n')
	}
	return b.String()
}

func insertLegacyTagIDs(t *testing.T, content []byte, legacyYAML string) []byte {
	t.Helper()
	s := string(content)
	idx := strings.Index(s, "\n---\n")
	if idx < 0 {
		t.Fatalf("encoded note has no closing front-matter delimiter: %q", s)
	}
	if !strings.HasSuffix(legacyYAML, "\n") {
		legacyYAML += "\n"
	}
	return []byte(s[:idx] + "\n" + legacyYAML + s[idx+1:])
}

func snapshotNoteFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := make(map[string]string)
	for _, root := range []string{"notes", "trash"} {
		rootPath := filepath.Join(dir, root)
		err := filepath.WalkDir(rootPath, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, os.ErrNotExist) && path == rootPath {
					return nil
				}
				return err
			}
			if entry.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(dir, path)
			if err != nil {
				return err
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			out[rel] = string(raw)
			return nil
		})
		if err != nil {
			t.Fatalf("snapshot note files: %v", err)
		}
	}
	return out
}

func oldDBBytes(t *testing.T, dir string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "notebook.db"))
	if err != nil {
		t.Fatalf("read old database: %v", err)
	}
	return string(raw)
}

func assertNoArchive(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read data dir: %v", err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "notebook.db.migrated-") {
			t.Errorf("unexpected archive file %s", entry.Name())
		}
	}
}

func assertOldDBPending(t *testing.T, dir, beforeBytes string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(dir, "notebook.db")); err != nil {
		t.Errorf("old database was renamed or removed: %v", err)
	}
	if after := oldDBBytes(t, dir); after != beforeBytes {
		t.Errorf("old database content changed")
	}
	assertNoArchive(t, dir)
}

func assertPGEmpy(t *testing.T, dsn string) {
	t.Helper()
	db, err := store.Open(dsn)
	if err != nil {
		t.Fatalf("open postgres for empty check: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	for _, table := range tableNames {
		var count int
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&count); err != nil {
			t.Fatalf("count postgres table %s: %v", table, err)
		}
		if count != 0 {
			t.Errorf("postgres table %s has %d rows after failed migration, want 0", table, count)
		}
	}
}

var archiveNamePattern = regexp.MustCompile(`^notebook\.db\.migrated-\d{8}T\d{6}Z$`)

func TestRunMigratesAllTablesAndStripsLegacyTags(t *testing.T) {
	f := newFixture(t)
	f.seed(t, 7)
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.WriteFile(filepath.Join(f.dir, "notebook.db"+suffix), nil, 0o600); err != nil {
			t.Fatalf("create sidecar: %v", err)
		}
	}
	beforeFiles := snapshotNoteFiles(t, f.dir)
	dsn := testpg.DSN(t)

	summary, err := Run(context.Background(), config.Config{DataDir: f.dir, DatabaseURL: dsn})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	wantTables := map[string]int{
		"users":           2,
		"sessions":        1,
		"audit_log":       1,
		"notes":           7,
		"api_tokens":      2,
		"share_links":     1,
		"tags":            3,
		"note_tags":       6,
		"tag_share_links": 2,
		"settings":        2,
	}
	if !reflect.DeepEqual(summary.Tables, wantTables) {
		t.Errorf("summary tables = %#v, want %#v", summary.Tables, wantTables)
	}
	if summary.Associations != 5 {
		t.Errorf("summary associations = %d, want 5", summary.Associations)
	}
	if summary.IgnoredUnknown != 1 {
		t.Errorf("summary ignored unknown = %d, want 1", summary.IgnoredUnknown)
	}
	if summary.IgnoredForeign != 1 {
		t.Errorf("summary ignored foreign = %d, want 1", summary.IgnoredForeign)
	}
	if !reflect.DeepEqual(summary.DroppedDBOnly, f.dropped) {
		t.Errorf("summary dropped links = %#v, want %#v", summary.DroppedDBOnly, f.dropped)
	}
	if summary.FileOnly != 1 {
		t.Errorf("summary file-only links = %d, want 1", summary.FileOnly)
	}
	if !reflect.DeepEqual(summary.MissingNoteFiles, f.missing) {
		t.Errorf("summary missing note files = %#v, want %#v", summary.MissingNoteFiles, f.missing)
	}
	if summary.StrippedFiles != f.stripped {
		t.Errorf("summary stripped files = %d, want %d", summary.StrippedFiles, f.stripped)
	}
	if filepath.Dir(summary.ArchivedDB) != f.dir || !archiveNamePattern.MatchString(filepath.Base(summary.ArchivedDB)) {
		t.Errorf("archive path %q does not match notebook.db.migrated-<UTC>", summary.ArchivedDB)
	}
	if _, err := os.Stat(summary.ArchivedDB); err != nil {
		t.Errorf("archive missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "notebook.db")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("old database still at notebook.db (err=%v)", err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := os.Stat(filepath.Join(f.dir, "notebook.db"+suffix)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("old database sidecar %s still exists (err=%v)", suffix, err)
		}
		if _, err := os.Stat(summary.ArchivedDB + suffix); err != nil {
			t.Errorf("archived sidecar %s missing: %v", suffix, err)
		}
	}

	// The archived database must still be a readable SQLite v7 database.
	archiveDB, err := sql.Open("sqlite", "file:"+filepath.ToSlash(summary.ArchivedDB)+"?mode=ro")
	if err != nil {
		t.Fatalf("open archive: %v", err)
	}
	var version, userCount int
	if err := archiveDB.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("archive user_version: %v", err)
	}
	if err := archiveDB.QueryRow("SELECT count(*) FROM users").Scan(&userCount); err != nil {
		t.Fatalf("archive users count: %v", err)
	}
	if err := archiveDB.Close(); err != nil {
		t.Fatalf("close archive: %v", err)
	}
	if version != 7 || userCount != 2 {
		t.Errorf("archive user_version=%d users=%d, want 7 and 2", version, userCount)
	}

	// Every table, column and converted value must match the source fixture;
	// note_tags must be the file-derived association set instead.
	got := readPGData(t, dsn)
	want := f.old
	want.NoteTags = make([]oldNoteTag, 0, len(f.links))
	for _, link := range f.links {
		want.NoteTags = append(want.NoteTags, oldNoteTag{UserID: link.UserID, NoteID: link.NoteID, TagID: link.TagID})
	}
	assertOldDataEqual(t, want, got)

	// tagIds is gone from every note file; revision, title and body survive.
	for _, nf := range f.files {
		path := noteFixturePath(t, f.dir, nf)
		doc, err := note.Read(path)
		if err != nil {
			t.Fatalf("read migrated note %s: %v", path, err)
		}
		if doc.Front.ID != nf.doc.Front.ID || doc.Front.Title != nf.doc.Front.Title || doc.Front.Owner != nf.doc.Front.Owner || doc.Front.Revision != nf.doc.Front.Revision || doc.Body != nf.doc.Body {
			t.Errorf("note %s changed beyond tagIds: got %+v body %q", path, doc.Front, doc.Body)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read stripped note %s: %v", path, err)
		}
		if _, present, err := note.LegacyTagIDs(raw); err != nil || present {
			t.Errorf("note %s still has legacy tagIds (present=%t err=%v)", path, present, err)
		}
		if nf.tagIDs == nil && nf.rawLegacy == "" && nf.rawBytes == nil {
			rel, _ := filepath.Rel(f.dir, path)
			if string(raw) != beforeFiles[rel] {
				t.Errorf("note %s without tagIds was rewritten", path)
			}
		}
	}

	// Re-running against an already populated target (with a fresh old
	// directory) must be refused before any file or old DB is touched.
	second := newFixture(t)
	second.seed(t, 7)
	secondFiles := snapshotNoteFiles(t, second.dir)
	secondDB := oldDBBytes(t, second.dir)
	_, err = Run(context.Background(), config.Config{DataDir: second.dir, DatabaseURL: dsn})
	if err == nil || !strings.Contains(err.Error(), "target database is not empty") {
		t.Fatalf("second Run error = %v, want non-empty target refusal", err)
	}
	if !reflect.DeepEqual(secondFiles, snapshotNoteFiles(t, second.dir)) {
		t.Errorf("second run changed note files")
	}
	assertOldDBPending(t, second.dir, secondDB)
}

// TestRunArchivesWALResidentData is review item 2: rows committed to the WAL
// and not yet checkpointed must survive archiving and be readable from the
// archived database with its moved -wal/-shm sidecars.
func TestRunArchivesWALResidentData(t *testing.T) {
	f := newFixture(t)
	seedOldDatabaseWALOnly(t, f.dir, f.old, 7)
	writeFixtureFiles(t, f.dir, f.files)

	// Prove the fixture really keeps its rows in the WAL: the main database
	// file alone has no users table.
	mainOnly := filepath.Join(t.TempDir(), "main-only.db")
	mainBytes, err := os.ReadFile(filepath.Join(f.dir, "notebook.db"))
	if err != nil {
		t.Fatalf("read main fixture db: %v", err)
	}
	if err := os.WriteFile(mainOnly, mainBytes, 0o600); err != nil {
		t.Fatalf("write main-only fixture: %v", err)
	}
	mainDB, err := sql.Open("sqlite", mainOnly)
	if err != nil {
		t.Fatalf("open main-only fixture: %v", err)
	}
	var mainUsers int
	if err := mainDB.QueryRow("SELECT count(*) FROM users").Scan(&mainUsers); err == nil {
		t.Fatalf("main database alone has %d users; fixture is not WAL-resident", mainUsers)
	}
	if err := mainDB.Close(); err != nil {
		t.Fatalf("close main-only fixture: %v", err)
	}

	dsn := testpg.DSN(t)
	summary, err := Run(context.Background(), config.Config{DataDir: f.dir, DatabaseURL: dsn})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if summary.ArchivedDB == "" {
		t.Fatalf("Run returned no archive path: %+v", summary)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if _, err := os.Stat(filepath.Join(f.dir, "notebook.db"+suffix)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("old database %s still exists (err=%v)", suffix, err)
		}
	}
	walInfo, err := os.Stat(summary.ArchivedDB + "-wal")
	if err != nil {
		t.Fatalf("archived WAL missing: %v", err)
	}
	if walInfo.Size() == 0 {
		t.Fatal("archived WAL is empty")
	}
	if _, err := os.Stat(summary.ArchivedDB + "-shm"); err != nil {
		t.Fatalf("archived SHM missing: %v", err)
	}

	archiveDB, err := sql.Open("sqlite", "file:"+filepath.ToSlash(summary.ArchivedDB)+"?mode=ro")
	if err != nil {
		t.Fatalf("open archive: %v", err)
	}
	var userCount int
	if err := archiveDB.QueryRow("SELECT count(*) FROM users").Scan(&userCount); err != nil {
		t.Fatalf("read archived WAL-resident rows: %v", err)
	}
	if err := archiveDB.Close(); err != nil {
		t.Fatalf("close archive: %v", err)
	}
	if userCount != len(f.old.Users) {
		t.Errorf("archived users = %d, want %d", userCount, len(f.old.Users))
	}

	// The migration itself must also have read the WAL-resident rows.
	got := readPGData(t, dsn)
	want := f.old
	want.NoteTags = make([]oldNoteTag, 0, len(f.links))
	for _, link := range f.links {
		want.NoteTags = append(want.NoteTags, oldNoteTag{UserID: link.UserID, NoteID: link.NoteID, TagID: link.TagID})
	}
	assertOldDataEqual(t, want, got)
}

// TestRunPostCommitFailuresJoinAndKeepCommittedData is review item 6a: after
// the PostgreSQL transaction commits, a strip failure and an archive failure
// are both reported via errors.Join while the committed import and the partial
// summary are still returned.
func TestRunPostCommitFailuresJoinAndKeepCommittedData(t *testing.T) {
	f := newFixture(t)
	f.seed(t, 7)
	dsn := testpg.DSN(t)

	stripErr := errors.New("injected strip failure")
	archiveErr := errors.New("injected archive failure")
	targetPath := noteFixturePath(t, f.dir, *f.file(f.nKnown))

	origStrip := stripLegacyTagIDs
	origArchive := archiveOldDatabaseFn
	t.Cleanup(func() {
		stripLegacyTagIDs = origStrip
		archiveOldDatabaseFn = origArchive
	})
	stripLegacyTagIDs = func(path string) (bool, error) {
		if path == targetPath {
			return false, stripErr
		}
		return note.StripLegacyTagIDs(path)
	}
	archiveOldDatabaseFn = func(string) (string, error) {
		return "", archiveErr
	}

	summary, err := Run(context.Background(), config.Config{DataDir: f.dir, DatabaseURL: dsn})
	if err == nil {
		t.Fatal("Run succeeded, want joined post-commit errors")
	}
	if !errors.Is(err, stripErr) || !errors.Is(err, archiveErr) {
		t.Errorf("Run error = %v, want both strip and archive errors joined", err)
	}
	if !strings.Contains(err.Error(), "strip tagIds from") || !strings.Contains(err.Error(), "injected archive failure") {
		t.Errorf("Run error = %q, want descriptive strip and archive messages", err)
	}
	if summary.ArchivedDB != "" {
		t.Errorf("summary.ArchivedDB = %q after archive failure, want empty", summary.ArchivedDB)
	}
	if summary.StrippedFiles != f.stripped-1 {
		t.Errorf("summary.StrippedFiles = %d, want %d (the failed file was not stripped)", summary.StrippedFiles, f.stripped-1)
	}
	if summary.Tables["users"] != len(f.old.Users) || summary.Tables["notes"] != len(f.old.Notes) {
		t.Errorf("summary tables = %#v, want committed counts", summary.Tables)
	}
	if summary.Associations != len(f.links) {
		t.Errorf("summary associations = %d, want %d", summary.Associations, len(f.links))
	}

	// The PostgreSQL transaction committed despite the post-commit errors.
	got := readPGData(t, dsn)
	want := f.old
	want.NoteTags = make([]oldNoteTag, 0, len(f.links))
	for _, link := range f.links {
		want.NoteTags = append(want.NoteTags, oldNoteTag{UserID: link.UserID, NoteID: link.NoteID, TagID: link.TagID})
	}
	assertOldDataEqual(t, want, got)
	if _, err := os.Stat(filepath.Join(f.dir, "notebook.db")); err != nil {
		t.Errorf("old database touched despite injected archive failure: %v", err)
	}
}

func TestRunRefusesNonEmptyTargetWithoutSideEffects(t *testing.T) {
	f := newFixture(t)
	f.seed(t, 7)
	beforeFiles := snapshotNoteFiles(t, f.dir)
	beforeDB := oldDBBytes(t, f.dir)
	dsn := testpg.DSN(t)

	db, err := store.Open(dsn)
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	if err := db.Migrate(); err != nil {
		t.Fatalf("migrate postgres: %v", err)
	}
	if _, err := db.Exec(context.Background(), `INSERT INTO settings (key, value) VALUES ('existing', 'keep')`); err != nil {
		t.Fatalf("seed target row: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close postgres: %v", err)
	}

	_, err = Run(context.Background(), config.Config{DataDir: f.dir, DatabaseURL: dsn})
	if err == nil || !strings.Contains(err.Error(), "target database is not empty") {
		t.Fatalf("Run error = %v, want non-empty target refusal", err)
	}
	if !reflect.DeepEqual(beforeFiles, snapshotNoteFiles(t, f.dir)) {
		t.Errorf("note files changed after non-empty target refusal")
	}
	assertOldDBPending(t, f.dir, beforeDB)

	db, err = store.Open(dsn)
	if err != nil {
		t.Fatalf("reopen postgres: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	for _, table := range tableNames {
		var count int
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&count); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		want := 0
		if table == "settings" {
			want = 1
		}
		if count != want {
			t.Errorf("target table %s has %d rows, want %d", table, count, want)
		}
	}
	var value string
	if err := db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = 'existing'`).Scan(&value); err != nil {
		t.Fatalf("read existing setting: %v", err)
	}
	if value != "keep" {
		t.Errorf("existing setting changed to %q", value)
	}
}

func TestRunRejectsBadOldSchemaVersion(t *testing.T) {
	for _, version := range []int{6, 8} {
		t.Run(fmt.Sprintf("version_%d", version), func(t *testing.T) {
			f := newFixture(t)
			f.seed(t, version)
			beforeFiles := snapshotNoteFiles(t, f.dir)
			beforeDB := oldDBBytes(t, f.dir)
			dsn := testpg.DSN(t)

			_, err := Run(context.Background(), config.Config{DataDir: f.dir, DatabaseURL: dsn})
			if err == nil {
				t.Fatal("Run succeeded, want user_version error")
			}
			if !strings.Contains(err.Error(), fmt.Sprintf("schema version %d", version)) || !strings.Contains(err.Error(), "old binary") {
				t.Errorf("Run error = %q, want schema version and old binary guidance", err)
			}
			if !reflect.DeepEqual(beforeFiles, snapshotNoteFiles(t, f.dir)) {
				t.Errorf("note files changed after user_version refusal")
			}
			assertOldDBPending(t, f.dir, beforeDB)
		})
	}
}

func assertStructuralFailure(t *testing.T, setup func(*fixture), wantSubstrings ...string) {
	t.Helper()
	f := newFixture(t)
	setup(f)
	f.seed(t, 7)
	beforeFiles := snapshotNoteFiles(t, f.dir)
	beforeDB := oldDBBytes(t, f.dir)
	dsn := testpg.DSN(t)

	summary, err := Run(context.Background(), config.Config{DataDir: f.dir, DatabaseURL: dsn})
	if err == nil {
		t.Fatalf("Run succeeded, want structural error; summary=%+v", summary)
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Run error = %q, want substring %q", err, want)
		}
	}
	if !reflect.DeepEqual(summary, Summary{}) {
		t.Errorf("failed Run returned summary %+v, want zero value", summary)
	}
	if !reflect.DeepEqual(beforeFiles, snapshotNoteFiles(t, f.dir)) {
		t.Errorf("note files changed after structural error")
	}
	assertOldDBPending(t, f.dir, beforeDB)
	assertPGEmpy(t, dsn)
}

func TestRunStructuralErrorsRollBack(t *testing.T) {
	t.Run("invalid_tag_ids", func(t *testing.T) {
		assertStructuralFailure(t, func(f *fixture) {
			nf := f.file(f.nKnown)
			if nf == nil {
				t.Fatal("missing known fixture file")
			}
			nf.tagIDs = nil
			nf.rawLegacy = "tagIds: nope\n"
		}, "tagIds")
	})

	t.Run("malformed_note_file", func(t *testing.T) {
		badID := note.NewID()
		assertStructuralFailure(t, func(f *fixture) {
			f.files = append(f.files, noteFixture{
				doc:      note.Doc{Front: note.Front{ID: badID, Title: "Broken", Owner: f.alice, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(), Revision: 1}},
				rawBytes: []byte("this is not a note\n"),
			})
		}, "parse note file")
	})

	t.Run("file_without_old_notes_row", func(t *testing.T) {
		orphanID := note.NewID()
		assertStructuralFailure(t, func(f *fixture) {
			f.files = append(f.files, noteFixture{
				doc: note.Doc{Front: note.Front{
					ID: orphanID, Title: "Orphan", Owner: f.alice,
					CreatedAt: time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC),
					UpdatedAt: time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC), Revision: 1,
				}},
				tagIDs: []string{f.tWork},
			})
		}, orphanID, "no notes row")
	})

	t.Run("owner_mismatch", func(t *testing.T) {
		assertStructuralFailure(t, func(f *fixture) {
			nf := f.file(f.nKnown)
			if nf == nil {
				t.Fatal("missing known fixture file")
			}
			nf.doc.Front.Owner = f.bob
			nf.pathUser = f.bob
		}, "belongs to", "old notes row")
	})

	t.Run("duplicate_note_id", func(t *testing.T) {
		assertStructuralFailure(t, func(f *fixture) {
			nf := f.file(f.nKnown)
			if nf == nil {
				t.Fatal("missing known fixture file")
			}
			dup := *nf
			dup.trash = true
			dup.tagIDs = nil
			f.files = append(f.files, dup)
		}, "appears in both")
	})
}

func readPGData(t *testing.T, dsn string) oldData {
	t.Helper()
	db, err := store.Open(dsn)
	if err != nil {
		t.Fatalf("open postgres: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	var out oldData

	rows, err := db.QueryContext(ctx, `SELECT id, username, pass_hash, role, disabled, created_at, last_login_at FROM users ORDER BY id`)
	if err != nil {
		t.Fatalf("pg users: %v", err)
	}
	for rows.Next() {
		var (
			r         oldUser
			disabled  bool
			createdAt time.Time
			lastLogin sql.NullTime
		)
		if err := rows.Scan(&r.ID, &r.Username, &r.PassHash, &r.Role, &disabled, &createdAt, &lastLogin); err != nil {
			t.Fatalf("scan pg users: %v", err)
		}
		r.Disabled = disabled
		r.CreatedAt = createdAt.UTC()
		if lastLogin.Valid {
			v := lastLogin.Time.UTC()
			r.LastLoginAt = &v
		}
		out.Users = append(out.Users, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("pg users rows: %v", err)
	}
	rows.Close()

	rows, err = db.QueryContext(ctx, `SELECT id, user_id, created_at, expires_at, ua FROM sessions ORDER BY id`)
	if err != nil {
		t.Fatalf("pg sessions: %v", err)
	}
	for rows.Next() {
		var (
			r                    oldSession
			createdAt, expiresAt time.Time
		)
		if err := rows.Scan(&r.ID, &r.UserID, &createdAt, &expiresAt, &r.UA); err != nil {
			t.Fatalf("scan pg sessions: %v", err)
		}
		r.CreatedAt = createdAt.UTC()
		r.ExpiresAt = expiresAt.UTC()
		out.Sessions = append(out.Sessions, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("pg sessions rows: %v", err)
	}
	rows.Close()

	rows, err = db.QueryContext(ctx, `SELECT id, actor_id, action, target_id, at FROM audit_log ORDER BY id`)
	if err != nil {
		t.Fatalf("pg audit_log: %v", err)
	}
	for rows.Next() {
		var (
			r  oldAuditEntry
			at time.Time
		)
		if err := rows.Scan(&r.ID, &r.ActorID, &r.Action, &r.TargetID, &at); err != nil {
			t.Fatalf("scan pg audit_log: %v", err)
		}
		r.At = at.UTC()
		out.AuditLog = append(out.AuditLog, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("pg audit_log rows: %v", err)
	}
	rows.Close()

	rows, err = db.QueryContext(ctx, `SELECT id, user_id, title, created_at, updated_at, revision, body_text, rendered_revision, render_status, render_error, render_started_at, deleted_at, size_bytes, has_mermaid FROM notes ORDER BY id`)
	if err != nil {
		t.Fatalf("pg notes: %v", err)
	}
	for rows.Next() {
		var (
			r                          oldNote
			createdAt, updatedAt       time.Time
			renderedRevision           sql.NullInt64
			renderError                sql.NullString
			renderStartedAt, deletedAt sql.NullTime
			mermaid                    bool
		)
		if err := rows.Scan(&r.ID, &r.UserID, &r.Title, &createdAt, &updatedAt, &r.Revision, &r.BodyText, &renderedRevision, &r.RenderStatus, &renderError, &renderStartedAt, &deletedAt, &r.SizeBytes, &mermaid); err != nil {
			t.Fatalf("scan pg notes: %v", err)
		}
		r.CreatedAt = createdAt.UTC()
		r.UpdatedAt = updatedAt.UTC()
		if renderedRevision.Valid {
			v := int(renderedRevision.Int64)
			r.RenderedRevision = &v
		}
		if renderError.Valid {
			v := renderError.String
			r.RenderError = &v
		}
		if renderStartedAt.Valid {
			v := renderStartedAt.Time.UTC()
			r.RenderStartedAt = &v
		}
		if deletedAt.Valid {
			v := deletedAt.Time.UTC()
			r.DeletedAt = &v
		}
		r.HasMermaid = mermaid
		out.Notes = append(out.Notes, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("pg notes rows: %v", err)
	}
	rows.Close()

	rows, err = db.QueryContext(ctx, `SELECT id, user_id, name, token_hash, prefix, created_at, last_used_at, revoked_at FROM api_tokens ORDER BY id`)
	if err != nil {
		t.Fatalf("pg api_tokens: %v", err)
	}
	for rows.Next() {
		var (
			r                     oldAPIToken
			createdAt             time.Time
			lastUsedAt, revokedAt sql.NullTime
		)
		if err := rows.Scan(&r.ID, &r.UserID, &r.Name, &r.TokenHash, &r.Prefix, &createdAt, &lastUsedAt, &revokedAt); err != nil {
			t.Fatalf("scan pg api_tokens: %v", err)
		}
		r.CreatedAt = createdAt.UTC()
		if lastUsedAt.Valid {
			v := lastUsedAt.Time.UTC()
			r.LastUsedAt = &v
		}
		if revokedAt.Valid {
			v := revokedAt.Time.UTC()
			r.RevokedAt = &v
		}
		out.APITokens = append(out.APITokens, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("pg api_tokens rows: %v", err)
	}
	rows.Close()

	rows, err = db.QueryContext(ctx, `SELECT id, user_id, note_id, token_hash, created_at, expires_at, revoked_at FROM share_links ORDER BY id`)
	if err != nil {
		t.Fatalf("pg share_links: %v", err)
	}
	for rows.Next() {
		var (
			r                    oldShareLink
			createdAt, expiresAt time.Time
			revokedAt            sql.NullTime
		)
		if err := rows.Scan(&r.ID, &r.UserID, &r.NoteID, &r.TokenHash, &createdAt, &expiresAt, &revokedAt); err != nil {
			t.Fatalf("scan pg share_links: %v", err)
		}
		r.CreatedAt = createdAt.UTC()
		r.ExpiresAt = expiresAt.UTC()
		if revokedAt.Valid {
			v := revokedAt.Time.UTC()
			r.RevokedAt = &v
		}
		out.ShareLinks = append(out.ShareLinks, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("pg share_links rows: %v", err)
	}
	rows.Close()

	rows, err = db.QueryContext(ctx, `SELECT id, user_id, name, name_key FROM tags ORDER BY id`)
	if err != nil {
		t.Fatalf("pg tags: %v", err)
	}
	for rows.Next() {
		var r oldTag
		if err := rows.Scan(&r.ID, &r.UserID, &r.Name, &r.NameKey); err != nil {
			t.Fatalf("scan pg tags: %v", err)
		}
		out.Tags = append(out.Tags, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("pg tags rows: %v", err)
	}
	rows.Close()

	rows, err = db.QueryContext(ctx, `SELECT user_id, note_id, tag_id FROM note_tags ORDER BY user_id, note_id, tag_id`)
	if err != nil {
		t.Fatalf("pg note_tags: %v", err)
	}
	for rows.Next() {
		var r oldNoteTag
		if err := rows.Scan(&r.UserID, &r.NoteID, &r.TagID); err != nil {
			t.Fatalf("scan pg note_tags: %v", err)
		}
		out.NoteTags = append(out.NoteTags, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("pg note_tags rows: %v", err)
	}
	rows.Close()

	rows, err = db.QueryContext(ctx, `SELECT id, user_id, tag_id, token_hash, created_at, expires_at, revoked_at FROM tag_share_links ORDER BY id`)
	if err != nil {
		t.Fatalf("pg tag_share_links: %v", err)
	}
	for rows.Next() {
		var (
			r                    oldTagShareLink
			createdAt            time.Time
			expiresAt, revokedAt sql.NullTime
		)
		if err := rows.Scan(&r.ID, &r.UserID, &r.TagID, &r.TokenHash, &createdAt, &expiresAt, &revokedAt); err != nil {
			t.Fatalf("scan pg tag_share_links: %v", err)
		}
		r.CreatedAt = createdAt.UTC()
		if expiresAt.Valid {
			v := expiresAt.Time.UTC()
			r.ExpiresAt = &v
		}
		if revokedAt.Valid {
			v := revokedAt.Time.UTC()
			r.RevokedAt = &v
		}
		out.TagShareLinks = append(out.TagShareLinks, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("pg tag_share_links rows: %v", err)
	}
	rows.Close()

	rows, err = db.QueryContext(ctx, `SELECT key, value FROM settings ORDER BY key`)
	if err != nil {
		t.Fatalf("pg settings: %v", err)
	}
	for rows.Next() {
		var r oldSetting
		if err := rows.Scan(&r.Key, &r.Value); err != nil {
			t.Fatalf("scan pg settings: %v", err)
		}
		out.Settings = append(out.Settings, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("pg settings rows: %v", err)
	}
	rows.Close()

	return out
}

func assertOldDataEqual(t *testing.T, want, got oldData) {
	t.Helper()
	checks := []struct {
		name string
		want any
		got  any
	}{
		{"users", want.Users, got.Users},
		{"sessions", want.Sessions, got.Sessions},
		{"audit_log", want.AuditLog, got.AuditLog},
		{"notes", want.Notes, got.Notes},
		{"api_tokens", want.APITokens, got.APITokens},
		{"share_links", want.ShareLinks, got.ShareLinks},
		{"tags", want.Tags, got.Tags},
		{"note_tags", want.NoteTags, got.NoteTags},
		{"tag_share_links", want.TagShareLinks, got.TagShareLinks},
		{"settings", want.Settings, got.Settings},
	}
	for _, check := range checks {
		if !reflect.DeepEqual(check.want, check.got) {
			t.Errorf("%s mismatch:\nwant: %#v\ngot:  %#v", check.name, check.want, check.got)
		}
	}
}
