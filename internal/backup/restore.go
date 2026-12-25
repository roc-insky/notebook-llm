package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"notebook/internal/config"
	"notebook/internal/datalock"
	"notebook/internal/store"
)

// restoreStagePattern names the temporary directory a restore assembles next to
// the data directory. The leading dot keeps it out of a plain ls.
const restoreStagePattern = ".notebook-restore-*"

// RestoreOptions controls a restore.
type RestoreOptions struct {
	// Force allows replacing a non-empty data directory. The old directory is
	// renamed aside, never deleted.
	Force bool
}

// Restore replaces cfg.DataDir with the note tree from the snapshot at
// snapshotPath and restores the snapshot's database into cfg.DatabaseURL.
func Restore(ctx context.Context, cfg config.Config, snapshotPath string) error {
	return RestoreWithOptions(ctx, cfg, snapshotPath, RestoreOptions{})
}

// RestoreWithOptions is Restore with explicit options.
//
// Safety sequence: the snapshot is verified and the note tree is assembled in
// a staging directory next to the target before the target is touched. The
// dump is then applied to the live database in one transaction through psql
// (pg_restore emits SQL and psql runs it with --single-transaction, so a failed
// restore rolls the database back), followed by the normal migrations and the
// collection-link revocation. Only then is the staged note tree swapped into
// place. A failure before the swap leaves the data directory exactly as it
// was; a failure inside the psql transaction leaves the database as it was.
// With force, the old directory is renamed to a sibling
// data.bak-<timestamp>, which stays available for manual recovery.
//
// A data directory in use by another notebook process is refused (see
// internal/datalock): swapping the tree under a running server would lose every
// write made after the snapshot.
func RestoreWithOptions(ctx context.Context, cfg config.Config, snapshotPath string, opt RestoreOptions) error {
	if strings.TrimSpace(cfg.DataDir) == "" {
		return errors.New("restore: empty data directory")
	}
	if strings.TrimSpace(snapshotPath) == "" {
		return errors.New("restore: empty snapshot path")
	}
	if strings.TrimSpace(cfg.DatabaseURL) == "" {
		return errors.New("restore: database URL required")
	}
	dataDir, err := filepath.Abs(cfg.DataDir)
	if err != nil {
		return fmt.Errorf("restore: resolve data dir: %w", err)
	}
	snapDir, err := filepath.Abs(snapshotPath)
	if err != nil {
		return fmt.Errorf("restore: resolve snapshot: %w", err)
	}
	info, err := os.Stat(snapDir)
	if err != nil {
		return fmt.Errorf("restore: snapshot: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("restore: %s is not a snapshot directory", snapDir)
	}

	manifest, err := readManifest(filepath.Join(snapDir, manifestName))
	if err != nil {
		return err
	}

	// Refuse missing or mismatched client tools before staging or touching the
	// live database.
	restoreTool := toolPath(cfg.PGRestorePath, "pg_restore")
	psqlTool := toolPath(cfg.PSQLPath, "psql")
	db, err := store.Open(cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("restore: open database: %w", err)
	}
	serverMajor, err := db.ServerMajorVersion(ctx)
	_ = db.Close()
	if err != nil {
		return fmt.Errorf("restore: read server version: %w", err)
	}
	if err := checkToolVersion(ctx, restoreTool, serverMajor); err != nil {
		return fmt.Errorf("restore: pg_restore: %w", err)
	}
	if err := checkToolVersion(ctx, psqlTool, serverMajor); err != nil {
		return fmt.Errorf("restore: psql: %w", err)
	}

	exists, empty, err := inspectDir(dataDir)
	if err != nil {
		return err
	}
	if exists && !empty && !opt.Force {
		return fmt.Errorf("restore: %s is not empty; pass -force to replace it", dataDir)
	}

	// Lock the directory being replaced before staging anything. The emptiness
	// check runs first because taking the lock creates notebook.lock inside an
	// existing directory, which would make an empty target look non-empty.
	oldLock, err := datalock.AcquireExisting(dataDir)
	if err != nil {
		return fmt.Errorf("restore: %w", err)
	}
	defer oldLock.Close()

	// Stage verified copies next to the data directory. The current tree stays
	// untouched until the stage is complete and verified.
	if err := os.MkdirAll(filepath.Dir(dataDir), 0o755); err != nil {
		return fmt.Errorf("restore: create parent directory: %w", err)
	}
	stage, err := os.MkdirTemp(filepath.Dir(dataDir), restoreStagePattern)
	if err != nil {
		return fmt.Errorf("restore: create staging dir: %w", err)
	}
	defer os.RemoveAll(stage)

	for _, name := range []string{dbMemberName, notesMemberName} {
		member, ok := manifest.Members[name]
		if !ok {
			return fmt.Errorf("restore: manifest has no %s member", name)
		}
		if err := stageMember(filepath.Join(snapDir, name), filepath.Join(stage, name), member); err != nil {
			return err
		}
	}

	// The note tree is extracted into the stage before the database is touched,
	// so a corrupt archive fails while the live database is still intact.
	if err := extractNotesArchive(ctx, stage, filepath.Join(stage, notesMemberName)); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(stage, notesMemberName)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("restore: remove staged archive: %w", err)
	}

	// Apply the dump to the live database. pg_restore only writes an SQL file;
	// psql runs it in a single transaction so the database changes atomically.
	env, _, err := pgEnv(cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("restore: parse database URL: %w", err)
	}
	restoreSQL := filepath.Join(stage, "restore.sql")
	if err := runTool(ctx, env, restoreTool,
		"--clean", "--if-exists", "--no-owner", "--no-privileges",
		"--file="+restoreSQL, filepath.Join(stage, dbMemberName)); err != nil {
		return fmt.Errorf("restore: pg_restore: %w", err)
	}
	// Collection links are capabilities bound to the pre-restore data. Revoke
	// every one of them in the same transaction that restores the dump. The
	// dump resets search_path to '', so restore it from the connection defaults
	// (the DSN's search_path for tests, or the role/database default) before the
	// unqualified UPDATE. Single-note shares keep their existing behavior.
	if err := appendSQL(restoreSQL, "\nRESET search_path;\nUPDATE tag_share_links SET revoked_at = now() WHERE revoked_at IS NULL;\n"); err != nil {
		return err
	}
	if err := runTool(ctx, env, psqlTool,
		"--single-transaction", "--set", "ON_ERROR_STOP=1", "--file="+restoreSQL); err != nil {
		return fmt.Errorf("restore: psql: %w", err)
	}
	if err := os.Remove(restoreSQL); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("restore: remove staged SQL: %w", err)
	}
	if err := os.Remove(filepath.Join(stage, dbMemberName)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("restore: remove staged dump: %w", err)
	}

	// Bring an older snapshot's schema forward to this binary before activating
	// the note tree. Migration is transactional in the store.
	restored, err := store.Open(cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("restore: open restored database: %w", err)
	}
	if err := restored.Migrate(); err != nil {
		_ = restored.Close()
		return fmt.Errorf("restore: migrate restored database: %w", err)
	}
	if err := restored.Close(); err != nil {
		return fmt.Errorf("restore: close restored database: %w", err)
	}

	// Lock the stage before the swap so the data directory is already locked at
	// the instant it appears under its final name.
	stageLock, err := datalock.Acquire(stage)
	if err != nil {
		return fmt.Errorf("restore: lock staged data: %w", err)
	}
	defer stageLock.Close()

	var backupPath string
	if exists && !empty {
		backupPath = uniqueSibling(dataDir)
		if err := os.Rename(dataDir, backupPath); err != nil {
			return fmt.Errorf("restore: move current data aside: %w", err)
		}
	} else if exists {
		// An existing empty directory, plus the lock file AcquireExisting created
		// in it, has to go so the stage can take its place with one rename.
		if err := os.RemoveAll(dataDir); err != nil {
			return fmt.Errorf("restore: clear empty data directory: %w", err)
		}
	}
	if err := os.Rename(stage, dataDir); err != nil {
		return restoreFailed(fmt.Errorf("restore: install data directory: %w", err), backupPath)
	}
	// The stage now lives at dataDir; the deferred RemoveAll(stage) is a no-op.
	return nil
}

// appendSQL appends text to a restore SQL file.
func appendSQL(path, text string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return fmt.Errorf("restore: open staged SQL: %w", err)
	}
	if _, err := f.WriteString(text); err != nil {
		_ = f.Close()
		return fmt.Errorf("restore: write staged SQL: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("restore: close staged SQL: %w", err)
	}
	return nil
}

func restoreFailed(err error, backupPath string) error {
	if backupPath == "" {
		return err
	}
	return fmt.Errorf("%w (previous data kept at %s)", err, backupPath)
}

func readManifest(path string) (Manifest, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Manifest{}, fmt.Errorf("restore: read manifest: %w", err)
	}
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return Manifest{}, fmt.Errorf("restore: decode manifest: %w", err)
	}
	if m.FormatVersion != manifestFormatVersion {
		if m.FormatVersion < manifestFormatVersion {
			return Manifest{}, errors.New("restore: old snapshot format; restore with the previous notebook binary")
		}
		return Manifest{}, fmt.Errorf("restore: unsupported snapshot format %d", m.FormatVersion)
	}
	if m.SchemaVersion > store.SchemaVersion {
		return Manifest{}, fmt.Errorf("restore: snapshot schema version %d is newer than this binary supports (%d)", m.SchemaVersion, store.SchemaVersion)
	}
	if len(m.Members) == 0 {
		return Manifest{}, errors.New("restore: manifest lists no members")
	}
	return m, nil
}

// stageMember copies one snapshot file to dest while hashing it, then checks
// both the recorded size and digest. A tampered member never reaches staging.
func stageMember(src, dest string, want Member) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("restore: open %s: %w", filepath.Base(src), err)
	}
	defer in.Close()
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("restore: stage %s: %w", filepath.Base(src), err)
	}
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(out, h), in)
	syncErr := out.Sync()
	closeErr := out.Close()
	if copyErr != nil {
		return fmt.Errorf("restore: copy %s: %w", filepath.Base(src), copyErr)
	}
	if syncErr != nil {
		return fmt.Errorf("restore: sync %s: %w", filepath.Base(src), syncErr)
	}
	if closeErr != nil {
		return fmt.Errorf("restore: close %s: %w", filepath.Base(src), closeErr)
	}
	if n != want.Size {
		return fmt.Errorf("restore: %s size %d, manifest says %d", filepath.Base(src), n, want.Size)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want.SHA256 {
		return fmt.Errorf("restore: %s sha256 %s, manifest says %s", filepath.Base(src), got, want.SHA256)
	}
	return nil
}

// inspectDir reports whether path exists and, if so, whether it has entries.
// A missing path is not an error.
func inspectDir(path string) (exists, empty bool, err error) {
	entries, err := os.ReadDir(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, true, nil
		}
		return false, false, fmt.Errorf("restore: inspect %s: %w", path, err)
	}
	return true, len(entries) == 0, nil
}

// uniqueSibling returns data.bak-<UTC timestamp>, adding a suffix if a backup
// from the same second already exists. The path is a sibling so the rename
// stays on the same filesystem.
func uniqueSibling(dataDir string) string {
	base := dataDir + ".bak-" + time.Now().UTC().Format("20060102T150405Z")
	for i := 0; ; i++ {
		p := base
		if i > 0 {
			p = fmt.Sprintf("%s-%d", base, i)
		}
		if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
			return p
		}
	}
}
