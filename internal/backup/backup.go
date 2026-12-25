// Package backup creates and restores portable snapshots of a notebook
// deployment. A snapshot is self-describing: a pg_dump custom-format archive
// of the relational database, a zstd tar of the note tree, and a manifest with
// sizes and SHA-256 digests. Restore verifies every digest before touching
// live data.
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
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"notebook/internal/config"
	"notebook/internal/note"
	"notebook/internal/store"
)

const (
	dbMemberName    = "notebook.dump"
	notesMemberName = "notes.tar.zst"
	manifestName    = "manifest.json"

	// manifestFormatVersion is the snapshot layout this binary reads and
	// writes. Version 1 held a SQLite notebook.db and is refused on restore.
	manifestFormatVersion = 2

	// Retention keeps the newest snapshots. Lead ruling D overrides the
	// design's 30 copies: a daily backup with two weeks of history.
	keepSnapshots = 14
)

// Version is recorded in every manifest so an old snapshot is recognisable.
// It is a variable so the build can stamp it later.
var Version = "dev"

// nowFunc is time.Now, replaced in tests that need several snapshots to share
// one second and therefore exercise the numeric-suffix naming.
var nowFunc = time.Now

// snapshotPublishHook, when non-nil, runs after the staging directory is
// fsynced and before it is renamed to its final timestamp name. Tests use it
// to inject failures and to observe that the final name does not exist yet.
var snapshotPublishHook func(stagingDir string) error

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
	FormatVersion int               `json:"formatVersion"`
	SchemaVersion int               `json:"schemaVersion"`
	CreatedAt     time.Time         `json:"createdAt"`
	ToolVersion   string            `json:"toolVersion"`
	Counts        Counts            `json:"counts"`
	Members       map[string]Member `json:"members"`
}

// Snapshot is one completed backup on disk.
type Snapshot struct {
	Path      string
	CreatedAt time.Time
	Manifest  Manifest
}

// Create writes a snapshot under <data>/backups/<UTC timestamp>/ and returns
// it. The database member is a pg_dump custom-format archive of the whole
// database (or of the single schema named by the DSN's search_path, which is
// how tests isolate themselves). Older local snapshots beyond the retention
// count are pruned only after the new snapshot is fully written and synced.
func Create(ctx context.Context, cfg config.Config) (Snapshot, error) {
	if strings.TrimSpace(cfg.DataDir) == "" {
		return Snapshot{}, errors.New("backup: empty data directory")
	}
	if strings.TrimSpace(cfg.DatabaseURL) == "" {
		return Snapshot{}, errors.New("backup: database URL required")
	}
	dataDir, err := filepath.Abs(cfg.DataDir)
	if err != nil {
		return Snapshot{}, fmt.Errorf("backup: resolve data dir: %w", err)
	}
	dumpTool := toolPath(cfg.PGDumpPath, "pg_dump")

	db, err := store.Open(cfg.DatabaseURL)
	if err != nil {
		return Snapshot{}, fmt.Errorf("backup: open database: %w", err)
	}
	if err := db.Migrate(); err != nil {
		_ = db.Close()
		return Snapshot{}, fmt.Errorf("backup: migrate database: %w", err)
	}
	serverMajor, err := db.ServerMajorVersion(ctx)
	if err != nil {
		_ = db.Close()
		return Snapshot{}, fmt.Errorf("backup: read server version: %w", err)
	}
	if err := checkToolVersion(ctx, dumpTool, serverMajor); err != nil {
		_ = db.Close()
		return Snapshot{}, fmt.Errorf("backup: pg_dump: %w", err)
	}
	live, trashed, err := db.CountNoteRows(ctx)
	if err != nil {
		_ = db.Close()
		return Snapshot{}, fmt.Errorf("backup: count notes: %w", err)
	}
	if err := db.Close(); err != nil {
		return Snapshot{}, fmt.Errorf("backup: close database: %w", err)
	}

	createdAt := nowFunc().UTC().Truncate(time.Second)
	backupsDir := filepath.Join(dataDir, "backups")
	if err := os.MkdirAll(backupsDir, 0o700); err != nil {
		return Snapshot{}, fmt.Errorf("backup: create backups dir: %w", err)
	}
	stagingDir, err := os.MkdirTemp(backupsDir, ".staging-")
	if err != nil {
		return Snapshot{}, fmt.Errorf("backup: create staging dir: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(stagingDir)
		}
	}()

	if err := runPGDump(ctx, cfg.DatabaseURL, dumpTool, filepath.Join(stagingDir, dbMemberName)); err != nil {
		return Snapshot{}, fmt.Errorf("backup: pg_dump: %w", err)
	}

	notesMember := filepath.Join(stagingDir, notesMemberName)
	if err := writeNotesArchive(ctx, filepath.Join(dataDir, "notes"), notesMember); err != nil {
		return Snapshot{}, err
	}

	members := make(map[string]Member, 2)
	for _, name := range []string{dbMemberName, notesMemberName} {
		path := filepath.Join(stagingDir, name)
		if err := syncFile(path); err != nil {
			return Snapshot{}, fmt.Errorf("backup: sync %s: %w", name, err)
		}
		m, err := describeMember(path)
		if err != nil {
			return Snapshot{}, err
		}
		members[name] = m
	}
	manifest := Manifest{
		FormatVersion: manifestFormatVersion,
		SchemaVersion: store.SchemaVersion,
		CreatedAt:     createdAt,
		ToolVersion:   Version,
		Counts:        Counts{Notes: live, Trashed: trashed},
		Members:       members,
	}
	if err := writeManifest(filepath.Join(stagingDir, manifestName), manifest); err != nil {
		return Snapshot{}, err
	}
	if err := syncDir(stagingDir); err != nil {
		return Snapshot{}, err
	}

	snapshotDir, err := nextSnapshotPath(backupsDir, createdAt)
	if err != nil {
		return Snapshot{}, err
	}
	if snapshotPublishHook != nil {
		if err := snapshotPublishHook(stagingDir); err != nil {
			return Snapshot{}, fmt.Errorf("backup: publish snapshot: %w", err)
		}
	}
	if err := os.Rename(stagingDir, snapshotDir); err != nil {
		return Snapshot{}, fmt.Errorf("backup: publish snapshot: %w", err)
	}
	cleanup = false
	if err := syncDir(backupsDir); err != nil {
		return Snapshot{}, fmt.Errorf("backup: sync backups dir: %w", err)
	}

	// Prune only once the new snapshot is complete: the snapshot just printed
	// to stdout must never be one of the directories retention removes.
	if err := prune(dataDir, keepSnapshots, snapshotDir); err != nil {
		// The new snapshot is safe; retention housekeeping is best effort.
		slog.Warn("backup: prune old snapshots", "error", err)
	}
	return Snapshot{Path: snapshotDir, CreatedAt: createdAt, Manifest: manifest}, nil
}

// toolPath returns the configured PostgreSQL client executable or its bare
// name so exec resolves it through PATH.
func toolPath(configured, name string) string {
	if strings.TrimSpace(configured) == "" {
		return name
	}
	return configured
}

// pgEnv builds the environment for a PostgreSQL client tool from dsn. The DSN
// itself never appears in argv (ps would expose its password); the client
// reads host, port, user, password, database, TLS and timeout settings from
// PG* variables, and a DSN search_path becomes PGOPTIONS so schema-isolated
// tests restore and dump only their own schema. It also returns the schemas
// named by search_path.
func pgEnv(dsn string) ([]string, []string, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, nil, err
	}
	env := os.Environ()
	env = setEnv(env, "PGHOST", cfg.Host)
	env = setEnv(env, "PGPORT", strconv.Itoa(int(cfg.Port)))
	env = setEnv(env, "PGUSER", cfg.User)
	env = setEnv(env, "PGPASSWORD", cfg.Password)
	env = setEnv(env, "PGDATABASE", cfg.Database)
	env = setEnv(env, "PGSSLMODE", pgSSLMode(cfg))
	if cfg.ConnectTimeout > 0 {
		secs := int64((cfg.ConnectTimeout + time.Second - 1) / time.Second)
		env = setEnv(env, "PGCONNECT_TIMEOUT", strconv.FormatInt(secs, 10))
	}
	if app := cfg.RuntimeParams["application_name"]; app != "" {
		env = setEnv(env, "PGAPPNAME", app)
	}
	// pgx stores certificate paths only as loaded TLS state, so recover the
	// file names from the DSN for libpq clients that need to load them too.
	for _, p := range []struct{ param, env string }{
		{"sslrootcert", "PGSSLROOTCERT"},
		{"sslcert", "PGSSLCERT"},
		{"sslkey", "PGSSLKEY"},
	} {
		if v := dsnParam(dsn, p.param); v != "" {
			env = setEnv(env, p.env, v)
		}
	}
	var schemas []string
	if sp := strings.TrimSpace(cfg.RuntimeParams["search_path"]); sp != "" {
		// Replace an inherited PGOPTIONS too: the DSN's search_path must win.
		env = setEnv(env, "PGOPTIONS", "-c search_path="+sp)
		for _, s := range strings.Split(sp, ",") {
			if s = strings.TrimSpace(s); s != "" {
				schemas = append(schemas, s)
			}
		}
	}
	return env, schemas, nil
}

// pgSSLMode maps the TLS state pgx resolved from the DSN back to the libpq
// sslmode name, so pg_dump and psql negotiate TLS the same way the store does.
// pgx does not retain the original sslmode string.
func pgSSLMode(cfg *pgx.ConnConfig) string {
	if cfg.TLSConfig == nil {
		for _, fb := range cfg.Fallbacks {
			if fb.TLSConfig != nil {
				return "allow"
			}
		}
		return "disable"
	}
	for _, fb := range cfg.Fallbacks {
		if fb.TLSConfig == nil {
			return "prefer"
		}
	}
	if cfg.TLSConfig.InsecureSkipVerify {
		if cfg.TLSConfig.VerifyPeerCertificate != nil {
			return "verify-ca"
		}
		return "require"
	}
	return "verify-full"
}

// dsnParam extracts one libpq connection parameter from a URL or keyword DSN.
// pgx parses the full DSN; this only reads values, such as certificate paths,
// that pgx discards after loading them into its TLS configuration.
func dsnParam(dsn, key string) string {
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		if err != nil {
			return ""
		}
		return u.Query().Get(key)
	}
	for i := 0; i < len(dsn); {
		for i < len(dsn) && isDSNSpace(dsn[i]) {
			i++
		}
		if i >= len(dsn) {
			return ""
		}
		start := i
		for i < len(dsn) && !isDSNSpace(dsn[i]) && dsn[i] != '=' {
			i++
		}
		name := dsn[start:i]
		for i < len(dsn) && isDSNSpace(dsn[i]) {
			i++
		}
		if i >= len(dsn) || dsn[i] != '=' {
			continue
		}
		for i < len(dsn) && (dsn[i] == '=' || isDSNSpace(dsn[i])) {
			i++
		}
		var value strings.Builder
		if i < len(dsn) && dsn[i] == '\'' {
			i++
			for i < len(dsn) {
				if dsn[i] == '\\' && i+1 < len(dsn) {
					value.WriteByte(dsn[i+1])
					i += 2
					continue
				}
				if dsn[i] == '\'' {
					i++
					break
				}
				value.WriteByte(dsn[i])
				i++
			}
		} else {
			for i < len(dsn) && !isDSNSpace(dsn[i]) {
				value.WriteByte(dsn[i])
				i++
			}
		}
		if name == key {
			return value.String()
		}
	}
	return ""
}

func isDSNSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r'
}

func setEnv(env []string, key, value string) []string {
	prefix := key + "="
	for i, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			env[i] = prefix + value
			return env
		}
	}
	return append(env, prefix+value)
}

var toolVersionRE = regexp.MustCompile(`\(PostgreSQL\)\s+(\d+)`)

// checkToolVersion verifies a PostgreSQL client executable exists and has the
// same major version as the server. A dump made by a newer pg_dump may not
// load into the server, and an old client may not understand its catalog.
func checkToolVersion(ctx context.Context, bin string, serverMajor int) error {
	out, err := exec.CommandContext(ctx, bin, "--version").CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("%s: %w: %s", bin, err, msg)
		}
		return fmt.Errorf("%s: %w", bin, err)
	}
	m := toolVersionRE.FindStringSubmatch(string(out))
	if m == nil {
		return fmt.Errorf("%s: unrecognized --version output %q", bin, strings.TrimSpace(string(out)))
	}
	major, err := strconv.Atoi(m[1])
	if err != nil {
		return fmt.Errorf("%s: unrecognized --version output %q", bin, strings.TrimSpace(string(out)))
	}
	if major != serverMajor {
		return fmt.Errorf("%s is major version %d, server is %d", bin, major, serverMajor)
	}
	return nil
}

// runPGDump writes a custom-format dump of the database to dest. A DSN with
// search_path dumps only those schemas so a shared test database never captures
// other tests' schemas; a production DSN without search_path dumps the whole
// database.
func runPGDump(ctx context.Context, dsn, bin, dest string) error {
	env, schemas, err := pgEnv(dsn)
	if err != nil {
		return fmt.Errorf("parse database URL: %w", err)
	}
	args := []string{"--format=custom", "--no-owner", "--no-privileges", "--file=" + dest}
	for _, schema := range schemas {
		args = append(args, "--schema="+schema)
	}
	return runTool(ctx, env, bin, args...)
}

// runTool runs a PostgreSQL client executable with env and returns a clear
// error including the command's output.
func runTool(ctx context.Context, env []string, bin string, args ...string) error {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return fmt.Errorf("%s: %w: %s", bin, err, msg)
		}
		return fmt.Errorf("%s: %w", bin, err)
	}
	return nil
}

// nextSnapshotPath returns the next free timestamp-named path under backups.
// The snapshot is built in a hidden staging directory and renamed here in one
// step, so this path must not exist until the rename publishes it.
func nextSnapshotPath(backups string, createdAt time.Time) (string, error) {
	base := createdAt.Format("20060102T150405Z")
	for i := 0; ; i++ {
		name := base
		if i > 0 {
			name = fmt.Sprintf("%s-%d", base, i)
		}
		p := filepath.Join(backups, name)
		_, err := os.Lstat(p)
		if errors.Is(err, os.ErrNotExist) {
			return p, nil
		}
		if err != nil {
			return "", fmt.Errorf("backup: choose snapshot dir: %w", err)
		}
	}
}

// prune removes the oldest snapshot directories, keeping the newest keep plus
// protect, the snapshot Create just finished.
//
// Ordering is by directory modification time, not by name. Names are not
// chronology: a snapshot made in a second whose directory was pruned reuses the
// bare timestamp name, and "-2" sorts before "-10", so a name-ordered sort can
// put the newest snapshot at the deleted end. mtime is when the directory was
// created; ties fall back to the name so the order stays deterministic.
func prune(dataDir string, keep int, protect string) error {
	backups := filepath.Join(dataDir, "backups")
	entries, err := os.ReadDir(backups)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	type snapshotDir struct {
		path string
		mod  time.Time
	}
	var dirs []snapshotDir
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		// Hidden directories are in-progress staging directories (for example
		// after a crash) or unrelated tooling. They are never snapshots and
		// must not count toward retention or be evicted.
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		dirs = append(dirs, snapshotDir{path: filepath.Join(backups, e.Name()), mod: info.ModTime()})
	}
	sort.Slice(dirs, func(i, j int) bool {
		if !dirs[i].mod.Equal(dirs[j].mod) {
			return dirs[i].mod.Before(dirs[j].mod)
		}
		return dirs[i].path < dirs[j].path
	})

	protect = filepath.Clean(protect)
	others := 0
	for _, d := range dirs {
		if d.path != protect {
			others++
		}
	}
	toDelete := others - keep
	// Walk oldest first; the protected snapshot is skipped wherever it sits.
	for _, d := range dirs {
		if toDelete <= 0 {
			break
		}
		if d.path == protect {
			continue
		}
		if err := os.RemoveAll(d.path); err != nil {
			return err
		}
		toDelete--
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

// purgeHookAfterScan, when non-nil, runs once after Purge has listed the
// candidates and before it removes any of them. Tests use it to land a restore
// inside that window; production never sets it.
var purgeHookAfterScan func()

// Purge permanently deletes trashed notes whose deleted_at is at or before
// now-olderThan. The row is removed first with a compare-and-swap on the
// deleted_at this pass observed; only a winning delete removes the directory.
// A note restored between the scan and the delete therefore keeps both its row
// and its directory, while a failure after the row is gone leaves an orphan
// directory that the next reindex and purge recognise as trash again.
func Purge(ctx context.Context, cfg config.Config, olderThan time.Duration) (PurgeStats, error) {
	var st PurgeStats
	if strings.TrimSpace(cfg.DataDir) == "" {
		return st, errors.New("purge: empty data directory")
	}
	if strings.TrimSpace(cfg.DatabaseURL) == "" {
		return st, errors.New("purge: database URL required")
	}
	dataDir, err := filepath.Abs(cfg.DataDir)
	if err != nil {
		return st, err
	}
	db, err := store.Open(cfg.DatabaseURL)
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
	type candidate struct {
		row store.IndexRow
		dir string
	}
	var candidates []candidate
	for _, row := range rows {
		if row.DeletedAt == nil || row.DeletedAt.After(cutoff) {
			continue
		}
		dir, err := note.TrashDir(dataDir, row.UserID, row.ID)
		if err != nil {
			return st, fmt.Errorf("purge: note %s: %w", row.ID, err)
		}
		candidates = append(candidates, candidate{row: row, dir: dir})
	}
	if purgeHookAfterScan != nil {
		purgeHookAfterScan()
	}
	for _, c := range candidates {
		if err := ctx.Err(); err != nil {
			return st, err
		}
		files, err := countFiles(c.dir)
		if err != nil {
			return st, fmt.Errorf("purge: count %s: %w", c.dir, err)
		}
		won, err := db.DeleteNoteRowIfDeleted(ctx, c.row.ID, *c.row.DeletedAt)
		if err != nil {
			return st, err
		}
		if !won {
			// The note was restored (or re-deleted at another instant) after
			// the scan; it is live data again, not ours to remove.
			continue
		}
		if err := os.RemoveAll(c.dir); err != nil {
			return st, fmt.Errorf("purge: remove %s: %w", c.dir, err)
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

func syncFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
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
