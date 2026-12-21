package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"notebook/internal/config"
	"notebook/internal/datalock"
	"notebook/internal/note"
	"notebook/internal/reindex"
	"notebook/internal/store"
)

const testUser = "u-0123456789abcdef"

func t0() time.Time { return time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC) }

func openTestDB(t *testing.T, dir string) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(dir, "notebook.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}
	return db
}

func writeTestNote(t *testing.T, dataDir, id string, rev int, deleted *time.Time, body string, tagIDs ...string) string {
	t.Helper()
	var (
		dir string
		err error
	)
	if deleted == nil {
		dir, err = note.NoteDir(dataDir, testUser, id)
	} else {
		dir, err = note.TrashDir(dataDir, testUser, id)
	}
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "note.md")
	doc := note.Doc{Front: note.Front{
		ID: id, Title: "标题", Owner: testUser,
		CreatedAt: t0(), UpdatedAt: t0().Add(time.Duration(rev) * time.Minute),
		Revision: rev, DeletedAt: deleted, TagIDs: tagIDs,
	}, Body: body}
	if _, err := note.WriteAtomic(path, doc); err != nil {
		t.Fatal(err)
	}
	return path
}

// newDataset builds a data directory with one live note (and an asset), one
// trashed note, and a migrated index, then closes the database.
func newDataset(t *testing.T) (string, []string) {
	t.Helper()
	dir := t.TempDir()
	db := openTestDB(t, dir)
	liveID := note.NewID()
	trashID := note.NewID()
	livePath := writeTestNote(t, dir, liveID, 2, nil, "# 标题\n\n正文 **bold**\n\n```mermaid\ngraph TD;\n```\n")
	asset := filepath.Join(filepath.Dir(livePath), "assets", "a.txt")
	if err := os.MkdirAll(filepath.Dir(asset), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(asset, []byte("asset"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeTestNote(t, dir, trashID, 3, ptrTime(t0().Add(-48*time.Hour)), "trashed")
	if _, err := reindex.Run(context.Background(), dir, db); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return dir, []string{livePath, asset}
}

func ptrTime(t time.Time) *time.Time { return &t }

func TestCreateWritesVerifiedSnapshot(t *testing.T) {
	dir, _ := newDataset(t)
	snap, err := Create(context.Background(), config.Config{DataDir: dir})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if !strings.HasPrefix(snap.Path, filepath.Join(dir, "backups")) {
		t.Fatalf("snapshot path = %q", snap.Path)
	}
	if snap.Manifest.Counts.Notes != 1 || snap.Manifest.Counts.Trashed != 1 {
		t.Fatalf("counts = %+v", snap.Manifest.Counts)
	}
	for _, name := range []string{dbMemberName, notesMemberName} {
		m, ok := snap.Manifest.Members[name]
		if !ok {
			t.Fatalf("manifest missing member %s", name)
		}
		if m.Size == 0 || len(m.SHA256) != 64 {
			t.Fatalf("member %s = %+v", name, m)
		}
		info, err := os.Stat(filepath.Join(snap.Path, name))
		if err != nil || info.Size() != m.Size {
			t.Fatalf("member %s file size mismatch: %v", name, err)
		}
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "..", filepath.Base(dir), dbMemberName)); err == nil && len(raw) == 0 {
		t.Fatal("empty database")
	}
}

func TestRestoreRoundTripsNotes(t *testing.T) {
	ctx := context.Background()
	dir, originals := newDataset(t)
	liveBytes, err := os.ReadFile(originals[0])
	if err != nil {
		t.Fatal(err)
	}
	assetBytes, err := os.ReadFile(originals[1])
	if err != nil {
		t.Fatal(err)
	}
	snap, err := Create(ctx, config.Config{DataDir: dir})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	target := t.TempDir()
	if err := Restore(ctx, config.Config{DataDir: target}, snap.Path); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	restored := filepath.Join(target, "notes", testUser, filepath.Base(filepath.Dir(originals[0])), "note.md")
	got, err := os.ReadFile(restored)
	if err != nil {
		t.Fatalf("read restored note: %v", err)
	}
	if !bytes.Equal(got, liveBytes) {
		t.Fatalf("restored note bytes differ\n got: %q\nwant: %q", got, liveBytes)
	}
	asset, err := os.ReadFile(filepath.Join(filepath.Dir(restored), "assets", "a.txt"))
	if err != nil || !bytes.Equal(asset, assetBytes) {
		t.Fatalf("restored asset = %q, %v", asset, err)
	}
	// The installed tree must look like a live data directory: the snapshot
	// members and journals are staging artifacts.
	for _, unwanted := range []string{notesMemberName, dbMemberName + "-wal", dbMemberName + "-shm"} {
		if _, err := os.Stat(filepath.Join(target, unwanted)); !os.IsNotExist(err) {
			t.Fatalf("restored data directory contains %s (stat error %v)", unwanted, err)
		}
	}

	db := openTestDB(t, target)
	defer db.Close()
	id := filepath.Base(filepath.Dir(restored))
	row, err := db.NoteByID(ctx, id)
	if err != nil {
		t.Fatalf("restored index row: %v", err)
	}
	if row.Revision != 2 || row.DeletedAt != nil || !row.HasMermaid {
		t.Fatalf("restored row = %+v", row)
	}
	// The trash directory is intentionally not in the archive, so reindex
	// removes the dangling trashed row: the index follows the files.
	rows, err := db.AllNotes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("restored rows = %d, want 1", len(rows))
	}
}

func TestRestoreRefusesTamperedMember(t *testing.T) {
	ctx := context.Background()
	dir, _ := newDataset(t)
	snap, err := Create(ctx, config.Config{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	// Work on a copy so the original snapshot stays valid for other tests.
	tampered := filepath.Join(t.TempDir(), filepath.Base(snap.Path))
	copyDir(t, snap.Path, tampered)
	member := filepath.Join(tampered, notesMemberName)
	f, err := os.OpenFile(member, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte{0x00}, 8); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(t.TempDir(), "fresh")
	err = Restore(ctx, config.Config{DataDir: target}, tampered)
	if err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("Restore tampered error = %v, want sha256 mismatch", err)
	}
	if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
		t.Fatalf("tampered restore created live data: %v", statErr)
	}
}

// maliciousSnapshot builds a snapshot whose note archive contains a member
// escaping the data directory. Member digests are correct, so it fails only at
// extraction time, after staging has begun.
func maliciousSnapshot(t *testing.T) string {
	t.Helper()
	snapDir := filepath.Join(t.TempDir(), "snap")
	if err := os.MkdirAll(snapDir, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(snapDir, dbMemberName))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := writeMaliciousArchive(filepath.Join(snapDir, notesMemberName)); err != nil {
		t.Fatal(err)
	}
	members := map[string]Member{}
	for _, name := range []string{dbMemberName, notesMemberName} {
		m, err := describeMember(filepath.Join(snapDir, name))
		if err != nil {
			t.Fatal(err)
		}
		members[name] = m
	}
	if err := writeManifest(filepath.Join(snapDir, manifestName), Manifest{
		CreatedAt: t0(), ToolVersion: "test", Members: members,
	}); err != nil {
		t.Fatal(err)
	}
	return snapDir
}

func TestRestoreRejectsTraversalMember(t *testing.T) {
	ctx := context.Background()
	snapDir := maliciousSnapshot(t)
	parent := t.TempDir()
	target := filepath.Join(parent, "data")
	err := Restore(ctx, config.Config{DataDir: target}, snapDir)
	if err == nil || !strings.Contains(err.Error(), "unsafe member") {
		t.Fatalf("Restore traversal error = %v, want unsafe member", err)
	}
	if _, statErr := os.Stat(filepath.Join(parent, "evil")); !os.IsNotExist(statErr) {
		t.Fatalf("archive escaped the data dir: %v", statErr)
	}
}

func TestRestoreRefusesNonEmptyWithoutForce(t *testing.T) {
	ctx := context.Background()
	dir, _ := newDataset(t)
	snap, err := Create(ctx, config.Config{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	if err := os.WriteFile(filepath.Join(target, "keep.txt"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Restore(ctx, config.Config{DataDir: target}, snap.Path); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("Restore non-empty error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, "keep.txt")); err != nil {
		t.Fatalf("refused restore touched data: %v", err)
	}
	if err := RestoreWithOptions(ctx, config.Config{DataDir: target}, snap.Path, RestoreOptions{Force: true}); err != nil {
		t.Fatalf("forced Restore: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, "notebook.db")); err != nil {
		t.Fatalf("forced restore missing db: %v", err)
	}
}

func TestPurgeRemovesOnlyOldTrash(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db := openTestDB(t, dir)
	oldID := note.NewID()
	newID := note.NewID()
	liveID := note.NewID()
	writeTestNote(t, dir, oldID, 2, ptrTime(time.Now().UTC().Add(-48*time.Hour)), "old")
	writeTestNote(t, dir, newID, 2, ptrTime(time.Now().UTC().Add(-time.Hour)), "new")
	writeTestNote(t, dir, liveID, 1, nil, "live")
	if _, err := reindex.Run(ctx, dir, db); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := Purge(ctx, config.Config{DataDir: dir}, 24*time.Hour)
	if err != nil {
		t.Fatalf("Purge: %v", err)
	}
	if st.Notes != 1 {
		t.Fatalf("purged notes = %d, want 1", st.Notes)
	}
	oldDir, _ := note.TrashDir(dir, testUser, oldID)
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatalf("old trash dir survived: %v", err)
	}
	for _, id := range []string{newID, liveID} {
		if id == newID {
			p, _ := note.TrashDir(dir, testUser, newID)
			if _, err := os.Stat(filepath.Join(p, "note.md")); err != nil {
				t.Fatalf("new trash removed: %v", err)
			}
		}
	}
	db = openTestDB(t, dir)
	defer db.Close()
	if _, err := db.NoteByID(ctx, oldID); err == nil {
		t.Fatal("old trash row survived purge")
	}
	for _, id := range []string{newID, liveID} {
		if _, err := db.NoteByID(ctx, id); err != nil {
			t.Fatalf("row %s missing after purge: %v", id, err)
		}
	}
}

func TestPruneKeepsNewestSnapshots(t *testing.T) {
	dataDir := t.TempDir()
	backups := filepath.Join(dataDir, "backups")
	for i := 0; i < keepSnapshots+3; i++ {
		name := time.Date(2026, 1, 1, 0, i, 0, 0, time.UTC).Format("20060102T150405Z")
		if err := os.MkdirAll(filepath.Join(backups, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := prune(dataDir, keepSnapshots, ""); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(backups)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != keepSnapshots {
		t.Fatalf("kept %d snapshots, want %d", len(entries), keepSnapshots)
	}
}

// TestCreateNeverPrunesTheSnapshotItJustWrote is review item 1. Snapshot
// directory names have second resolution and a freed name is reused, so the
// newest snapshot can carry the lexically smallest name. This test reproduces
// that: seventeen creates in one second free the bare timestamp name (pruning
// the oldest), the next create reuses it, and prune must not delete it again.
func TestCreateNeverPrunesTheSnapshotItJustWrote(t *testing.T) {
	dir, _ := newDataset(t)
	fixed := t0()
	origNow := nowFunc
	nowFunc = func() time.Time { return fixed }
	t.Cleanup(func() { nowFunc = origNow })

	backups := filepath.Join(dir, "backups")
	var snaps []Snapshot
	for i := 0; i < keepSnapshots+3; i++ {
		snap, err := Create(context.Background(), config.Config{DataDir: dir})
		if err != nil {
			t.Fatalf("Create #%d: %v", i, err)
		}
		snaps = append(snaps, snap)
	}

	last := snaps[len(snaps)-1]
	base := fixed.Format("20060102T150405Z")
	if got := filepath.Base(last.Path); got != base {
		t.Fatalf("last snapshot dir = %q, want the reused %q", got, base)
	}
	if _, err := os.Stat(filepath.Join(last.Path, dbMemberName)); err != nil {
		t.Fatalf("the printed snapshot was pruned: %v", err)
	}
	entries, err := os.ReadDir(backups)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != keepSnapshots+1 {
		t.Fatalf("kept %d snapshots, want %d", len(entries), keepSnapshots+1)
	}
	// The 14 most recent earlier snapshots are still there; only the two oldest
	// were retired.
	for _, snap := range snaps[2 : len(snaps)-1] {
		if _, err := os.Stat(filepath.Join(snap.Path, dbMemberName)); err != nil {
			t.Fatalf("recent snapshot %s vanished: %v", filepath.Base(snap.Path), err)
		}
	}
	if _, err := os.Stat(filepath.Join(snaps[1].Path, dbMemberName)); !os.IsNotExist(err) {
		t.Fatalf("the oldest snapshot %s survived: %v", filepath.Base(snaps[1].Path), err)
	}
}

// TestPurgeSkipsNoteRestoredAfterScan is review item 4: Purge removes the row
// with a compare-and-set on the deleted_at it observed, so a note restored
// between the scan and the delete keeps its row and its directory.
func TestPurgeSkipsNoteRestoredAfterScan(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db := openTestDB(t, dir)
	id := note.NewID()
	trashPath := writeTestNote(t, dir, id, 2, ptrTime(time.Now().UTC().Add(-48*time.Hour)), "trashed")
	if _, err := reindex.Run(ctx, dir, db); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	liveDir, err := note.NoteDir(dir, testUser, id)
	if err != nil {
		t.Fatal(err)
	}

	origHook := purgeHookAfterScan
	t.Cleanup(func() { purgeHookAfterScan = origHook })
	purgeHookAfterScan = func() {
		// A restore lands between the scan and the per-row delete: the note moves
		// back into the live tree and deleted_at is cleared.
		if err := os.MkdirAll(filepath.Dir(liveDir), 0o700); err != nil {
			t.Error(err)
			return
		}
		if err := os.Rename(filepath.Dir(trashPath), liveDir); err != nil {
			t.Error(err)
			return
		}
		restored, err := store.Open(filepath.Join(dir, "notebook.db"))
		if err != nil {
			t.Error(err)
			return
		}
		defer restored.Close()
		if _, err := restored.Exec(ctx, "UPDATE notes SET deleted_at = NULL WHERE id = ?", id); err != nil {
			t.Error(err)
		}
	}

	st, err := Purge(ctx, config.Config{DataDir: dir}, 24*time.Hour)
	if err != nil {
		t.Fatalf("Purge: %v", err)
	}
	if st.Notes != 0 || st.Files != 0 {
		t.Fatalf("purge removed a restored note: %+v", st)
	}
	if _, err := os.Stat(filepath.Join(liveDir, "note.md")); err != nil {
		t.Fatalf("restored note directory was removed: %v", err)
	}
	db = openTestDB(t, dir)
	defer db.Close()
	row, err := db.NoteByID(ctx, id)
	if err != nil {
		t.Fatalf("restored row was deleted: %v", err)
	}
	if row.DeletedAt != nil {
		t.Fatalf("deleted_at = %v, want nil", row.DeletedAt)
	}
}

// TestRestoreFailureLeavesTargetRetryable is review item 7: the replacement is
// assembled and verified in a staging directory, so a failing restore creates
// nothing at the target and the retry does not need -force.
func TestRestoreFailureLeavesTargetRetryable(t *testing.T) {
	ctx := context.Background()
	bad := maliciousSnapshot(t)
	parent := t.TempDir()
	target := filepath.Join(parent, "data")
	err := Restore(ctx, config.Config{DataDir: target}, bad)
	if err == nil || !strings.Contains(err.Error(), "unsafe member") {
		t.Fatalf("restore of traversal snapshot = %v, want unsafe member", err)
	}
	if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
		t.Fatalf("failed restore left %s behind: %v", target, statErr)
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		t.Fatalf("failed restore left %s behind", e.Name())
	}

	goodDir, _ := newDataset(t)
	good, err := Create(ctx, config.Config{DataDir: goodDir})
	if err != nil {
		t.Fatal(err)
	}
	if err := Restore(ctx, config.Config{DataDir: target}, good.Path); err != nil {
		t.Fatalf("retry without -force: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, dbMemberName)); err != nil {
		t.Fatalf("retried restore missing database: %v", err)
	}
}

// TestRestoreRefusesLiveDataDirectory is review item 2 at package level: a
// directory another notebook process holds is refused instead of swapped out
// from under it.
func TestRestoreRefusesLiveDataDirectory(t *testing.T) {
	ctx := context.Background()
	dir, _ := newDataset(t)
	snap, err := Create(ctx, config.Config{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	lock, err := datalock.Acquire(dir)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer lock.Close()
	err = RestoreWithOptions(ctx, config.Config{DataDir: dir}, snap.Path, RestoreOptions{Force: true})
	if err == nil || !errors.Is(err, datalock.ErrLocked) {
		t.Fatalf("restore of a locked data dir = %v, want ErrLocked", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "notes")); err != nil {
		t.Fatalf("refused restore touched the live tree: %v", err)
	}
}

func copyDir(t *testing.T, src, dst string) {
	t.Helper()
	if err := os.MkdirAll(dst, 0o700); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		if err := copyFileSync(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name())); err != nil {
			t.Fatal(err)
		}
	}
}

func writeMaliciousArchive(path string) error {
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf)
	if err != nil {
		return err
	}
	tw := tar.NewWriter(zw)
	body := []byte("pwned")
	if err := tw.WriteHeader(&tar.Header{
		Name: "../evil", Mode: 0o600, Size: int64(len(body)), Typeflag: tar.TypeReg,
	}); err != nil {
		return err
	}
	if _, err := tw.Write(body); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	return os.WriteFile(path, buf.Bytes(), 0o600)
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}

func tagShareHash(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// TestSnapshotRestoreTagShares proves tags and note relations survive a
// snapshot restore, every collection link stored in the snapshot is revoked
// before activation (including long links), single-note shares are untouched,
// and reindexing never revokes or revives collection links.
func TestSnapshotRestoreTagShares(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db := openTestDB(t, dir)
	if err := db.CreateUser(ctx, store.User{ID: testUser, Username: "testuser", Hash: "x", Role: store.RoleUser}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	work, err := db.CreateTag(ctx, testUser, "Work")
	if err != nil {
		t.Fatalf("CreateTag Work: %v", err)
	}
	home, err := db.CreateTag(ctx, testUser, "Home")
	if err != nil {
		t.Fatalf("CreateTag Home: %v", err)
	}
	liveID := note.NewID()
	writeTestNote(t, dir, liveID, 1, nil, "live", work.ID)
	otherID := note.NewID()
	writeTestNote(t, dir, otherID, 1, nil, "other", home.ID)
	if _, err := reindex.Run(ctx, dir, db); err != nil {
		t.Fatalf("reindex: %v", err)
	}
	row, err := db.NoteByID(ctx, liveID)
	if err != nil {
		t.Fatalf("NoteByID live: %v", err)
	}
	if len(row.TagIDs) != 1 || row.TagIDs[0] != work.ID {
		t.Fatalf("live note tags = %v, want [%s]", row.TagIDs, work.ID)
	}

	now := time.Now().UTC()
	workHash := tagShareHash("work-collection-token")
	homeHash := tagShareHash("home-collection-token")
	if _, err := db.CreateTagShare(ctx, testUser, work.ID, workHash, now, nil); err != nil {
		t.Fatalf("CreateTagShare work: %v", err)
	}
	if _, err := db.CreateTagShare(ctx, testUser, home.ID, homeHash, now, ptrTime(now.Add(30*time.Minute))); err != nil {
		t.Fatalf("CreateTagShare home: %v", err)
	}
	rawSingle, single, err := db.CreateShareLink(ctx, testUser, liveID, store.ShareTTL)
	if err != nil {
		t.Fatalf("CreateShareLink: %v", err)
	}

	// A reindex over the same tree must not revoke collection links.
	if _, err := reindex.Run(ctx, dir, db); err != nil {
		t.Fatalf("second reindex: %v", err)
	}
	for _, hash := range []string{workHash, homeHash} {
		if _, err := db.ResolveTagShare(ctx, hash, time.Now().UTC()); err != nil {
			t.Fatalf("reindex revoked collection link: %v", err)
		}
	}
	row, err = db.NoteByID(ctx, liveID)
	if err != nil || len(row.TagIDs) != 1 || row.TagIDs[0] != work.ID {
		t.Fatalf("reindex lost note tags: %+v, %v", row, err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close source db: %v", err)
	}

	snap, err := Create(ctx, config.Config{DataDir: dir})
	if err != nil {
		t.Fatalf("Create snapshot: %v", err)
	}
	target := t.TempDir()
	if err := Restore(ctx, config.Config{DataDir: target}, snap.Path); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	restored := openTestDB(t, target)
	defer restored.Close()

	// Tag definitions and note relations are preserved.
	tags, err := restored.ListTags(ctx, testUser, "")
	if err != nil {
		t.Fatalf("ListTags after restore: %v", err)
	}
	tagNames := map[string]string{}
	for _, tag := range tags {
		tagNames[tag.ID] = tag.Name
	}
	if len(tags) != 2 || tagNames[work.ID] != "Work" || tagNames[home.ID] != "Home" {
		t.Fatalf("restored tags = %+v", tags)
	}
	row, err = restored.NoteByID(ctx, liveID)
	if err != nil || len(row.TagIDs) != 1 || row.TagIDs[0] != work.ID {
		t.Fatalf("restored live note tags = %+v, %v", row, err)
	}
	otherRow, err := restored.NoteByID(ctx, otherID)
	if err != nil || len(otherRow.TagIDs) != 1 || otherRow.TagIDs[0] != home.ID {
		t.Fatalf("restored other note tags = %+v, %v", otherRow, err)
	}

	// Every collection link from the snapshot is revoked before activation,
	// including the long link and the 30m link that has not expired yet.
	for _, hash := range []string{workHash, homeHash} {
		if _, err := restored.ResolveTagShare(ctx, hash, time.Now().UTC()); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("restored collection link %q still resolves: %v", hash, err)
		}
	}
	var active int
	if err := restored.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM tag_share_links WHERE revoked_at IS NULL").Scan(&active); err != nil {
		t.Fatalf("count active tag shares: %v", err)
	}
	if active != 0 {
		t.Fatalf("active tag shares after restore = %d, want 0", active)
	}

	// The single-note share record is unchanged and still resolves.
	var (
		tokenHash string
		revoked   sql.NullString
	)
	if err := restored.QueryRowContext(ctx,
		"SELECT token_hash, revoked_at FROM share_links WHERE id = ?", single.ID).Scan(&tokenHash, &revoked); err != nil {
		t.Fatalf("select single-note share: %v", err)
	}
	if tokenHash != tagShareHash(rawSingle) || revoked.Valid {
		t.Fatalf("single-note share changed: token_hash %q revoked %v", tokenHash, revoked)
	}
	resolved, err := restored.ResolveShareLink(ctx, rawSingle)
	if err != nil {
		t.Fatalf("single-note share after restore: %v", err)
	}
	if resolved.ID != single.ID || resolved.NoteID != liveID {
		t.Fatalf("resolved single-note share = %+v, want %+v", resolved, single)
	}

	// Reindex after restore neither revives the revoked links nor touches the
	// single-note record.
	if _, err := reindex.Run(ctx, target, restored); err != nil {
		t.Fatalf("reindex restored tree: %v", err)
	}
	for _, hash := range []string{workHash, homeHash} {
		if _, err := restored.ResolveTagShare(ctx, hash, time.Now().UTC()); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("reindex revived collection link %q: %v", hash, err)
		}
	}
	if _, err := restored.ResolveShareLink(ctx, rawSingle); err != nil {
		t.Fatalf("reindex revoked single-note share: %v", err)
	}
}
