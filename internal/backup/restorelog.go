package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"notebook/internal/config"
	"notebook/internal/datalock"
	"notebook/internal/store"
)

// restoreLogSuffix names the restore journal that sits beside the data
// directory as <dataDir>.restore.json. It exists only while a restore is in
// flight or while an interrupted restore still needs to be completed.
const restoreLogSuffix = ".restore.json"

// Phases recorded in the restore journal. The database is committed at
// db_ready; everything after that is a directory rename.
const (
	RestorePhaseDBRestoring = "db_restoring"
	RestorePhaseDBReady     = "db_ready"
)

// restorePhaseDBCommitted is a hook-only phase after psql has committed the
// restored database but before the restore migrates and closes it. A failure
// from here on is post-commit: the journal and the stage must survive so the
// next start can finish the swap.
const restorePhaseDBCommitted = "db_committed"

// restorePhaseDirSwapped is a hook-only phase after the staged tree has been
// renamed into place but before the journal is removed.
const restorePhaseDirSwapped = "dir_swapped"

// RestoreLog is the journal written beside the data directory during a
// restore. It records the phase the restore reached, so a process that dies
// between the database commit and the directory swap can be completed on the
// next start. The backup path is fixed before the swap so recovery moves the
// old tree to the same place.
type RestoreLog struct {
	Phase     string `json:"phase"`
	DataDir   string `json:"dataDir"`
	Snapshot  string `json:"snapshot"`
	StageDir  string `json:"stageDir"`
	BackupDir string `json:"backupDir,omitempty"`
}

// restorePhaseHook, when non-nil, runs after each restore phase. Tests use it
// to fail at a chosen point; production never sets it.
var restorePhaseHook func(phase string) error

// restoreLogDirSync fsyncs the directory holding the journal after the journal
// is renamed into place. Tests replace it to exercise a failure after the
// rename; production uses syncDir.
var restoreLogDirSync = syncDir

// restoreLogRemove is the file-removal step of removeRestoreLog. Tests replace
// it to simulate a journal that cannot be removed.
var restoreLogRemove = os.Remove

func restoreLogPath(dataDir string) string {
	return dataDir + restoreLogSuffix
}

// ErrPendingRestore reports that a restore journal exists for the data
// directory. A caller holding the data lock that finds one must release the
// lock and recover it instead of proceeding on the half-restored tree.
var ErrPendingRestore = errors.New("restore: a pending restore journal exists")

// PendingRestore reports whether an interrupted restore left a journal beside
// dataDir. It does not take the data lock and never creates anything.
func PendingRestore(dataDir string) (bool, error) {
	if strings.TrimSpace(dataDir) == "" {
		return false, errors.New("restore: empty data directory")
	}
	dataDir = filepath.Clean(dataDir)
	_, err := os.Stat(restoreLogPath(dataDir))
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, fmt.Errorf("restore: check pending restore: %w", err)
}

func writeRestoreLog(dataDir string, l RestoreLog) error {
	b, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return fmt.Errorf("restore: encode restore log: %w", err)
	}
	b = append(b, '\n')
	path := restoreLogPath(dataDir)
	tmp, err := os.CreateTemp(filepath.Dir(path), ".restore-log-*.tmp")
	if err != nil {
		return fmt.Errorf("restore: create restore log: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("restore: write restore log: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("restore: sync restore log: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("restore: close restore log: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("restore: install restore log: %w", err)
	}
	// The journal must survive a power loss once the database commit has
	// happened, otherwise a restored database could be paired with the old
	// note tree and no recovery record.
	if err := restoreLogDirSync(filepath.Dir(path)); err != nil {
		return fmt.Errorf("restore: sync restore log directory: %w", err)
	}
	return nil
}

func readRestoreLog(dataDir string) (*RestoreLog, error) {
	b, err := os.ReadFile(restoreLogPath(dataDir))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("restore: read restore log: %w", err)
	}
	var l RestoreLog
	if err := json.Unmarshal(b, &l); err != nil {
		return nil, fmt.Errorf("restore: decode restore log: %w", err)
	}
	if l.DataDir == "" {
		l.DataDir = dataDir
	}
	if filepath.Clean(l.DataDir) != dataDir {
		return nil, fmt.Errorf("restore: restore log names data dir %s, want %s", l.DataDir, dataDir)
	}
	l.DataDir = dataDir
	switch l.Phase {
	case RestorePhaseDBRestoring, RestorePhaseDBReady:
	default:
		return nil, fmt.Errorf("restore: restore log has unknown phase %q", l.Phase)
	}
	if err := validateRestoreLogPaths(dataDir, &l); err != nil {
		return nil, err
	}
	return &l, nil
}

// validateRestoreLogPaths checks every path in a journal before recovery uses
// it. Recovery moves and deletes directories, so a journal may only name the
// data directory's own staging and backup siblings. The snapshot is only read
// when recovery re-runs the database restore (db_restoring); a db_ready or
// stale journal never touches it, so its directory may already be gone.
// Validation is read-only and never creates anything.
func validateRestoreLogPaths(dataDir string, l *RestoreLog) error {
	if strings.TrimSpace(l.StageDir) == "" || strings.TrimSpace(l.Snapshot) == "" {
		return errors.New("restore: restore log is incomplete")
	}
	stagePrefix := restoreStagePrefix
	if err := validateLogSibling(dataDir, l.StageDir, stagePrefix, "staging dir", false); err != nil {
		return err
	}
	if l.BackupDir != "" {
		backupPrefix := filepath.Base(dataDir) + ".bak-"
		// The backup is the old data directory moved aside. Restoring into a
		// symlinked data directory moves that symlink, so a symlink backup is
		// a valid crash state as long as it resolves to a directory.
		if err := validateLogSibling(dataDir, l.BackupDir, backupPrefix, "backup dir", true); err != nil {
			return err
		}
		if l.BackupDir == l.StageDir {
			return errors.New("restore: restore log names the same directory as staging and backup")
		}
	}
	if !filepath.IsAbs(l.Snapshot) || filepath.Clean(l.Snapshot) != l.Snapshot {
		return fmt.Errorf("restore: restore log snapshot %q is not a clean absolute path", l.Snapshot)
	}
	if l.Phase != RestorePhaseDBRestoring {
		return nil
	}
	info, err := os.Lstat(l.Snapshot)
	if err != nil {
		return fmt.Errorf("restore: restore log snapshot %s: %w", l.Snapshot, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("restore: restore log snapshot %s is a symlink", l.Snapshot)
	}
	if !info.IsDir() {
		return fmt.Errorf("restore: restore log snapshot %s is not a directory", l.Snapshot)
	}
	return nil
}

// validateLogSibling requires path to be a direct sibling of dataDir whose
// base name starts with prefix and continues with something. An existing path
// must be a directory, not a symlink, unless allowSymlink is set (a backup
// that is itself the moved symlinked data directory).
func validateLogSibling(dataDir, path, prefix, label string, allowSymlink bool) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return fmt.Errorf("restore: restore log %s %q is not a clean absolute path", label, path)
	}
	if path == dataDir {
		return fmt.Errorf("restore: restore log %s is the data directory", label)
	}
	if filepath.Dir(path) != filepath.Dir(dataDir) {
		return fmt.Errorf("restore: restore log %s %s is not a sibling of %s", label, path, dataDir)
	}
	base := filepath.Base(path)
	if !strings.HasPrefix(base, prefix) || len(base) == len(prefix) {
		return fmt.Errorf("restore: restore log %s %s does not match %s*", label, path, prefix)
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("restore: inspect restore log %s %s: %w", label, path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		if !allowSymlink {
			return fmt.Errorf("restore: restore log %s %s is a symlink", label, path)
		}
		info, err = os.Stat(path)
		if err != nil {
			return fmt.Errorf("restore: inspect restore log %s %s: %w", label, path, err)
		}
	}
	if !info.IsDir() {
		return fmt.Errorf("restore: restore log %s %s is not a directory", label, path)
	}
	return nil
}

func removeRestoreLog(dataDir string) error {
	path := restoreLogPath(dataDir)
	if err := restoreLogRemove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("restore: remove restore log: %w", err)
	}
	if err := syncDir(filepath.Dir(path)); err != nil {
		return fmt.Errorf("restore: sync restore log directory: %w", err)
	}
	return nil
}

// abortRestore removes the journal and returns err. On success the caller's
// deferred stage cleanup removes the staging directory. If the journal cannot
// be removed, *cleanupStage is cleared: the journal still names the stage, so
// deleting it would leave an unrecoverable pending restore.
func abortRestore(dataDir string, err error, cleanupStage *bool) error {
	if rmErr := removeRestoreLog(dataDir); rmErr != nil {
		*cleanupStage = false
		return fmt.Errorf("%w (also %v)", err, rmErr)
	}
	return err
}

func callRestoreHook(phase string) error {
	if restorePhaseHook == nil {
		return nil
	}
	return restorePhaseHook(phase)
}

// restoreTools resolves and version-checks pg_restore and psql against the
// database server.
func restoreTools(ctx context.Context, cfg config.Config) (restoreTool, psqlTool string, err error) {
	restoreTool = toolPath(cfg.PGRestorePath, "pg_restore")
	psqlTool = toolPath(cfg.PSQLPath, "psql")
	db, err := store.Open(cfg.DatabaseURL)
	if err != nil {
		return "", "", fmt.Errorf("restore: open database: %w", err)
	}
	serverMajor, err := db.ServerMajorVersion(ctx)
	_ = db.Close()
	if err != nil {
		return "", "", fmt.Errorf("restore: read server version: %w", err)
	}
	if err := checkToolVersion(ctx, restoreTool, serverMajor); err != nil {
		return "", "", fmt.Errorf("restore: pg_restore: %w", err)
	}
	if err := checkToolVersion(ctx, psqlTool, serverMajor); err != nil {
		return "", "", fmt.Errorf("restore: psql: %w", err)
	}
	return restoreTool, psqlTool, nil
}

// restorePreflight validates the snapshot manifest and client tools before a
// restore touches the database or the data directory.
func restorePreflight(ctx context.Context, cfg config.Config, snapDir string) (Manifest, string, string, error) {
	manifest, err := readManifest(filepath.Join(snapDir, manifestName))
	if err != nil {
		return Manifest{}, "", "", err
	}
	restoreTool, psqlTool, err := restoreTools(ctx, cfg)
	if err != nil {
		return Manifest{}, "", "", err
	}
	return manifest, restoreTool, psqlTool, nil
}

// restoreRevokeSQL is appended to the dump's SQL. Collection links are
// capabilities bound to the pre-restore data, so every one of them is revoked
// in the same transaction that restores the dump. The dump resets search_path
// to ”, so it is restored from the connection defaults (the DSN's search_path
// for tests, or the role/database default) before the unqualified UPDATE.
// Single-note shares keep their existing behavior.
const restoreRevokeSQL = "\nRESET search_path;\nUPDATE tag_share_links SET revoked_at = now() WHERE revoked_at IS NULL;\n"

func appendRevokeSQL(path string) error {
	return appendSQL(path, restoreRevokeSQL)
}

func psqlRestoreArgs(sqlPath string) []string {
	return []string{"--single-transaction", "--set", "ON_ERROR_STOP=1", "--file=" + sqlPath}
}

// restoreCommit applies the custom-format dump at dumpPath to cfg.DatabaseURL
// in one psql transaction, with collection links revoked in that transaction.
// workDir receives the transient restore.sql. A nil return means the database
// commit happened; a non-nil return means psql rolled the database back.
func restoreCommit(ctx context.Context, cfg config.Config, dumpPath, workDir, restoreTool, psqlTool string) error {
	env, _, err := pgEnv(cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("restore: parse database URL: %w", err)
	}
	restoreSQL := filepath.Join(workDir, "restore.sql")
	if err := runTool(ctx, env, restoreTool,
		"--clean", "--if-exists", "--no-owner", "--no-privileges",
		"--file="+restoreSQL, dumpPath); err != nil {
		return fmt.Errorf("restore: pg_restore: %w", err)
	}
	if err := appendRevokeSQL(restoreSQL); err != nil {
		return err
	}
	if err := runTool(ctx, env, psqlTool, psqlRestoreArgs(restoreSQL)...); err != nil {
		return fmt.Errorf("restore: psql: %w", err)
	}
	return nil
}

// finishRestoreDB removes the transient SQL and brings an older snapshot's
// schema forward to this binary before the note tree is activated. Migration
// is transactional in the store. This runs after the database commit, so a
// failure here must keep the journal and the stage for recovery.
func finishRestoreDB(cfg config.Config, workDir string) error {
	restoreSQL := filepath.Join(workDir, "restore.sql")
	if err := os.Remove(restoreSQL); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("restore: remove staged SQL: %w", err)
	}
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
	return nil
}

// restageNotes rebuilds the staged note tree from the snapshot. Recovery
// calls it before resuming a database restore so a stage torn by a crash
// while it was being extracted is healed before the swap.
func restageNotes(ctx context.Context, snapDir, stageDir string, manifest Manifest) error {
	member, ok := manifest.Members[notesMemberName]
	if !ok {
		return fmt.Errorf("restore: manifest has no %s member", notesMemberName)
	}
	parent := filepath.Dir(stageDir)
	tmp, err := os.MkdirTemp(parent, restoreStagePattern)
	if err != nil {
		return fmt.Errorf("restore: create notes staging dir: %w", err)
	}
	defer os.RemoveAll(tmp)
	archive := filepath.Join(tmp, notesMemberName)
	if err := stageMember(filepath.Join(snapDir, notesMemberName), archive, member); err != nil {
		return err
	}
	if err := extractNotesArchive(ctx, tmp, archive); err != nil {
		return err
	}
	if err := os.Remove(archive); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("restore: remove staged archive: %w", err)
	}
	oldNotes := filepath.Join(stageDir, "notes")
	if err := os.RemoveAll(oldNotes); err != nil {
		return fmt.Errorf("restore: remove old staged notes: %w", err)
	}
	newNotes := filepath.Join(tmp, "notes")
	if _, err := os.Stat(newNotes); err == nil {
		if err := os.Rename(newNotes, oldNotes); err != nil {
			return fmt.Errorf("restore: install staged notes: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("restore: inspect staged notes: %w", err)
	}
	if err := syncDir(stageDir); err != nil {
		return fmt.Errorf("restore: sync staged notes: %w", err)
	}
	return nil
}

// installStagedDir swaps stageDir into dataDir. When dataDir exists it is moved
// to backupDir if one was reserved (preserving the previous tree), or removed
// when the target was empty or absent. It is shared by RestoreWithOptions and
// RecoverPending so an interrupted restore resumes the same way.
func installStagedDir(dataDir, stageDir, backupDir string) error {
	dataExists, err := pathExists(dataDir)
	if err != nil {
		return fmt.Errorf("restore: inspect data directory: %w", err)
	}
	if dataExists {
		if backupDir == "" {
			// An existing empty directory, plus any lock file, has to go so the
			// stage can take its place with one rename. Anything else is user
			// data and is never deleted, even when the journal has no backup.
			placeholder, err := dirOnlyLock(dataDir)
			if err != nil {
				return err
			}
			if !placeholder {
				return fmt.Errorf("restore: %s is not empty; refusing to replace it", dataDir)
			}
			if err := os.RemoveAll(dataDir); err != nil {
				return fmt.Errorf("restore: clear data directory: %w", err)
			}
		} else {
			backupExists, err := pathExists(backupDir)
			if err != nil {
				return fmt.Errorf("restore: inspect backup directory: %w", err)
			}
			if backupExists {
				// An interrupted swap already moved the old tree aside and a
				// later process recreated a placeholder at dataDir. Only a
				// directory holding at most our lock file may be discarded.
				placeholder, err := dirOnlyLock(dataDir)
				if err != nil {
					return err
				}
				if !placeholder {
					return fmt.Errorf("restore: %s is not empty and backup %s already exists", dataDir, backupDir)
				}
				if err := os.RemoveAll(dataDir); err != nil {
					return fmt.Errorf("restore: clear placeholder data directory: %w", err)
				}
			} else {
				if err := os.Rename(dataDir, backupDir); err != nil {
					return fmt.Errorf("restore: move current data aside: %w", err)
				}
				if err := syncDir(filepath.Dir(dataDir)); err != nil {
					return fmt.Errorf("restore: sync data directory parent: %w", err)
				}
			}
		}
	}
	if err := os.Rename(stageDir, dataDir); err != nil {
		return restoreFailed(fmt.Errorf("restore: install data directory: %w", err), backupDir)
	}
	if err := syncDir(filepath.Dir(dataDir)); err != nil {
		return fmt.Errorf("restore: sync data directory parent: %w", err)
	}
	return nil
}

// dirOnlyLock reports whether dir holds nothing but the datalock file. A
// missing directory counts as empty.
func dirOnlyLock(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return true, nil
		}
		return false, fmt.Errorf("restore: inspect %s: %w", dir, err)
	}
	for _, entry := range entries {
		if entry.Name() != datalock.FileName {
			return false, nil
		}
	}
	return true, nil
}

func pathExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

// verifyMember checks a snapshot member against the size and digest recorded
// in the manifest.
func verifyMember(path string, want Member) error {
	got, size, err := hashFile(path)
	if err != nil {
		return fmt.Errorf("restore: verify %s: %w", filepath.Base(path), err)
	}
	if size != want.Size {
		return fmt.Errorf("restore: %s size %d, manifest says %d", filepath.Base(path), size, want.Size)
	}
	if got != want.SHA256 {
		return fmt.Errorf("restore: %s sha256 %s, manifest says %s", filepath.Base(path), got, want.SHA256)
	}
	return nil
}

// RecoverPending completes an interrupted restore recorded in the journal
// beside cfg.DataDir, or removes a stale journal when the swap already
// happened. It is idempotent and safe to call when no restore is pending.
//
// Recovery locks the directory it operates on (the data directory if it
// exists, otherwise the staging directory) and never creates the data
// directory: a crash between the two renames leaves it missing, and creating
// it would break the swap.
func RecoverPending(ctx context.Context, cfg config.Config) error {
	if strings.TrimSpace(cfg.DataDir) == "" {
		return errors.New("restore: empty data directory")
	}
	dataDir, err := filepath.Abs(cfg.DataDir)
	if err != nil {
		return fmt.Errorf("restore: resolve data dir: %w", err)
	}
	l, err := readRestoreLog(dataDir)
	if err != nil {
		return err
	}
	if l == nil {
		return nil
	}

	dataExists, err := pathExists(l.DataDir)
	if err != nil {
		return fmt.Errorf("restore: inspect data directory: %w", err)
	}
	stageExists, err := pathExists(l.StageDir)
	if err != nil {
		return fmt.Errorf("restore: inspect staging directory: %w", err)
	}

	// Lock in the same order RestoreWithOptions does: the data directory (if
	// it exists), then the stage. Locking the stage before reading the journal
	// again is what makes recovery wait behind an in-flight restore instead of
	// stealing a stage the restore still holds.
	var dataLock, stageLock *datalock.Lock
	if dataExists {
		dataLock, err = datalock.AcquireExisting(l.DataDir)
		if err != nil {
			return fmt.Errorf("restore: lock data directory: %w", err)
		}
	}
	if stageExists {
		stageLock, err = datalock.Acquire(l.StageDir)
		if err != nil {
			return fmt.Errorf("restore: lock staged data: %w", err)
		}
	}
	defer func() {
		if stageLock != nil {
			_ = stageLock.Close()
		}
		if dataLock != nil {
			_ = dataLock.Close()
		}
	}()

	// Another process may have completed the recovery between the first read
	// and taking the lock. Re-read the journal while holding the lock so a
	// stale read cannot restore the database again after the swap.
	l, err = readRestoreLog(dataDir)
	if err != nil {
		return err
	}
	if l == nil {
		return nil
	}

	if l.Phase == RestorePhaseDBRestoring {
		stageExists, err := pathExists(l.StageDir)
		if err != nil {
			return fmt.Errorf("restore: inspect staging directory: %w", err)
		}
		if !stageExists {
			return fmt.Errorf("restore: pending restore needs staging directory %s, which is gone", l.StageDir)
		}
		if err := callRestoreHook(RestorePhaseDBRestoring); err != nil {
			return err
		}
		manifest, restoreTool, psqlTool, err := restorePreflight(ctx, cfg, l.Snapshot)
		if err != nil {
			return err
		}
		member, ok := manifest.Members[dbMemberName]
		if !ok {
			return fmt.Errorf("restore: manifest has no %s member", dbMemberName)
		}
		dumpPath := filepath.Join(l.Snapshot, dbMemberName)
		if err := verifyMember(dumpPath, member); err != nil {
			return err
		}
		// Heal a stage whose note tree was torn while it was being extracted.
		// The archive is verified again, so recovery never activates an
		// unverified tree.
		if err := restageNotes(ctx, l.Snapshot, l.StageDir, manifest); err != nil {
			return err
		}
		if err := restoreCommit(ctx, cfg, dumpPath, l.StageDir, restoreTool, psqlTool); err != nil {
			// A db_restoring journal cannot distinguish a restore that died
			// before psql from one that committed psql and died before the
			// journal reached db_ready. Deleting the journal here could pair
			// a restored database with the old note tree, so keep the journal
			// and the stage and let the next start retry the idempotent
			// restore.
			return err
		}
		if err := callRestoreHook(restorePhaseDBCommitted); err != nil {
			return err
		}
		if err := finishRestoreDB(cfg, l.StageDir); err != nil {
			return err
		}
		if err := os.Remove(filepath.Join(l.StageDir, dbMemberName)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("restore: remove staged dump: %w", err)
		}
		l.Phase = RestorePhaseDBReady
		if err := writeRestoreLog(l.DataDir, *l); err != nil {
			return err
		}
		if err := callRestoreHook(RestorePhaseDBReady); err != nil {
			return err
		}
	}

	// Swap phase, shared by db_restoring recovery after the database is ready
	// and by a journal already at db_ready.
	dataExists, err = pathExists(l.DataDir)
	if err != nil {
		return fmt.Errorf("restore: inspect data directory: %w", err)
	}
	stageExists, err = pathExists(l.StageDir)
	if err != nil {
		return fmt.Errorf("restore: inspect staging directory: %w", err)
	}
	if !stageExists {
		if dataExists {
			// Stale journal: the swap already completed and the stage is gone.
			return removeRestoreLog(l.DataDir)
		}
		return fmt.Errorf("restore: pending restore has neither staging directory %s nor data directory %s", l.StageDir, l.DataDir)
	}
	if stageLock == nil {
		// The data directory existed and was locked; lock the stage too so the
		// new data directory is locked the instant it appears.
		stageLock, err = datalock.Acquire(l.StageDir)
		if err != nil {
			return fmt.Errorf("restore: lock staged data: %w", err)
		}
	}
	if err := installStagedDir(l.DataDir, l.StageDir, l.BackupDir); err != nil {
		return err
	}
	if err := callRestoreHook(restorePhaseDirSwapped); err != nil {
		return err
	}
	return removeRestoreLog(l.DataDir)
}
