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
	"notebook/internal/reindex"
	"notebook/internal/store"
)

// RestoreOptions controls a restore.
type RestoreOptions struct {
	// Force allows replacing a non-empty data directory. The old directory is
	// renamed aside, never deleted.
	Force bool
}

// Restore replaces cfg.DataDir with the snapshot at snapshotPath and rebuilds
// the index from the restored note files.
func Restore(ctx context.Context, cfg config.Config, snapshotPath string) error {
	return RestoreWithOptions(ctx, cfg, snapshotPath, RestoreOptions{})
}

// RestoreWithOptions is Restore with explicit options.
//
// Safety sequence: the manifest digests are verified on a staged copy before
// any live path is touched, so a truncated or tampered snapshot cannot destroy
// the current data. With force, the old directory is renamed to a sibling
// data.bak-<timestamp>, which stays available for manual recovery.
func RestoreWithOptions(ctx context.Context, cfg config.Config, snapshotPath string, opt RestoreOptions) error {
	if strings.TrimSpace(cfg.DataDir) == "" {
		return errors.New("restore: empty data directory")
	}
	if strings.TrimSpace(snapshotPath) == "" {
		return errors.New("restore: empty snapshot path")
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

	exists, empty, err := inspectDir(dataDir)
	if err != nil {
		return err
	}
	if exists && !empty && !opt.Force {
		return fmt.Errorf("restore: %s is not empty; pass -force to replace it", dataDir)
	}

	// Stage verified copies next to the data directory. The current tree stays
	// untouched until both members match the manifest.
	stage, err := os.MkdirTemp(filepath.Dir(dataDir), ".notebook-restore-*")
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

	backupPath := ""
	if exists && !empty {
		backupPath = uniqueSibling(dataDir)
		if err := os.Rename(dataDir, backupPath); err != nil {
			return fmt.Errorf("restore: move current data aside: %w", err)
		}
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return restoreFailed(err, backupPath)
	}
	if err := os.Rename(filepath.Join(stage, dbMemberName), filepath.Join(dataDir, dbMemberName)); err != nil {
		return restoreFailed(fmt.Errorf("restore: install database: %w", err), backupPath)
	}
	if err := extractNotesArchive(ctx, dataDir, filepath.Join(stage, notesMemberName)); err != nil {
		return restoreFailed(err, backupPath)
	}

	// The JSON index is derived; rebuild it from the restored files before any
	// server can open the database.
	db, err := store.Open(filepath.Join(dataDir, dbMemberName))
	if err != nil {
		return restoreFailed(fmt.Errorf("restore: open restored database: %w", err), backupPath)
	}
	if err := db.Migrate(); err != nil {
		_ = db.Close()
		return restoreFailed(fmt.Errorf("restore: migrate: %w", err), backupPath)
	}
	if _, err := reindex.Run(ctx, dataDir, db); err != nil {
		_ = db.Close()
		return restoreFailed(fmt.Errorf("restore: reindex: %w", err), backupPath)
	}
	if err := db.Close(); err != nil {
		return restoreFailed(fmt.Errorf("restore: close: %w", err), backupPath)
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
