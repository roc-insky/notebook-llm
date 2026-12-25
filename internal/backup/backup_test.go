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
	"notebook/internal/testpg"
)

const testUser = "u-0123456789abcdef"

func t0() time.Time { return time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC) }

func openTestDB(t *testing.T, dsn string) *store.DB {
	t.Helper()
	db, err := store.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func writeTestNote(t *testing.T, dataDir, id string, rev int, deleted *time.Time, body string) string {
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
		Revision: rev, DeletedAt: deleted,
	}, Body: body}
	if _, err := note.WriteAtomic(path, doc); err != nil {
		t.Fatal(err)
	}
	return path
}

// newDataset builds a data directory with one live note (and an asset), one
// trashed note, and a migrated database in its own test schema, then closes
// the database. It returns the data directory, the schema DSN and the live
// files.
func newDataset(t *testing.T) (string, string, []string) {
	t.Helper()
	dir := t.TempDir()
	dsn := testpg.DSN(t)
	db := openTestDB(t, dsn)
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
	return dir, dsn, []string{livePath, asset}
}

func ptrTime(t time.Time) *time.Time { return &t }

func TestCreateWritesVerifiedSnapshot(t *testing.T) {
	dir, dsn, _ := newDataset(t)
	snap, err := Create(context.Background(), config.Config{DataDir: dir, DatabaseURL: dsn})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if !strings.HasPrefix(snap.Path, filepath.Join(dir, "backups")) {
		t.Fatalf("snapshot path = %q", snap.Path)
	}
	if snap.Manifest.FormatVersion != manifestFormatVersion {
		t.Fatalf("formatVersion = %d, want %d", snap.Manifest.FormatVersion, manifestFormatVersion)
	}
	if snap.Manifest.SchemaVersion != store.SchemaVersion {
		t.Fatalf("schemaVersion = %d, want %d", snap.Manifest.SchemaVersion, store.SchemaVersion)
	}
	if snap.Manifest.Counts.Notes != 1 || snap.Manifest.Counts.Trashed != 1 {
		t.Fatalf("counts = %+v", snap.Manifest.Counts)
	}
	if len(snap.Manifest.Members) != 2 {
		t.Fatalf("members = %v, want exactly %s and %s", snap.Manifest.Members, dbMemberName, notesMemberName)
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
	if _, err := os.Stat(filepath.Join(snap.Path, manifestName)); err != nil {
		t.Fatalf("manifest file: %v", err)
	}
}

func TestRestoreRoundTripsNotes(t *testing.T) {
	ctx := context.Background()
	dir, dsn, originals := newDataset(t)
	liveBytes, err := os.ReadFile(originals[0])
	if err != nil {
		t.Fatal(err)
	}
	assetBytes, err := os.ReadFile(originals[1])
	if err != nil {
		t.Fatal(err)
	}
	snap, err := Create(ctx, config.Config{DataDir: dir, DatabaseURL: dsn})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	target := t.TempDir()
	if err := Restore(ctx, config.Config{DataDir: target, DatabaseURL: dsn}, snap.Path); err != nil {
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
	// members and the restore SQL are staging artifacts.
	for _, unwanted := range []string{notesMemberName, dbMemberName, "restore.sql"} {
		if _, err := os.Stat(filepath.Join(target, unwanted)); !os.IsNotExist(err) {
			t.Fatalf("restored data directory contains %s (stat error %v)", unwanted, err)
		}
	}

	db := openTestDB(t, dsn)
	defer db.Close()
	id := filepath.Base(filepath.Dir(restored))
	row, err := db.NoteByID(ctx, id)
	if err != nil {
		t.Fatalf("restored index row: %v", err)
	}
	if row.Revision != 2 || row.DeletedAt != nil || !row.HasMermaid {
		t.Fatalf("restored row = %+v", row)
	}
	// The dump restores the whole database, including the trashed note's row.
	// The notes archive only carries the live tree, so that row stays trashed
	// and its directory is absent, as it was before the snapshot.
	var total, trashed int
	if err := db.QueryRowContext(ctx,
		"SELECT count(*), count(*) FILTER (WHERE deleted_at IS NOT NULL) FROM notes").Scan(&total, &trashed); err != nil {
		t.Fatal(err)
	}
	if total != 2 || trashed != 1 {
		t.Fatalf("restored notes total=%d trashed=%d, want 2 and 1", total, trashed)
	}
}

func TestRestoreRefusesTamperedMember(t *testing.T) {
	ctx := context.Background()
	dir, dsn, _ := newDataset(t)
	snap, err := Create(ctx, config.Config{DataDir: dir, DatabaseURL: dsn})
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
	err = Restore(ctx, config.Config{DataDir: target, DatabaseURL: dsn}, tampered)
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
	if err := os.WriteFile(filepath.Join(snapDir, dbMemberName), []byte("not a dump"), 0o600); err != nil {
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
		FormatVersion: manifestFormatVersion, SchemaVersion: store.SchemaVersion,
		CreatedAt: t0(), ToolVersion: "test", Members: members,
	}); err != nil {
		t.Fatal(err)
	}
	return snapDir
}

func TestRestoreRejectsTraversalMember(t *testing.T) {
	ctx := context.Background()
	snapDir := maliciousSnapshot(t)
	dsn := testpg.DSN(t)
	parent := t.TempDir()
	target := filepath.Join(parent, "data")
	err := Restore(ctx, config.Config{DataDir: target, DatabaseURL: dsn}, snapDir)
	if err == nil || !strings.Contains(err.Error(), "unsafe member") {
		t.Fatalf("Restore traversal error = %v, want unsafe member", err)
	}
	if _, statErr := os.Stat(filepath.Join(parent, "evil")); !os.IsNotExist(statErr) {
		t.Fatalf("archive escaped the data dir: %v", statErr)
	}
}

func TestRestoreRefusesNonEmptyWithoutForce(t *testing.T) {
	ctx := context.Background()
	dir, dsn, _ := newDataset(t)
	snap, err := Create(ctx, config.Config{DataDir: dir, DatabaseURL: dsn})
	if err != nil {
		t.Fatal(err)
	}
	target := t.TempDir()
	if err := os.WriteFile(filepath.Join(target, "keep.txt"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Restore(ctx, config.Config{DataDir: target, DatabaseURL: dsn}, snap.Path); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("Restore non-empty error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, "keep.txt")); err != nil {
		t.Fatalf("refused restore touched data: %v", err)
	}
	if err := RestoreWithOptions(ctx, config.Config{DataDir: target, DatabaseURL: dsn}, snap.Path, RestoreOptions{Force: true}); err != nil {
		t.Fatalf("forced Restore: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, "notes")); err != nil {
		t.Fatalf("forced restore missing notes: %v", err)
	}
}

func TestPurgeRemovesOnlyOldTrash(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dsn := testpg.DSN(t)
	db := openTestDB(t, dsn)
	oldID := note.NewID()
	newID := note.NewID()
	liveID := note.NewID()
	writeTestNote(t, dir, oldID, 2, ptrTime(time.Now().UTC().Add(-48*time.Hour)), "old")
	writeTestNote(t, dir, newID, 2, ptrTime(time.Now().UTC().Add(-time.Hour)), "new")
	writeTestNote(t, dir, liveID, 1, nil, "live")
	if _, err := reindex.Run(ctx, dir, db); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateUser(ctx, store.User{ID: testUser, Username: "testuser", Hash: "x", Role: store.RoleUser}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	oldTag, err := db.CreateTag(ctx, testUser, "Old")
	if err != nil {
		t.Fatalf("CreateTag: %v", err)
	}
	if err := db.ReplaceNoteTags(ctx, testUser, oldID, []string{oldTag.ID}); err != nil {
		t.Fatalf("ReplaceNoteTags: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := Purge(ctx, config.Config{DataDir: dir, DatabaseURL: dsn}, 24*time.Hour)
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
	p, _ := note.TrashDir(dir, testUser, newID)
	if _, err := os.Stat(filepath.Join(p, "note.md")); err != nil {
		t.Fatalf("new trash removed: %v", err)
	}
	db = openTestDB(t, dsn)
	defer db.Close()
	if _, err := db.NoteByID(ctx, oldID); err == nil {
		t.Fatal("old trash row survived purge")
	}
	if got, err := db.NoteTagIDs(ctx, testUser, oldID); err != nil || len(got) != 0 {
		t.Fatalf("purged note links = %v, %v; want empty", got, err)
	}
	if got, err := db.NoteTagIDs(ctx, testUser, newID); err != nil || len(got) != 0 {
		t.Fatalf("other note links = %v, %v; want empty", got, err)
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

func TestPruneIgnoresHiddenStagingDirectories(t *testing.T) {
	dataDir := t.TempDir()
	backups := filepath.Join(dataDir, "backups")
	for i := 0; i < keepSnapshots; i++ {
		name := time.Date(2026, 1, 1, 0, i, 0, 0, time.UTC).Format("20060102T150405Z")
		if err := os.MkdirAll(filepath.Join(backups, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// A staging directory left behind by a crashed backup is hidden, holds
	// partial members, and must neither count toward retention nor be pruned.
	staging := filepath.Join(backups, ".staging-crashed")
	if err := os.MkdirAll(staging, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staging, dbMemberName), []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := prune(dataDir, keepSnapshots, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(staging); err != nil {
		t.Fatalf("hidden staging directory was pruned: %v", err)
	}
	entries, err := os.ReadDir(backups)
	if err != nil {
		t.Fatal(err)
	}
	visible := 0
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".") {
			visible++
		}
	}
	if visible != keepSnapshots {
		t.Fatalf("kept %d visible snapshots, want %d", visible, keepSnapshots)
	}
}

func TestCreatePublishFailureLeavesNoFinalSnapshotAndEvictsNothing(t *testing.T) {
	dir, dsn, _ := newDataset(t)
	fixed := t0()
	origNow := nowFunc
	nowFunc = func() time.Time { return fixed }
	t.Cleanup(func() { nowFunc = origNow })

	backups := filepath.Join(dir, "backups")
	var existing []string
	for i := 0; i < keepSnapshots+3; i++ {
		name := time.Date(2025, 1, 1, 0, i, 0, 0, time.UTC).Format("20060102T150405Z")
		p := filepath.Join(backups, name)
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		existing = append(existing, p)
	}

	origHook := snapshotPublishHook
	t.Cleanup(func() { snapshotPublishHook = origHook })
	var observedStage string
	snapshotPublishHook = func(stagingDir string) error {
		observedStage = stagingDir
		if _, err := os.Stat(filepath.Join(stagingDir, manifestName)); err != nil {
			t.Errorf("staging directory lacks manifest before publish: %v", err)
		}
		return errors.New("injected publish failure")
	}

	_, err := Create(context.Background(), config.Config{DataDir: dir, DatabaseURL: dsn})
	if err == nil || !strings.Contains(err.Error(), "injected publish failure") {
		t.Fatalf("Create error = %v, want injected publish failure", err)
	}
	if observedStage == "" || !strings.HasPrefix(filepath.Base(observedStage), ".staging-") {
		t.Fatalf("publish hook observed stage %q, want hidden .staging-*", observedStage)
	}
	finalName := fixed.Format("20060102T150405Z")
	if _, err := os.Stat(filepath.Join(backups, finalName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed create published a final snapshot (stat err=%v)", err)
	}
	if _, err := os.Stat(observedStage); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed create left staging directory behind (stat err=%v)", err)
	}
	entries, err := os.ReadDir(backups)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(existing) {
		t.Fatalf("backups entries after failed create = %d, want %d (no eviction)", len(entries), len(existing))
	}
	for _, p := range existing {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("existing backup %s evicted by failed create: %v", filepath.Base(p), err)
		}
	}
}

func TestCreatePublishesSnapshotByAtomicRename(t *testing.T) {
	dir, dsn, _ := newDataset(t)
	fixed := t0()
	origNow := nowFunc
	nowFunc = func() time.Time { return fixed }
	t.Cleanup(func() { nowFunc = origNow })

	backups := filepath.Join(dir, "backups")
	finalName := fixed.Format("20060102T150405Z")
	finalPath := filepath.Join(backups, finalName)
	origHook := snapshotPublishHook
	t.Cleanup(func() { snapshotPublishHook = origHook })
	hookRan := false
	snapshotPublishHook = func(stagingDir string) error {
		hookRan = true
		// Before publish the completed snapshot exists only under the hidden
		// staging name; no timestamp directory is visible yet.
		if _, err := os.Stat(finalPath); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("final snapshot path exists before publish (stat err=%v)", err)
		}
		for _, name := range []string{dbMemberName, notesMemberName, manifestName} {
			if _, err := os.Stat(filepath.Join(stagingDir, name)); err != nil {
				t.Errorf("staging is missing %s before publish: %v", name, err)
			}
		}
		return nil
	}

	snap, err := Create(context.Background(), config.Config{DataDir: dir, DatabaseURL: dsn})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if !hookRan {
		t.Fatal("publish hook did not run")
	}
	if snap.Path != finalPath {
		t.Fatalf("snapshot path = %q, want %q", snap.Path, finalPath)
	}
	for _, name := range []string{dbMemberName, notesMemberName, manifestName} {
		if _, err := os.Stat(filepath.Join(finalPath, name)); err != nil {
			t.Errorf("published snapshot missing %s: %v", name, err)
		}
	}
	entries, err := os.ReadDir(backups)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != finalName {
		t.Fatalf("backups entries = %v, want only %s", entries, finalName)
	}
}

// TestCreateNeverPrunesTheSnapshotItJustWrote is review item 1. Snapshot
// directory names have second resolution and a freed name is reused, so the
// newest snapshot can carry the lexically smallest name. This test reproduces
// that: seventeen creates in one second free the bare timestamp name (pruning
// the oldest), the next create reuses it, and prune must not delete it again.
func TestCreateNeverPrunesTheSnapshotItJustWrote(t *testing.T) {
	dir, dsn, _ := newDataset(t)
	fixed := t0()
	origNow := nowFunc
	nowFunc = func() time.Time { return fixed }
	t.Cleanup(func() { nowFunc = origNow })

	backups := filepath.Join(dir, "backups")
	var snaps []Snapshot
	for i := 0; i < keepSnapshots+3; i++ {
		snap, err := Create(context.Background(), config.Config{DataDir: dir, DatabaseURL: dsn})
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
	dsn := testpg.DSN(t)
	db := openTestDB(t, dsn)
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
		restored, err := store.Open(dsn)
		if err != nil {
			t.Error(err)
			return
		}
		defer restored.Close()
		if _, err := restored.ExecContext(ctx, "UPDATE notes SET deleted_at = NULL WHERE id = $1", id); err != nil {
			t.Error(err)
		}
	}

	st, err := Purge(ctx, config.Config{DataDir: dir, DatabaseURL: dsn}, 24*time.Hour)
	if err != nil {
		t.Fatalf("Purge: %v", err)
	}
	if st.Notes != 0 || st.Files != 0 {
		t.Fatalf("purge removed a restored note: %+v", st)
	}
	if _, err := os.Stat(filepath.Join(liveDir, "note.md")); err != nil {
		t.Fatalf("restored note directory was removed: %v", err)
	}
	db = openTestDB(t, dsn)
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
	dsn := testpg.DSN(t)
	parent := t.TempDir()
	target := filepath.Join(parent, "data")
	err := Restore(ctx, config.Config{DataDir: target, DatabaseURL: dsn}, bad)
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

	goodDir, goodDSN, _ := newDataset(t)
	good, err := Create(ctx, config.Config{DataDir: goodDir, DatabaseURL: goodDSN})
	if err != nil {
		t.Fatal(err)
	}
	if err := Restore(ctx, config.Config{DataDir: target, DatabaseURL: goodDSN}, good.Path); err != nil {
		t.Fatalf("retry without -force: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, "notes")); err != nil {
		t.Fatalf("retried restore missing notes: %v", err)
	}
}

// TestRestoreRefusesLiveDataDirectory is review item 2 at package level: a
// directory another notebook process holds is refused instead of swapped out
// from under it.
func TestRestoreRefusesLiveDataDirectory(t *testing.T) {
	ctx := context.Background()
	dir, dsn, _ := newDataset(t)
	snap, err := Create(ctx, config.Config{DataDir: dir, DatabaseURL: dsn})
	if err != nil {
		t.Fatal(err)
	}
	lock, err := datalock.Acquire(dir)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer lock.Close()
	err = RestoreWithOptions(ctx, config.Config{DataDir: dir, DatabaseURL: dsn}, snap.Path, RestoreOptions{Force: true})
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
	dsn := testpg.DSN(t)
	db := openTestDB(t, dsn)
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
	writeTestNote(t, dir, liveID, 1, nil, "live")
	otherID := note.NewID()
	writeTestNote(t, dir, otherID, 1, nil, "other")
	if _, err := reindex.Run(ctx, dir, db); err != nil {
		t.Fatalf("reindex: %v", err)
	}
	if err := db.ReplaceNoteTags(ctx, testUser, liveID, []string{work.ID}); err != nil {
		t.Fatalf("ReplaceNoteTags live: %v", err)
	}
	if err := db.ReplaceNoteTags(ctx, testUser, otherID, []string{home.ID}); err != nil {
		t.Fatalf("ReplaceNoteTags other: %v", err)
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

	snap, err := Create(ctx, config.Config{DataDir: dir, DatabaseURL: dsn})
	if err != nil {
		t.Fatalf("Create snapshot: %v", err)
	}
	target := t.TempDir()
	if err := Restore(ctx, config.Config{DataDir: target, DatabaseURL: dsn}, snap.Path); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	restored := openTestDB(t, dsn)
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
		revoked   sql.NullTime
	)
	if err := restored.QueryRowContext(ctx,
		"SELECT token_hash, revoked_at FROM share_links WHERE id = $1", single.ID).Scan(&tokenHash, &revoked); err != nil {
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

// TestRestoreRoundTripsAllTables seeds every table, snapshots, wipes the
// database, restores, and verifies every table and a representative value came
// back. Collection links are revoked by restore; single-note links are not.
func TestRestoreRoundTripsAllTables(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dsn := testpg.DSN(t)
	db := openTestDB(t, dsn)
	secondID := note.NewID()
	if err := db.CreateUser(ctx, store.User{ID: testUser, Username: "testuser", Hash: "x", Role: store.RoleAdmin}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if err := db.CreateUser(ctx, store.User{ID: secondID, Username: "second", Hash: "y", Role: store.RoleUser}); err != nil {
		t.Fatalf("CreateUser second: %v", err)
	}
	if err := db.SetUserDisabled(ctx, secondID, true); err != nil {
		t.Fatalf("SetUserDisabled: %v", err)
	}
	if err := db.SetSetting(ctx, "site.name", "Notebook"); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	rawToken, _, err := db.CreateAPIToken(ctx, testUser, "cli")
	if err != nil {
		t.Fatalf("CreateAPIToken: %v", err)
	}
	sessionRaw, err := db.CreateSession(ctx, testUser, time.Hour)
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	work, err := db.CreateTag(ctx, testUser, "Work")
	if err != nil {
		t.Fatalf("CreateTag: %v", err)
	}
	liveID := note.NewID()
	writeTestNote(t, dir, liveID, 1, nil, "live")
	if _, err := reindex.Run(ctx, dir, db); err != nil {
		t.Fatalf("reindex: %v", err)
	}
	if err := db.ReplaceNoteTags(ctx, testUser, liveID, []string{work.ID}); err != nil {
		t.Fatalf("ReplaceNoteTags live: %v", err)
	}
	rawShare, _, err := db.CreateShareLink(ctx, testUser, liveID, store.ShareTTL)
	if err != nil {
		t.Fatalf("CreateShareLink: %v", err)
	}
	tagHash := tagShareHash("collection-token")
	if _, err := db.CreateTagShare(ctx, testUser, work.ID, tagHash, time.Now().UTC(), nil); err != nil {
		t.Fatalf("CreateTagShare: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO audit_log (id, actor_id, action, target_id, at) VALUES ($1, $2, $3, $4, $5)`,
		"a-1", testUser, "test-action", testUser, t0()); err != nil {
		t.Fatalf("insert audit row: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	snap, err := Create(ctx, config.Config{DataDir: dir, DatabaseURL: dsn})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Mutate every table: delete rows in foreign-key order.
	db = openTestDB(t, dsn)
	for _, table := range []string{
		"note_tags", "tag_share_links", "share_links", "api_tokens", "sessions",
		"audit_log", "settings", "notes", "tags", "users",
	} {
		if _, err := db.ExecContext(ctx, "DELETE FROM "+table); err != nil {
			t.Fatalf("delete %s: %v", table, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	target := t.TempDir()
	if err := Restore(ctx, config.Config{DataDir: target, DatabaseURL: dsn}, snap.Path); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	restored := openTestDB(t, dsn)
	defer restored.Close()

	wantCounts := map[string]int{
		"users": 2, "sessions": 1, "api_tokens": 1, "audit_log": 1, "notes": 1,
		"share_links": 1, "tags": 1, "note_tags": 1, "tag_share_links": 1, "settings": 1,
	}
	for table, want := range wantCounts {
		var got int
		if err := restored.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&got); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if got != want {
			t.Fatalf("%s rows after restore = %d, want %d", table, got, want)
		}
	}

	u, err := restored.UserByID(ctx, secondID)
	if err != nil {
		t.Fatalf("UserByID: %v", err)
	}
	if !u.Disabled {
		t.Fatalf("restored user disabled = %v, want true", u.Disabled)
	}
	value, ok, err := restored.Setting(ctx, "site.name")
	if err != nil || !ok || value != "Notebook" {
		t.Fatalf("Setting = %q, %v, %v", value, ok, err)
	}
	if _, err := restored.UserByAPIToken(ctx, rawToken); err != nil {
		t.Fatalf("UserByAPIToken: %v", err)
	}
	if _, err := restored.SessionInfo(ctx, sessionRaw); err != nil {
		t.Fatalf("SessionInfo: %v", err)
	}
	row, err := restored.NoteByID(ctx, liveID)
	if err != nil {
		t.Fatalf("NoteByID: %v", err)
	}
	if len(row.TagIDs) != 1 || row.TagIDs[0] != work.ID {
		t.Fatalf("restored note tags = %v, want [%s]", row.TagIDs, work.ID)
	}
	if _, err := restored.ResolveShareLink(ctx, rawShare); err != nil {
		t.Fatalf("single-note share after restore: %v", err)
	}
	if _, err := restored.ResolveTagShare(ctx, tagHash, time.Now().UTC()); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("collection share after restore = %v, want ErrNotFound", err)
	}
	var action string
	if err := restored.QueryRowContext(ctx, "SELECT action FROM audit_log WHERE id = $1", "a-1").Scan(&action); err != nil {
		t.Fatalf("audit row: %v", err)
	}
	if action != "test-action" {
		t.Fatalf("audit action = %q", action)
	}
}

func TestRestoreRejectsOldFormatManifest(t *testing.T) {
	ctx := context.Background()
	snapDir := filepath.Join(t.TempDir(), "snap")
	if err := os.MkdirAll(snapDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// The pre-PostgreSQL manifest: no formatVersion, a SQLite notebook.db member.
	m := Manifest{
		CreatedAt: t0(), ToolVersion: "old", Members: map[string]Member{
			"notebook.db":   {Size: 1, SHA256: strings.Repeat("0", 64)},
			notesMemberName: {Size: 1, SHA256: strings.Repeat("0", 64)},
		},
	}
	if err := writeManifest(filepath.Join(snapDir, manifestName), m); err != nil {
		t.Fatal(err)
	}
	dsn := testpg.DSN(t)
	target := filepath.Join(t.TempDir(), "data")
	err := Restore(ctx, config.Config{DataDir: target, DatabaseURL: dsn}, snapDir)
	if err == nil || !strings.Contains(err.Error(), "old snapshot format; restore with the previous notebook binary") {
		t.Fatalf("old-format restore error = %v, want old-binary message", err)
	}
	if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
		t.Fatalf("old-format restore created data: %v", statErr)
	}
}

func TestRestoreRejectsNewerSchemaVersion(t *testing.T) {
	ctx := context.Background()
	snapDir := filepath.Join(t.TempDir(), "snap")
	if err := os.MkdirAll(snapDir, 0o700); err != nil {
		t.Fatal(err)
	}
	m := Manifest{
		FormatVersion: manifestFormatVersion,
		SchemaVersion: store.SchemaVersion + 1,
		CreatedAt:     t0(), ToolVersion: "new", Members: map[string]Member{
			dbMemberName:    {Size: 1, SHA256: strings.Repeat("0", 64)},
			notesMemberName: {Size: 1, SHA256: strings.Repeat("0", 64)},
		},
	}
	if err := writeManifest(filepath.Join(snapDir, manifestName), m); err != nil {
		t.Fatal(err)
	}
	dsn := testpg.DSN(t)
	target := filepath.Join(t.TempDir(), "data")
	err := Restore(ctx, config.Config{DataDir: target, DatabaseURL: dsn}, snapDir)
	if err == nil || !strings.Contains(err.Error(), "schema version") {
		t.Fatalf("newer-schema restore error = %v, want schema-version refusal", err)
	}
}

func TestCreateRejectsMissingPgDump(t *testing.T) {
	ctx := context.Background()
	dir, dsn, _ := newDataset(t)
	missing := filepath.Join(t.TempDir(), "no-pg_dump")
	_, err := Create(ctx, config.Config{DataDir: dir, DatabaseURL: dsn, PGDumpPath: missing})
	if err == nil || !strings.Contains(err.Error(), "no-pg_dump") {
		t.Fatalf("Create with missing pg_dump = %v, want path in error", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "backups")); !os.IsNotExist(statErr) {
		t.Fatalf("failed create left a snapshot directory: %v", statErr)
	}
}

func TestCreateRejectsPgDumpVersionMismatch(t *testing.T) {
	ctx := context.Background()
	dir, dsn, _ := newDataset(t)
	script := filepath.Join(t.TempDir(), "pg_dump")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho 'pg_dump (PostgreSQL) 16.0'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := Create(ctx, config.Config{DataDir: dir, DatabaseURL: dsn, PGDumpPath: script})
	if err == nil || !strings.Contains(err.Error(), "major version 16") {
		t.Fatalf("Create with version-mismatched pg_dump = %v, want major-version refusal", err)
	}
}

func TestRestoreRejectsMissingTools(t *testing.T) {
	ctx := context.Background()
	dir, dsn, _ := newDataset(t)
	snap, err := Create(ctx, config.Config{DataDir: dir, DatabaseURL: dsn})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		restore string
		psql    string
		want    string
	}{
		{"pg_restore", filepath.Join(t.TempDir(), "no-pg_restore"), "", "no-pg_restore"},
		{"psql", "", filepath.Join(t.TempDir(), "no-psql"), "no-psql"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := filepath.Join(t.TempDir(), "data")
			cfg := config.Config{DataDir: target, DatabaseURL: dsn}
			if tc.restore != "" {
				cfg.PGRestorePath = tc.restore
			}
			if tc.psql != "" {
				cfg.PSQLPath = tc.psql
			}
			err := Restore(ctx, cfg, snap.Path)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Restore with missing %s = %v, want %q in error", tc.name, err, tc.want)
			}
			if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
				t.Fatalf("failed restore created data: %v", statErr)
			}
		})
	}
}

func TestRestoreRejectsToolVersionMismatch(t *testing.T) {
	ctx := context.Background()
	dir, dsn, _ := newDataset(t)
	snap, err := Create(ctx, config.Config{DataDir: dir, DatabaseURL: dsn})
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(t.TempDir(), "psql")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho 'psql (PostgreSQL) 16.0'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "data")
	err = Restore(ctx, config.Config{DataDir: target, DatabaseURL: dsn, PSQLPath: script}, snap.Path)
	if err == nil || !strings.Contains(err.Error(), "major version 16") {
		t.Fatalf("Restore with version-mismatched psql = %v, want major-version refusal", err)
	}
}

func setRestoreHook(t *testing.T, fn func(phase string) error) {
	t.Helper()
	orig := restorePhaseHook
	restorePhaseHook = fn
	t.Cleanup(func() { restorePhaseHook = orig })
}

func updateNoteTitle(t *testing.T, dsn, id, title string) {
	t.Helper()
	db := openTestDB(t, dsn)
	if _, err := db.ExecContext(context.Background(), "UPDATE notes SET title = $1 WHERE id = $2", title, id); err != nil {
		t.Fatalf("update note title: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}
}

func noteTitle(t *testing.T, dsn, id string) string {
	t.Helper()
	db := openTestDB(t, dsn)
	var title string
	if err := db.QueryRowContext(context.Background(), "SELECT title FROM notes WHERE id = $1", id).Scan(&title); err != nil {
		t.Fatalf("select note title: %v", err)
	}
	return title
}

func activeTagShares(t *testing.T, dsn string) int {
	t.Helper()
	db := openTestDB(t, dsn)
	var n int
	if err := db.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM tag_share_links WHERE revoked_at IS NULL").Scan(&n); err != nil {
		t.Fatalf("count active tag shares: %v", err)
	}
	return n
}

// TestRestoreFailureBeforeCommitCleansUp simulates a failure after the journal
// is written but before the database is committed (the db_restoring hook). The
// restore must report the failure, leave the database and the old tree
// untouched, and remove both the journal and the staging directory.
func TestRestoreFailureBeforeCommitCleansUp(t *testing.T) {
	ctx := context.Background()
	dir, dsn, liveFiles := newDataset(t)
	snap, err := Create(ctx, config.Config{DataDir: dir, DatabaseURL: dsn})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	liveID := filepath.Base(filepath.Dir(liveFiles[0]))
	updateNoteTitle(t, dsn, liveID, "changed after snapshot")

	parent := t.TempDir()
	target := filepath.Join(parent, "data")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(target, "old.txt")
	if err := os.WriteFile(marker, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	sentinel := errors.New("simulated failure before commit")
	setRestoreHook(t, func(phase string) error {
		if phase == RestorePhaseDBRestoring {
			return sentinel
		}
		return nil
	})
	err = RestoreWithOptions(ctx, config.Config{DataDir: target, DatabaseURL: dsn}, snap.Path, RestoreOptions{Force: true})
	if !errors.Is(err, sentinel) {
		t.Fatalf("RestoreWithOptions = %v, want sentinel", err)
	}
	if got := noteTitle(t, dsn, liveID); got != "changed after snapshot" {
		t.Fatalf("database changed by failed restore: title = %q", got)
	}
	if b, err := os.ReadFile(marker); err != nil || string(b) != "old" {
		t.Fatalf("old data dir disturbed: %q, %v", b, err)
	}
	if _, err := os.Stat(restoreLogPath(target)); !os.IsNotExist(err) {
		t.Fatalf("restore log left behind: %v", err)
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "data" {
		t.Fatalf("parent entries after failed restore = %v, want only data", entries)
	}
}

// TestRestoreRefusesPendingJournalUnderLock simulates a restore that appears
// between the caller's pending check and the library taking the data lock.
// The library must refuse to start a second restore on top of the journal.
func TestRestoreRefusesPendingJournalUnderLock(t *testing.T) {
	ctx := context.Background()
	dir, dsn, liveFiles := newDataset(t)
	snap, err := Create(ctx, config.Config{DataDir: dir, DatabaseURL: dsn})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	liveID := filepath.Base(filepath.Dir(liveFiles[0]))
	updateNoteTitle(t, dsn, liveID, "changed after snapshot")

	parent := t.TempDir()
	target := filepath.Join(parent, "data")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(target, "old.txt")
	if err := os.WriteFile(marker, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(parent, ".notebook-restore-manual")
	if err := os.MkdirAll(stage, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeRestoreLog(target, RestoreLog{
		Phase:    RestorePhaseDBRestoring,
		DataDir:  target,
		Snapshot: snap.Path,
		StageDir: stage,
	}); err != nil {
		t.Fatalf("write restore log: %v", err)
	}

	err = RestoreWithOptions(ctx, config.Config{DataDir: target, DatabaseURL: dsn}, snap.Path, RestoreOptions{Force: true})
	if !errors.Is(err, ErrPendingRestore) {
		t.Fatalf("RestoreWithOptions = %v, want ErrPendingRestore", err)
	}
	if _, err := os.Stat(restoreLogPath(target)); err != nil {
		t.Fatalf("pending journal removed: %v", err)
	}
	if _, err := os.Stat(stage); err != nil {
		t.Fatalf("pending stage removed: %v", err)
	}
	if got := noteTitle(t, dsn, liveID); got != "changed after snapshot" {
		t.Fatalf("database changed by refused restore: title = %q", got)
	}
	if b, err := os.ReadFile(marker); err != nil || string(b) != "old" {
		t.Fatalf("old data dir disturbed: %q, %v", b, err)
	}
}

// TestRestoreJournalRemovalFailureKeepsStage simulates a restore failing
// before the database commit and then failing to remove its journal. The
// journal and stage must both remain so the next start can recover, and the
// returned error must still carry the original failure.
func TestRestoreJournalRemovalFailureKeepsStage(t *testing.T) {
	ctx := context.Background()
	dir, dsn, liveFiles := newDataset(t)
	snap, err := Create(ctx, config.Config{DataDir: dir, DatabaseURL: dsn})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	liveID := filepath.Base(filepath.Dir(liveFiles[0]))
	updateNoteTitle(t, dsn, liveID, "changed after snapshot")

	parent := t.TempDir()
	target := filepath.Join(parent, "data")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(target, "old.txt")
	if err := os.WriteFile(marker, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	restoreErr := errors.New("simulated restore failure before commit")
	removeErr := errors.New("simulated journal removal failure")
	setRestoreHook(t, func(phase string) error {
		if phase == RestorePhaseDBRestoring {
			return restoreErr
		}
		return nil
	})
	origRemove := restoreLogRemove
	restoreLogRemove = func(string) error { return removeErr }
	t.Cleanup(func() { restoreLogRemove = origRemove })

	err = RestoreWithOptions(ctx, config.Config{DataDir: target, DatabaseURL: dsn}, snap.Path, RestoreOptions{Force: true})
	if !errors.Is(err, restoreErr) {
		t.Fatalf("RestoreWithOptions = %v, want original restore error", err)
	}
	if !strings.Contains(err.Error(), removeErr.Error()) {
		t.Fatalf("RestoreWithOptions = %v, want journal removal error %q", err, removeErr)
	}
	entry, err := readRestoreLog(target)
	if err != nil {
		t.Fatalf("read restore log: %v", err)
	}
	if entry == nil {
		t.Fatal("journal removed after removal failure")
	}
	if entry.Phase != RestorePhaseDBRestoring {
		t.Fatalf("journal phase = %q, want %q", entry.Phase, RestorePhaseDBRestoring)
	}
	if _, err := os.Stat(entry.StageDir); err != nil {
		t.Fatalf("stage removed after journal removal failure: %v", err)
	}
	if got := noteTitle(t, dsn, liveID); got != "changed after snapshot" {
		t.Fatalf("database changed by failed restore: title = %q", got)
	}
	if b, err := os.ReadFile(marker); err != nil || string(b) != "old" {
		t.Fatalf("old data dir disturbed: %q, %v", b, err)
	}

	// Once journal removal works again, recovery from the retained state
	// succeeds and removes both the journal and the stage.
	restoreLogRemove = origRemove
	setRestoreHook(t, nil)
	if err := RecoverPending(ctx, config.Config{DataDir: target, DatabaseURL: dsn}); err != nil {
		t.Fatalf("RecoverPending: %v", err)
	}
	if _, err := os.Stat(restoreLogPath(target)); !os.IsNotExist(err) {
		t.Fatalf("restore log left after recovery: %v", err)
	}
	if _, err := os.Stat(entry.StageDir); !os.IsNotExist(err) {
		t.Fatalf("stage left after recovery: %v", err)
	}
	if got := noteTitle(t, dsn, liveID); got != "标题" {
		t.Fatalf("database title after recovery = %q, want 标题", got)
	}
}

// TestRestoreCrashAfterCommitRecovers simulates a process death after the
// database commit but before the directory swap (the db_ready hook). The
// journal and stage stay, the old tree stays, and RecoverPending finishes the
// swap.
func TestRestoreCrashAfterCommitRecovers(t *testing.T) {
	ctx := context.Background()
	dir, dsn, liveFiles := newDataset(t)
	db := openTestDB(t, dsn)
	if err := db.CreateUser(ctx, store.User{ID: testUser, Username: "testuser", Hash: "x", Role: store.RoleUser}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	work, err := db.CreateTag(ctx, testUser, "Work")
	if err != nil {
		t.Fatalf("CreateTag: %v", err)
	}
	if _, err := db.CreateTagShare(ctx, testUser, work.ID, tagShareHash("collection-token"), time.Now().UTC(), nil); err != nil {
		t.Fatalf("CreateTagShare: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	snap, err := Create(ctx, config.Config{DataDir: dir, DatabaseURL: dsn})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	liveID := filepath.Base(filepath.Dir(liveFiles[0]))
	updateNoteTitle(t, dsn, liveID, "mutated after snapshot")

	parent := t.TempDir()
	target := filepath.Join(parent, "data")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(target, "old.txt")
	if err := os.WriteFile(marker, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	sentinel := errors.New("simulated crash after db commit")
	setRestoreHook(t, func(phase string) error {
		if phase == RestorePhaseDBReady {
			return sentinel
		}
		return nil
	})
	err = RestoreWithOptions(ctx, config.Config{DataDir: target, DatabaseURL: dsn}, snap.Path, RestoreOptions{Force: true})
	if !errors.Is(err, sentinel) {
		t.Fatalf("RestoreWithOptions = %v, want sentinel", err)
	}
	// The database is restored and collection links are revoked, but the old
	// tree is still active and the journal keeps the unfinished swap.
	if got := noteTitle(t, dsn, liveID); got != "标题" {
		t.Fatalf("restored database title = %q, want 标题", got)
	}
	if n := activeTagShares(t, dsn); n != 0 {
		t.Fatalf("active tag shares after crash = %d, want 0", n)
	}
	if b, err := os.ReadFile(marker); err != nil || string(b) != "old" {
		t.Fatalf("old data dir disturbed before recovery: %q, %v", b, err)
	}
	entry, err := readRestoreLog(target)
	if err != nil {
		t.Fatalf("read restore log: %v", err)
	}
	if entry == nil || entry.Phase != RestorePhaseDBReady {
		t.Fatalf("restore log = %+v, want db_ready", entry)
	}
	if _, err := os.Stat(entry.StageDir); err != nil {
		t.Fatalf("stage missing after crash: %v", err)
	}
	if entry.BackupDir == "" {
		t.Fatal("restore log has no backup dir")
	}

	// Reset the hook and let the next start finish the swap.
	restorePhaseHook = nil
	if err := RecoverPending(ctx, config.Config{DataDir: target, DatabaseURL: dsn}); err != nil {
		t.Fatalf("RecoverPending: %v", err)
	}
	restoredNote, err := note.NoteDir(target, testUser, liveID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(restoredNote, "note.md")); err != nil {
		t.Fatalf("restored tree not active after recovery: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(entry.BackupDir, "old.txt")); err != nil || string(b) != "old" {
		t.Fatalf("old tree not kept at %s: %q, %v", entry.BackupDir, b, err)
	}
	if _, err := os.Stat(entry.StageDir); !os.IsNotExist(err) {
		t.Fatalf("stage still present after recovery: %v", err)
	}
	if _, err := os.Stat(restoreLogPath(target)); !os.IsNotExist(err) {
		t.Fatalf("restore log still present after recovery: %v", err)
	}
	if pending, err := PendingRestore(target); err != nil || pending {
		t.Fatalf("PendingRestore after recovery = %v, %v", pending, err)
	}
	if got := noteTitle(t, dsn, liveID); got != "标题" {
		t.Fatalf("database title after recovery = %q, want 标题", got)
	}
	if n := activeTagShares(t, dsn); n != 0 {
		t.Fatalf("active tag shares after recovery = %d, want 0", n)
	}
}

// TestRecoverPendingCompletesInterruptedSwap builds the state left by a crash
// between the two directory renames: the old tree is already at the backup
// path, the data directory is missing, and the stage is present with a
// db_ready journal.
func TestRecoverPendingCompletesInterruptedSwap(t *testing.T) {
	ctx := context.Background()
	dsn := testpg.DSN(t)
	parent := t.TempDir()
	target := filepath.Join(parent, "data")
	backupDir := filepath.Join(parent, "data.bak-20260101T000000Z")
	stageDir := filepath.Join(parent, ".notebook-restore-manual")
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backupDir, "old.txt"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshotDir := filepath.Join(parent, "snapshot")
	if err := os.MkdirAll(snapshotDir, 0o700); err != nil {
		t.Fatal(err)
	}
	docID := note.NewID()
	writeTestNote(t, stageDir, docID, 1, nil, "restored body")
	if err := writeRestoreLog(target, RestoreLog{
		Phase:     RestorePhaseDBReady,
		DataDir:   target,
		Snapshot:  snapshotDir,
		StageDir:  stageDir,
		BackupDir: backupDir,
	}); err != nil {
		t.Fatalf("write restore log: %v", err)
	}
	if pending, err := PendingRestore(target); err != nil || !pending {
		t.Fatalf("PendingRestore = %v, %v, want pending", pending, err)
	}
	if err := RecoverPending(ctx, config.Config{DataDir: target, DatabaseURL: dsn}); err != nil {
		t.Fatalf("RecoverPending: %v", err)
	}
	notePath := filepath.Join(target, "notes", testUser, docID, "note.md")
	if _, err := os.Stat(notePath); err != nil {
		t.Fatalf("recovered note.md: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(backupDir, "old.txt")); err != nil || string(b) != "old" {
		t.Fatalf("backup tree disturbed: %q, %v", b, err)
	}
	if _, err := os.Stat(restoreLogPath(target)); !os.IsNotExist(err) {
		t.Fatalf("restore log still present: %v", err)
	}
	if _, err := os.Stat(stageDir); !os.IsNotExist(err) {
		t.Fatalf("stage still present: %v", err)
	}
}

// TestRecoverPendingRemovesStaleLog covers a journal whose swap already
// happened: the stage is gone and the data directory is present.
func TestRecoverPendingRemovesStaleLog(t *testing.T) {
	ctx := context.Background()
	dsn := testpg.DSN(t)
	parent := t.TempDir()
	target := filepath.Join(parent, "data")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(target, "marker.txt")
	if err := os.WriteFile(marker, []byte("live"), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshotDir := filepath.Join(parent, "snapshot")
	if err := os.MkdirAll(snapshotDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeRestoreLog(target, RestoreLog{
		Phase:    RestorePhaseDBReady,
		DataDir:  target,
		Snapshot: snapshotDir,
		StageDir: filepath.Join(parent, ".notebook-restore-gone"),
	}); err != nil {
		t.Fatalf("write restore log: %v", err)
	}
	if err := RecoverPending(ctx, config.Config{DataDir: target, DatabaseURL: dsn}); err != nil {
		t.Fatalf("RecoverPending: %v", err)
	}
	if _, err := os.Stat(restoreLogPath(target)); !os.IsNotExist(err) {
		t.Fatalf("stale restore log still present: %v", err)
	}
	if b, err := os.ReadFile(marker); err != nil || string(b) != "live" {
		t.Fatalf("data dir disturbed: %q, %v", b, err)
	}
}

// TestRecoverPendingDBReadyWithoutSnapshot completes a db_ready swap after the
// snapshot directory is gone. A db_ready journal never reads the snapshot, so
// its disappearance must not block recovery.
func TestRecoverPendingDBReadyWithoutSnapshot(t *testing.T) {
	ctx := context.Background()
	dsn := testpg.DSN(t)
	parent := t.TempDir()
	target := filepath.Join(parent, "data")
	backupDir := filepath.Join(parent, "data.bak-20260101T000000Z")
	stageDir := filepath.Join(parent, ".notebook-restore-nosnap")
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backupDir, "old.txt"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	docID := note.NewID()
	writeTestNote(t, stageDir, docID, 1, nil, "restored body")
	if err := writeRestoreLog(target, RestoreLog{
		Phase:     RestorePhaseDBReady,
		DataDir:   target,
		Snapshot:  filepath.Join(parent, "snapshot-gone"),
		StageDir:  stageDir,
		BackupDir: backupDir,
	}); err != nil {
		t.Fatalf("write restore log: %v", err)
	}
	if err := RecoverPending(ctx, config.Config{DataDir: target, DatabaseURL: dsn}); err != nil {
		t.Fatalf("RecoverPending: %v", err)
	}
	notePath := filepath.Join(target, "notes", testUser, docID, "note.md")
	if _, err := os.Stat(notePath); err != nil {
		t.Fatalf("recovered note.md: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(backupDir, "old.txt")); err != nil || string(b) != "old" {
		t.Fatalf("backup tree disturbed: %q, %v", b, err)
	}
	if _, err := os.Stat(restoreLogPath(target)); !os.IsNotExist(err) {
		t.Fatalf("restore log still present: %v", err)
	}
	if _, err := os.Stat(stageDir); !os.IsNotExist(err) {
		t.Fatalf("stage still present: %v", err)
	}
}

// TestRecoverPendingStaleLogWithoutSnapshot removes a stale db_ready journal
// whose swap already happened even though the snapshot directory is gone.
func TestRecoverPendingStaleLogWithoutSnapshot(t *testing.T) {
	ctx := context.Background()
	dsn := testpg.DSN(t)
	parent := t.TempDir()
	target := filepath.Join(parent, "data")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(target, "marker.txt")
	if err := os.WriteFile(marker, []byte("live"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeRestoreLog(target, RestoreLog{
		Phase:    RestorePhaseDBReady,
		DataDir:  target,
		Snapshot: filepath.Join(parent, "snapshot-gone"),
		StageDir: filepath.Join(parent, ".notebook-restore-gone"),
	}); err != nil {
		t.Fatalf("write restore log: %v", err)
	}
	if err := RecoverPending(ctx, config.Config{DataDir: target, DatabaseURL: dsn}); err != nil {
		t.Fatalf("RecoverPending: %v", err)
	}
	if _, err := os.Stat(restoreLogPath(target)); !os.IsNotExist(err) {
		t.Fatalf("stale restore log still present: %v", err)
	}
	if b, err := os.ReadFile(marker); err != nil || string(b) != "live" {
		t.Fatalf("data dir disturbed: %q, %v", b, err)
	}
}

// TestRecoverPendingAcceptsSymlinkBackup completes a db_ready swap where the
// old data directory was a symlink, so the renamed backup is a symlink too.
func TestRecoverPendingAcceptsSymlinkBackup(t *testing.T) {
	ctx := context.Background()
	dsn := testpg.DSN(t)
	parent := t.TempDir()
	target := filepath.Join(parent, "data")
	oldTree := filepath.Join(parent, "old-tree")
	backupDir := filepath.Join(parent, "data.bak-20260101T000000Z")
	stageDir := filepath.Join(parent, ".notebook-restore-linkbackup")
	if err := os.MkdirAll(oldTree, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldTree, "old.txt"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(oldTree, backupDir); err != nil {
		t.Fatal(err)
	}
	docID := note.NewID()
	writeTestNote(t, stageDir, docID, 1, nil, "restored body")
	if err := writeRestoreLog(target, RestoreLog{
		Phase:     RestorePhaseDBReady,
		DataDir:   target,
		Snapshot:  filepath.Join(parent, "snapshot-gone"),
		StageDir:  stageDir,
		BackupDir: backupDir,
	}); err != nil {
		t.Fatalf("write restore log: %v", err)
	}
	if err := RecoverPending(ctx, config.Config{DataDir: target, DatabaseURL: dsn}); err != nil {
		t.Fatalf("RecoverPending: %v", err)
	}
	notePath := filepath.Join(target, "notes", testUser, docID, "note.md")
	if _, err := os.Stat(notePath); err != nil {
		t.Fatalf("recovered note.md: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(backupDir, "old.txt")); err != nil || string(b) != "old" {
		t.Fatalf("symlink backup tree disturbed: %q, %v", b, err)
	}
	if info, err := os.Lstat(backupDir); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("backup is no longer the moved symlink: %v, %v", info, err)
	}
	if _, err := os.Stat(restoreLogPath(target)); !os.IsNotExist(err) {
		t.Fatalf("restore log still present: %v", err)
	}
}

// TestRestoreInitialJournalSyncFailureCleansUp simulates the journal parent
// fsync failing after the journal was renamed into place, before any database
// work. The journal and stage must be removed and the old tree and database
// left untouched.
func TestRestoreInitialJournalSyncFailureCleansUp(t *testing.T) {
	ctx := context.Background()
	dir, dsn, liveFiles := newDataset(t)
	snap, err := Create(ctx, config.Config{DataDir: dir, DatabaseURL: dsn})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	liveID := filepath.Base(filepath.Dir(liveFiles[0]))
	updateNoteTitle(t, dsn, liveID, "changed after snapshot")

	syncErr := errors.New("simulated restore log directory sync failure")
	origSync := restoreLogDirSync
	restoreLogDirSync = func(string) error { return syncErr }
	t.Cleanup(func() { restoreLogDirSync = origSync })

	parent := t.TempDir()
	target := filepath.Join(parent, "data")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(target, "old.txt")
	if err := os.WriteFile(marker, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	err = RestoreWithOptions(ctx, config.Config{DataDir: target, DatabaseURL: dsn}, snap.Path, RestoreOptions{Force: true})
	if !errors.Is(err, syncErr) {
		t.Fatalf("RestoreWithOptions = %v, want journal sync error", err)
	}
	if got := noteTitle(t, dsn, liveID); got != "changed after snapshot" {
		t.Fatalf("database changed by failed restore: title = %q", got)
	}
	if b, err := os.ReadFile(marker); err != nil || string(b) != "old" {
		t.Fatalf("old data dir disturbed: %q, %v", b, err)
	}
	if _, err := os.Stat(restoreLogPath(target)); !os.IsNotExist(err) {
		t.Fatalf("restore log left behind: %v", err)
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "data" {
		t.Fatalf("parent entries after failed restore = %v, want only data", entries)
	}
}

// TestRecoverPendingResumesDBRestoring builds the state left by a crash while
// the database was still being restored (data directory missing, stage present,
// journal db_restoring). Recovery redoes the database restore and installs the
// stage.
func TestRecoverPendingResumesDBRestoring(t *testing.T) {
	ctx := context.Background()
	dir, dsn, liveFiles := newDataset(t)
	snap, err := Create(ctx, config.Config{DataDir: dir, DatabaseURL: dsn})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	liveID := filepath.Base(filepath.Dir(liveFiles[0]))
	manifest, err := readManifest(filepath.Join(snap.Path, manifestName))
	if err != nil {
		t.Fatalf("readManifest: %v", err)
	}
	parent := t.TempDir()
	target := filepath.Join(parent, "data")
	stageDir := filepath.Join(parent, ".notebook-restore-manual")
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{dbMemberName, notesMemberName} {
		member, ok := manifest.Members[name]
		if !ok {
			t.Fatalf("manifest missing %s", name)
		}
		if err := stageMember(filepath.Join(snap.Path, name), filepath.Join(stageDir, name), member); err != nil {
			t.Fatalf("stageMember %s: %v", name, err)
		}
	}
	if err := extractNotesArchive(ctx, stageDir, filepath.Join(stageDir, notesMemberName)); err != nil {
		t.Fatalf("extractNotesArchive: %v", err)
	}
	if err := os.Remove(filepath.Join(stageDir, notesMemberName)); err != nil {
		t.Fatal(err)
	}
	// Simulate a stage torn while the note tree was being extracted: recovery
	// must rebuild it from the snapshot before the swap.
	if err := os.RemoveAll(filepath.Join(stageDir, "notes")); err != nil {
		t.Fatal(err)
	}
	updateNoteTitle(t, dsn, liveID, "mutated before recovery")
	if err := writeRestoreLog(target, RestoreLog{
		Phase:    RestorePhaseDBRestoring,
		DataDir:  target,
		Snapshot: snap.Path,
		StageDir: stageDir,
	}); err != nil {
		t.Fatalf("write restore log: %v", err)
	}
	if err := RecoverPending(ctx, config.Config{DataDir: target, DatabaseURL: dsn}); err != nil {
		t.Fatalf("RecoverPending: %v", err)
	}
	if got := noteTitle(t, dsn, liveID); got != "标题" {
		t.Fatalf("database title after recovery = %q, want 标题", got)
	}
	notePath := filepath.Join(target, "notes", testUser, liveID, "note.md")
	if _, err := os.Stat(notePath); err != nil {
		t.Fatalf("recovered note.md: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, dbMemberName)); !os.IsNotExist(err) {
		t.Fatalf("staged dump leaked into recovered data dir: %v", err)
	}
	if _, err := os.Stat(restoreLogPath(target)); !os.IsNotExist(err) {
		t.Fatalf("restore log still present: %v", err)
	}
}

// TestRestoreSQLBuilderRevokesInSingleTransaction pins the restore script
// construction: the collection-link revocation is appended to the dump SQL and
// psql is told to run the script in one transaction.
func TestRestoreSQLBuilderRevokesInSingleTransaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "restore.sql")
	if err := os.WriteFile(path, []byte("-- dump\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := appendRevokeSQL(path); err != nil {
		t.Fatalf("appendRevokeSQL: %v", err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	got := string(b)
	for _, want := range []string{
		"RESET search_path;",
		"UPDATE tag_share_links SET revoked_at = now() WHERE revoked_at IS NULL;",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("restore SQL missing %q:\n%s", want, got)
		}
	}
	args := psqlRestoreArgs(path)
	wantArgs := []string{"--single-transaction", "--set", "ON_ERROR_STOP=1", "--file=" + path}
	if len(args) != len(wantArgs) {
		t.Fatalf("psql args = %v, want %v", args, wantArgs)
	}
	for i := range wantArgs {
		if args[i] != wantArgs[i] {
			t.Fatalf("psql args = %v, want %v", args, wantArgs)
		}
	}
}

// TestRestorePostCommitFailureKeepsJournal simulates a failure after psql has
// committed the restored database (the db_committed hook, before or during
// the migration step). The restored database must not be paired with the old
// note tree and no journal: the journal and stage stay and the next start
// finishes the swap.
func TestRestorePostCommitFailureKeepsJournal(t *testing.T) {
	ctx := context.Background()
	dir, dsn, liveFiles := newDataset(t)
	db := openTestDB(t, dsn)
	if err := db.CreateUser(ctx, store.User{ID: testUser, Username: "testuser", Hash: "x", Role: store.RoleUser}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	work, err := db.CreateTag(ctx, testUser, "Work")
	if err != nil {
		t.Fatalf("CreateTag: %v", err)
	}
	if _, err := db.CreateTagShare(ctx, testUser, work.ID, tagShareHash("collection-token"), time.Now().UTC(), nil); err != nil {
		t.Fatalf("CreateTagShare: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	snap, err := Create(ctx, config.Config{DataDir: dir, DatabaseURL: dsn})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	liveID := filepath.Base(filepath.Dir(liveFiles[0]))
	updateNoteTitle(t, dsn, liveID, "mutated after snapshot")

	parent := t.TempDir()
	target := filepath.Join(parent, "data")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(target, "old.txt")
	if err := os.WriteFile(marker, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	sentinel := errors.New("simulated failure after db commit")
	setRestoreHook(t, func(phase string) error {
		if phase == restorePhaseDBCommitted {
			return sentinel
		}
		return nil
	})
	err = RestoreWithOptions(ctx, config.Config{DataDir: target, DatabaseURL: dsn}, snap.Path, RestoreOptions{Force: true})
	if !errors.Is(err, sentinel) {
		t.Fatalf("RestoreWithOptions = %v, want sentinel", err)
	}
	// The database is committed: restored content and revoked links. The old
	// tree is still active, and the journal+stage are kept for recovery.
	if got := noteTitle(t, dsn, liveID); got != "标题" {
		t.Fatalf("restored database title = %q, want 标题", got)
	}
	if n := activeTagShares(t, dsn); n != 0 {
		t.Fatalf("active tag shares after committed failure = %d, want 0", n)
	}
	if b, err := os.ReadFile(marker); err != nil || string(b) != "old" {
		t.Fatalf("old data dir disturbed: %q, %v", b, err)
	}
	entry, err := readRestoreLog(target)
	if err != nil {
		t.Fatalf("read restore log: %v", err)
	}
	if entry == nil {
		t.Fatal("journal removed after post-commit failure")
	}
	if entry.Phase != RestorePhaseDBRestoring {
		t.Fatalf("journal phase = %q, want %q", entry.Phase, RestorePhaseDBRestoring)
	}
	if _, err := os.Stat(entry.StageDir); err != nil {
		t.Fatalf("stage removed after post-commit failure: %v", err)
	}

	// The next start recovers: it redoes the database restore and swaps.
	restorePhaseHook = nil
	if err := RecoverPending(ctx, config.Config{DataDir: target, DatabaseURL: dsn}); err != nil {
		t.Fatalf("RecoverPending: %v", err)
	}
	restoredNote, err := note.NoteDir(target, testUser, liveID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(restoredNote, "note.md")); err != nil {
		t.Fatalf("restored tree not active after recovery: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(entry.BackupDir, "old.txt")); err != nil || string(b) != "old" {
		t.Fatalf("old tree not kept at %s: %q, %v", entry.BackupDir, b, err)
	}
	if _, err := os.Stat(restoreLogPath(target)); !os.IsNotExist(err) {
		t.Fatalf("restore log still present after recovery: %v", err)
	}
	if got := noteTitle(t, dsn, liveID); got != "标题" {
		t.Fatalf("database title after recovery = %q, want 标题", got)
	}
	if n := activeTagShares(t, dsn); n != 0 {
		t.Fatalf("active tag shares after recovery = %d, want 0", n)
	}
}

// TestRecoverPendingRefusesWhileRestoreInFlight blocks an in-flight restore at
// db_restoring, with the data directory still missing, and proves recovery
// cannot take the stage: the restore holds the stage lock from the moment the
// stage exists. The restore then completes and the restored notes stay.
func TestRecoverPendingRefusesWhileRestoreInFlight(t *testing.T) {
	ctx := context.Background()
	dir, dsn, liveFiles := newDataset(t)
	snap, err := Create(ctx, config.Config{DataDir: dir, DatabaseURL: dsn})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	liveID := filepath.Base(filepath.Dir(liveFiles[0]))
	parent := t.TempDir()
	target := filepath.Join(parent, "data")
	entered := make(chan struct{})
	release := make(chan struct{})
	setRestoreHook(t, func(phase string) error {
		if phase == RestorePhaseDBRestoring {
			close(entered)
			<-release
		}
		return nil
	})
	errCh := make(chan error, 1)
	go func() {
		errCh <- RestoreWithOptions(ctx, config.Config{DataDir: target, DatabaseURL: dsn}, snap.Path, RestoreOptions{})
	}()
	<-entered

	recErr := RecoverPending(ctx, config.Config{DataDir: target, DatabaseURL: dsn})
	if !errors.Is(recErr, datalock.ErrLocked) {
		close(release)
		<-errCh
		t.Fatalf("RecoverPending during in-flight restore = %v, want datalock.ErrLocked", recErr)
	}
	close(release)
	if err := <-errCh; err != nil {
		t.Fatalf("RestoreWithOptions: %v", err)
	}
	notePath := filepath.Join(target, "notes", testUser, liveID, "note.md")
	if _, err := os.Stat(notePath); err != nil {
		t.Fatalf("restored note missing after concurrent recovery: %v", err)
	}
	if _, err := os.Stat(restoreLogPath(target)); !os.IsNotExist(err) {
		t.Fatalf("restore log still present: %v", err)
	}
	if _, err := os.Stat(filepath.Join(target, "notes", testUser)); err != nil {
		t.Fatalf("restored notes root missing: %v", err)
	}
}

// TestRecoverPendingRefusesNonEmptyDataWithEmptyBackup covers a db_ready
// journal with no backup directory (the restore targeted an empty or missing
// data dir). If a data directory with real content exists anyway, recovery
// must refuse to delete it and leave every file in place.
func TestRecoverPendingRefusesNonEmptyDataWithEmptyBackup(t *testing.T) {
	ctx := context.Background()
	dsn := testpg.DSN(t)
	parent := t.TempDir()
	target := filepath.Join(parent, "data")
	stageDir := filepath.Join(parent, ".notebook-restore-manual")
	snapshotDir := filepath.Join(parent, "snapshot")
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "keep.txt"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	docID := note.NewID()
	writeTestNote(t, stageDir, docID, 1, nil, "restored body")
	if err := os.MkdirAll(snapshotDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeRestoreLog(target, RestoreLog{
		Phase:    RestorePhaseDBReady,
		DataDir:  target,
		Snapshot: snapshotDir,
		StageDir: stageDir,
	}); err != nil {
		t.Fatalf("write restore log: %v", err)
	}
	err := RecoverPending(ctx, config.Config{DataDir: target, DatabaseURL: dsn})
	if err == nil || !strings.Contains(err.Error(), "refusing to replace") {
		t.Fatalf("RecoverPending = %v, want refusal to replace non-empty data dir", err)
	}
	if b, err := os.ReadFile(filepath.Join(target, "keep.txt")); err != nil || string(b) != "keep" {
		t.Fatalf("data dir content disturbed: %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(stageDir, "notes", testUser, docID, "note.md")); err != nil {
		t.Fatalf("staged tree disturbed: %v", err)
	}
	if _, err := os.Stat(restoreLogPath(target)); err != nil {
		t.Fatalf("journal removed after refused recovery: %v", err)
	}
}

// TestRecoverPendingRejectsMalformedJournal checks that recovery validates
// every path in the journal before moving or deleting anything. Each case
// leaves the journal and every directory untouched.
func TestRecoverPendingRejectsMalformedJournal(t *testing.T) {
	ctx := context.Background()
	dsn := testpg.DSN(t)
	otherParent := t.TempDir()

	type setup struct {
		name  string
		build func(t *testing.T, parent, target, stageDir, snapshotDir string) RestoreLog
		want  string
	}
	cases := []setup{
		{
			name: "stage is not a sibling",
			build: func(t *testing.T, parent, target, stageDir, snapshotDir string) RestoreLog {
				other := filepath.Join(otherParent, ".notebook-restore-elsewhere")
				if err := os.MkdirAll(other, 0o700); err != nil {
					t.Fatal(err)
				}
				return RestoreLog{Phase: RestorePhaseDBReady, DataDir: target, Snapshot: snapshotDir, StageDir: other}
			},
			want: "not a sibling",
		},
		{
			name: "stage escapes through clean mismatch",
			build: func(t *testing.T, parent, target, stageDir, snapshotDir string) RestoreLog {
				bad := parent + "/.notebook-restore-x/../evil"
				return RestoreLog{Phase: RestorePhaseDBReady, DataDir: target, Snapshot: snapshotDir, StageDir: bad}
			},
			want: "not a clean absolute path",
		},
		{
			name: "stage has wrong prefix",
			build: func(t *testing.T, parent, target, stageDir, snapshotDir string) RestoreLog {
				return RestoreLog{Phase: RestorePhaseDBReady, DataDir: target, Snapshot: snapshotDir, StageDir: filepath.Join(parent, "evil")}
			},
			want: "does not match",
		},
		{
			name: "stage is the data dir",
			build: func(t *testing.T, parent, target, stageDir, snapshotDir string) RestoreLog {
				return RestoreLog{Phase: RestorePhaseDBReady, DataDir: target, Snapshot: snapshotDir, StageDir: target}
			},
			want: "is the data directory",
		},
		{
			name: "stage is a regular file",
			build: func(t *testing.T, parent, target, stageDir, snapshotDir string) RestoreLog {
				bad := filepath.Join(parent, ".notebook-restore-file")
				if err := os.WriteFile(bad, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
				return RestoreLog{Phase: RestorePhaseDBReady, DataDir: target, Snapshot: snapshotDir, StageDir: bad}
			},
			want: "is not a directory",
		},
		{
			name: "stage is a symlink",
			build: func(t *testing.T, parent, target, stageDir, snapshotDir string) RestoreLog {
				link := filepath.Join(parent, ".notebook-restore-link")
				if err := os.Symlink(stageDir, link); err != nil {
					t.Fatal(err)
				}
				return RestoreLog{Phase: RestorePhaseDBReady, DataDir: target, Snapshot: snapshotDir, StageDir: link}
			},
			want: "is a symlink",
		},
		{
			name: "backup has wrong prefix",
			build: func(t *testing.T, parent, target, stageDir, snapshotDir string) RestoreLog {
				return RestoreLog{Phase: RestorePhaseDBReady, DataDir: target, Snapshot: snapshotDir, StageDir: stageDir, BackupDir: filepath.Join(parent, "evil.bak-20260101T000000Z")}
			},
			want: "does not match",
		},
		{
			name: "backup is not a sibling",
			build: func(t *testing.T, parent, target, stageDir, snapshotDir string) RestoreLog {
				other := filepath.Join(otherParent, "data.bak-20260101T000000Z")
				return RestoreLog{Phase: RestorePhaseDBReady, DataDir: target, Snapshot: snapshotDir, StageDir: stageDir, BackupDir: other}
			},
			want: "not a sibling",
		},
		{
			name: "backup is the data dir",
			build: func(t *testing.T, parent, target, stageDir, snapshotDir string) RestoreLog {
				return RestoreLog{Phase: RestorePhaseDBReady, DataDir: target, Snapshot: snapshotDir, StageDir: stageDir, BackupDir: target}
			},
			want: "is the data directory",
		},
		{
			name: "backup is the stage dir",
			build: func(t *testing.T, parent, target, stageDir, snapshotDir string) RestoreLog {
				// A backup name also matching the stage prefix can only be
				// crafted by using a data dir whose base looks like the prefix.
				return RestoreLog{Phase: RestorePhaseDBReady, DataDir: target, Snapshot: snapshotDir, StageDir: stageDir, BackupDir: stageDir}
			},
			want: "does not match",
		},
		{
			name: "backup is a symlink to a file",
			build: func(t *testing.T, parent, target, stageDir, snapshotDir string) RestoreLog {
				file := filepath.Join(parent, "not-a-dir")
				if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
				link := filepath.Join(parent, "data.bak-20260101T000000Z")
				if err := os.Symlink(file, link); err != nil {
					t.Fatal(err)
				}
				return RestoreLog{Phase: RestorePhaseDBReady, DataDir: target, Snapshot: snapshotDir, StageDir: stageDir, BackupDir: link}
			},
			want: "is not a directory",
		},
		{
			name: "snapshot is missing",
			build: func(t *testing.T, parent, target, stageDir, snapshotDir string) RestoreLog {
				return RestoreLog{Phase: RestorePhaseDBRestoring, DataDir: target, Snapshot: filepath.Join(parent, "missing-snapshot"), StageDir: stageDir}
			},
			want: "missing-snapshot",
		},
		{
			name: "snapshot is a symlink",
			build: func(t *testing.T, parent, target, stageDir, snapshotDir string) RestoreLog {
				link := filepath.Join(parent, "snapshot-link")
				if err := os.Symlink(snapshotDir, link); err != nil {
					t.Fatal(err)
				}
				return RestoreLog{Phase: RestorePhaseDBRestoring, DataDir: target, Snapshot: link, StageDir: stageDir}
			},
			want: "is a symlink",
		},
		{
			name: "snapshot is not a directory",
			build: func(t *testing.T, parent, target, stageDir, snapshotDir string) RestoreLog {
				file := filepath.Join(parent, "snapshot-file")
				if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
				return RestoreLog{Phase: RestorePhaseDBRestoring, DataDir: target, Snapshot: file, StageDir: stageDir}
			},
			want: "is not a directory",
		},
		{
			name: "snapshot is relative",
			build: func(t *testing.T, parent, target, stageDir, snapshotDir string) RestoreLog {
				return RestoreLog{Phase: RestorePhaseDBRestoring, DataDir: target, Snapshot: "relative/snapshot", StageDir: stageDir}
			},
			want: "not a clean absolute path",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			parent := t.TempDir()
			target := filepath.Join(parent, "data")
			stageDir := filepath.Join(parent, ".notebook-restore-good")
			snapshotDir := filepath.Join(parent, "snapshot")
			if err := os.MkdirAll(stageDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(snapshotDir, 0o700); err != nil {
				t.Fatal(err)
			}
			docID := note.NewID()
			writeTestNote(t, stageDir, docID, 1, nil, "staged body")
			entry := tc.build(t, parent, target, stageDir, snapshotDir)
			if err := writeRestoreLog(target, entry); err != nil {
				t.Fatalf("write restore log: %v", err)
			}
			err := RecoverPending(ctx, config.Config{DataDir: target, DatabaseURL: dsn})
			if err == nil {
				t.Fatalf("RecoverPending = nil, want error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("RecoverPending = %v, want error containing %q", err, tc.want)
			}
			// No destructive action happened: target is still missing, the
			// good stage's note and the journal are still in place.
			if _, err := os.Stat(target); !os.IsNotExist(err) {
				t.Fatalf("malformed journal recovery created the data dir: %v", err)
			}
			if _, err := os.Stat(filepath.Join(stageDir, "notes", testUser, docID, "note.md")); err != nil {
				t.Fatalf("good stage disturbed: %v", err)
			}
			if _, err := os.Stat(restoreLogPath(target)); err != nil {
				t.Fatalf("journal removed for malformed entry: %v", err)
			}
		})
	}
}
