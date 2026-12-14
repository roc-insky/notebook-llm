// Package backup creates and restores portable snapshots of a notebook data
// directory. A snapshot is self-describing: SQLite's own VACUUM INTO for the
// index, a zstd tar of the note tree, and a manifest with sizes and SHA-256
// digests. Restore verifies every digest before touching live data.
package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"notebook/internal/config"
	"notebook/internal/note"
	"notebook/internal/store"
)

const (
	dbMemberName    = "notebook.db"
	notesMemberName = "notes.tar.zst"
	manifestName    = "manifest.json"

	// Retention keeps the newest snapshots. Lead ruling D overrides the
	// design's 30 copies: a daily backup with two weeks of history.
	keepSnapshots = 14
)

// Version is recorded in every manifest so an old snapshot is recognisable.
// It is a variable so the build can stamp it later.
var Version = "dev"

// Member describes one file inside a snapshot.
type Member struct {
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Counts is the state of the index at snapshot time. It lets an operator
// compare a restored database with the live one without opening either.
type Counts struct {
	Notes   int `json:"notes"`
	Trashed int `json:"trashed"`
}

// Manifest is snapshot metadata. Members maps the file name inside the
// snapshot to its digest; restore refuses to unpack a file whose digest does
// not match.
type Manifest struct {
	CreatedAt   time.Time         `json:"createdAt"`
	ToolVersion string            `json:"toolVersion"`
	Counts      Counts            `json:"counts"`
	Members     map[string]Member `json:"members"`
}

// Snapshot is one completed backup on disk.
type Snapshot struct {
	Path      string
	CreatedAt time.Time
	Manifest  Manifest
}

// Create writes a snapshot under <data>/backups/<UTC timestamp>/ and returns
// it. The database member is produced by VACUUM INTO, so committed rows still
// in the WAL are included. Older local snapshots beyond the retention count
// are pruned only after the new snapshot is fully written and synced.
func Create(ctx context.Context, cfg config.Config) (Snapshot, error) {
	if strings.TrimSpace(cfg.DataDir) == "" {
		return Snapshot{}, errors.New("backup: empty data directory")
	}
	dataDir, err := filepath.Abs(cfg.DataDir)
	if err != nil {
		return Snapshot{}, fmt.Errorf("backup: resolve data dir: %w", err)
	}
	dbPath := filepath.Join(dataDir, dbMemberName)
	if _, err := os.Stat(dbPath); err != nil {
		return Snapshot{}, fmt.Errorf("backup: database %s: %w", dbPath, err)
	}

	createdAt := time.Now().UTC().Truncate(time.Second)
	snapshotDir, err := newSnapshotDir(dataDir, createdAt)
	if err != nil {
		return Snapshot{}, err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(snapshotDir)
		}
	}()

	db, err := store.Open(dbPath)
	if err != nil {
		return Snapshot{}, fmt.Errorf("backup: open database: %w", err)
	}
	live, trashed, err := db.CountNotes(ctx)
	if err != nil {
		_ = db.Close()
		return Snapshot{}, fmt.Errorf("backup: count notes: %w", err)
	}
	vacuumErr := db.VacuumInto(ctx, filepath.Join(snapshotDir, dbMemberName))
	closeErr := db.Close()
	if vacuumErr != nil {
		return Snapshot{}, vacuumErr
	}
	if closeErr != nil {
		return Snapshot{}, fmt.Errorf("backup: close database: %w", closeErr)
	}

	notesMember := filepath.Join(snapshotDir, notesMemberName)
	if err := writeNotesArchive(ctx, filepath.Join(dataDir, "notes"), notesMember); err != nil {
		return Snapshot{}, err
	}

	members := make(map[string]Member, 2)
	for _, name := range []string{dbMemberName, notesMemberName} {
		m, err := describeMember(filepath.Join(snapshotDir, name))
		if err != nil {
			return Snapshot{}, err
		}
		members[name] = m
	}
	manifest := Manifest{
		CreatedAt:   createdAt,
		ToolVersion: Version,
		Counts:      Counts{Notes: live, Trashed: trashed},
		Members:     members,
	}
	if err := writeManifest(filepath.Join(snapshotDir, manifestName), manifest); err != nil {
		return Snapshot{}, err
	}
	if err := syncDir(snapshotDir); err != nil {
		return Snapshot{}, err
	}

	cleanup = false
	if err := prune(dataDir, keepSnapshots); err != nil {
		// The new snapshot is safe; retention housekeeping is best effort.
		slog.Warn("backup: prune old snapshots", "error", err)
	}
	return Snapshot{Path: snapshotDir, CreatedAt: createdAt, Manifest: manifest}, nil
}

// newSnapshotDir creates a fresh timestamp-named directory. Two snapshots in
// the same second get a numeric suffix instead of overwriting each other.
func newSnapshotDir(dataDir string, createdAt time.Time) (string, error) {
	backups := filepath.Join(dataDir, "backups")
	if err := os.MkdirAll(backups, 0o700); err != nil {
		return "", fmt.Errorf("backup: create backups dir: %w", err)
	}
	base := createdAt.Format("20060102T150405Z")
	for i := 0; ; i++ {
		name := base
		if i > 0 {
			name = fmt.Sprintf("%s-%d", base, i)
		}
		p := filepath.Join(backups, name)
		if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
			if err := os.Mkdir(p, 0o700); err != nil {
				return "", fmt.Errorf("backup: create snapshot dir: %w", err)
			}
			return p, nil
		}
	}
}

// prune removes the oldest snapshot directories, keeping the newest keep.
func prune(dataDir string, keep int) error {
	backups := filepath.Join(dataDir, "backups")
	entries, err := os.ReadDir(backups)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, e.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(dirs)))
	for i, name := range dirs {
		if i < keep {
			continue
		}
		if err := os.RemoveAll(filepath.Join(backups, name)); err != nil {
			return err
		}
	}
	return nil
}

// Offsite copies the snapshot directory into dir, preserving the timestamp
// name, and fsyncs every file plus the destination directory. It is a plain
// copy rather than a rename so the local snapshot survives an offsite
// failure.
func Offsite(ctx context.Context, snapshot Snapshot, dir string) (string, error) {
	if strings.TrimSpace(dir) == "" {
		return "", nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	dest := filepath.Join(dir, filepath.Base(snapshot.Path))
	if err := os.MkdirAll(dest, 0o700); err != nil {
		return "", fmt.Errorf("backup: create offsite dir: %w", err)
	}
	entries, err := os.ReadDir(snapshot.Path)
	if err != nil {
		return "", fmt.Errorf("backup: read snapshot: %w", err)
	}
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		src := filepath.Join(snapshot.Path, e.Name())
		dst := filepath.Join(dest, e.Name())
		if err := copyFileSync(src, dst); err != nil {
			return "", fmt.Errorf("backup: offsite copy %s: %w", e.Name(), err)
		}
	}
	if err := syncDir(dest); err != nil {
		return "", err
	}
	return dest, nil
}

// PurgeStats reports what a purge removed.
type PurgeStats struct {
	Notes int
	Files int
}

// Purge permanently deletes trashed notes whose deleted_at is at or before
// now-olderThan. The directory goes first, then the derived row; a failure
// leaves the row, which reindex can clean up later.
func Purge(ctx context.Context, cfg config.Config, olderThan time.Duration) (PurgeStats, error) {
	var st PurgeStats
	if strings.TrimSpace(cfg.DataDir) == "" {
		return st, errors.New("purge: empty data directory")
	}
	dataDir, err := filepath.Abs(cfg.DataDir)
	if err != nil {
		return st, err
	}
	db, err := store.Open(filepath.Join(dataDir, dbMemberName))
	if err != nil {
		return st, fmt.Errorf("purge: open database: %w", err)
	}
	defer db.Close()
	if err := db.Migrate(); err != nil {
		return st, fmt.Errorf("purge: migrate: %w", err)
	}
	rows, err := db.AllNotes(ctx)
	if err != nil {
		return st, err
	}
	cutoff := time.Now().UTC().Add(-olderThan)
	for _, row := range rows {
		if row.DeletedAt == nil || row.DeletedAt.After(cutoff) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return st, err
		}
		dir, err := note.TrashDir(dataDir, row.UserID, row.ID)
		if err != nil {
			return st, fmt.Errorf("purge: note %s: %w", row.ID, err)
		}
		files, err := countFiles(dir)
		if err != nil {
			return st, fmt.Errorf("purge: count %s: %w", dir, err)
		}
		if err := os.RemoveAll(dir); err != nil {
			return st, fmt.Errorf("purge: remove %s: %w", dir, err)
		}
		if _, err := db.DeleteNoteRow(ctx, row.ID); err != nil {
			return st, err
		}
		st.Notes++
		st.Files += files
	}
	return st, nil
}

func countFiles(dir string) (int, error) {
	n := 0
	err := filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.Type().IsRegular() {
			n++
		}
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	return n, err
}

func describeMember(path string) (Member, error) {
	sum, size, err := hashFile(path)
	if err != nil {
		return Member{}, err
	}
	return Member{Size: size, SHA256: sum}, nil
}

func hashFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func writeManifest(path string, m Manifest) error {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("backup: encode manifest: %w", err)
	}
	b = append(b, '\n')
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("backup: create manifest: %w", err)
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return fmt.Errorf("backup: write manifest: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("backup: sync manifest: %w", err)
	}
	return f.Close()
}

func copyFileSync(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func syncDir(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		// Some filesystems reject fsync on a directory; the data files are
		// already synced, so this is not a correctness failure.
		if errors.Is(err, os.ErrInvalid) {
			return nil
		}
		return err
	}
	return nil
}
