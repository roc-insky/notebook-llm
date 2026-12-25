// Command notebook serves the notebook web app and its maintenance verbs.
//
// With no subcommand it behaves like `notebook serve`: the same flags and the
// same listener. The maintenance verbs share the data directory layout and the
// store, but never start the HTTP server.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"notebook/internal/account"
	"notebook/internal/auth"
	"notebook/internal/backup"
	"notebook/internal/config"
	"notebook/internal/datalock"
	"notebook/internal/httpapi"
	"notebook/internal/migrate"
	"notebook/internal/reindex"
	"notebook/internal/render"
	"notebook/internal/store"
)

const cliActor = "cli"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run dispatches one invocation and returns the process exit code. stdout is
// reserved for machine-consumable results (a generated password, a snapshot
// path); humans read progress on stderr.
func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return serve(nil, stdout, stderr)
	}
	switch args[0] {
	case "serve":
		return serve(args[1:], stdout, stderr)
	case "user":
		return userCmd(args[1:], stdout, stderr)
	case "reindex":
		return reindexCmd(args[1:], stdout, stderr)
	case "backup":
		return backupCmd(args[1:], stdout, stderr)
	case "restore":
		return restoreCmd(args[1:], stdout, stderr)
	case "purge":
		return purgeCmd(args[1:], stdout, stderr)
	case "render":
		return renderCmd(args[1:], stdout, stderr)
	case "migrate-sqlite":
		return migrateSQLiteCmd(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		usage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "notebook: unknown command %q\n\n", args[0])
		usage(stderr)
		return 2
	}
}

func usage(w io.Writer) {
	fmt.Fprint(w, `notebook - local markdown notebook server

Usage:
  notebook [serve] [-addr ADDR] [-data DIR] [-chromium PATH] [-db URL]
  notebook user add -username NAME [-admin] [-password PW] [-data DIR] [-db URL]
  notebook user list [-data DIR] [-db URL]
  notebook user reset-password -username NAME [-data DIR] [-db URL]
  notebook user disable|enable -username NAME [-data DIR] [-db URL]
  notebook reindex [-dry-run] [-data DIR] [-db URL]
  notebook backup [-now] [-offsite DIR] [-data DIR] [-db URL]
  notebook restore <snapshot> [-force] [-from PATH] [-data DIR] [-db URL]
                      flags may come before or after <snapshot>
  notebook purge [-older-than DAYS] [-data DIR] [-db URL]
  notebook render -stale|-all [-data DIR] [-db URL]
  notebook migrate-sqlite [-data DIR] -db DSN

Run 'notebook help' for this table. -data defaults to ./data; -db defaults to
NOTEBOOK_DATABASE_URL. Every command that reads or writes the index needs a
PostgreSQL database. Only one notebook process may use a data directory at a time.
`)
}

// serve starts the HTTP server and the render worker. It is the default verb.
func serve(args []string, stdout, stderr io.Writer) int {
	cfg, err := config.Load(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			usage(stdout)
			return 0
		}
		fmt.Fprintf(stderr, "notebook: %v\n", err)
		return 2
	}
	if cfg.ChromiumPath == "" {
		cfg.ChromiumPath = defaultChromium()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Hold the data-directory lock for the whole process: a second serve would
	// otherwise share the store, and its startup render reset would steal the
	// first one's in-flight render. A pending restore journal is completed
	// before the lock is held, because recovery takes its own lock and may be
	// resuming a swap that left the data directory missing.
	lock, err := acquireDataLock(ctx, cfg)
	if err != nil {
		return failf(stderr, "%v", err)
	}
	defer lock.Close()
	db, err := store.OpenWithOptions(cfg.DatabaseURL, store.Options{MaxOpenConns: cfg.DBMaxConns})
	if err != nil {
		fmt.Fprintf(stderr, "notebook: open database: %v\n", err)
		return 1
	}
	if err := db.Migrate(); err != nil {
		_ = db.Close()
		fmt.Fprintf(stderr, "notebook: migrate database: %v\n", err)
		return 1
	}

	worker := render.NewWorker(db, render.NewChromedpRenderer(cfg.ChromiumPath), cfg.DataDir)
	workerDone := make(chan struct{})
	workerReady := make(chan struct{})
	go func() {
		defer close(workerDone)
		worker.RunReady(ctx, workerReady)
	}()
	// Start listening only after the worker has requeued the renders a previous
	// process left in 'rendering', so no request can observe a row the reset is
	// about to overwrite.
	select {
	case <-workerReady:
	case <-ctx.Done():
		waitWorker(workerDone)
		if err := db.Close(); err != nil {
			fmt.Fprintf(stderr, "notebook: close database: %v\n", err)
			return 1
		}
		return 0
	}

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           httpapi.New(cfg, httpapi.Deps{DB: db, Queue: worker}),
		ReadHeaderTimeout: 10 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		fmt.Fprintf(stderr, "notebook: listening on http://%s (data %s)\n", cfg.Addr, cfg.DataDir)
		errCh <- srv.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintf(stderr, "notebook: serve: %v\n", err)
			stop()
			waitWorker(workerDone)
			_ = db.Close()
			return 1
		}
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		fmt.Fprintf(stderr, "notebook: shutdown: %v\n", err)
	}
	// The worker's final CAS write-backs use context.WithoutCancel, so stop it
	// and wait before closing the database handle it still holds.
	stop()
	waitWorker(workerDone)
	if err := db.Close(); err != nil {
		fmt.Fprintf(stderr, "notebook: close database: %v\n", err)
		return 1
	}
	return 0
}

// waitWorker bounds the wait for a render that is already in flight. The worker
// checks ctx between notes, so this only matters for a slow Chrome call.
func waitWorker(done <-chan struct{}) {
	select {
	case <-done:
	case <-time.After(15 * time.Second):
	}
}

// defaultChromium finds a Chrome/Chromium binary when -chromium is omitted.
// An empty result is not fatal: serving still works, renders fail and are
// recorded as failed.
func defaultChromium() string {
	for _, name := range []string{"chromium", "chromium-browser", "google-chrome", "google-chrome-stable", "chrome"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	if runtime.GOOS == "darwin" {
		const macChrome = "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"
		if info, err := os.Stat(macChrome); err == nil && !info.IsDir() {
			return macChrome
		}
	}
	return ""
}

// storeHandle is an open index together with the data-directory lock held for
// the command's lifetime. Every verb that opens the store goes through
// openStore, so a second notebook process fails fast instead of sharing the
// database, stealing an in-flight render, or writing through a restore.
type storeHandle struct {
	*store.DB
	lock *datalock.Lock
}

// Close releases the database and then the lock. The order matters: the lock
// must outlive the last store write.
func (h *storeHandle) Close() error {
	if h == nil {
		return nil
	}
	err := h.DB.Close()
	if lockErr := h.lock.Close(); err == nil {
		err = lockErr
	}
	return err
}

// dataLockAcquiredHook, when non-nil, runs after the data lock is acquired and
// before the pending-restore re-check. Tests use it to simulate a restore that
// crashed and released its lock in the check/acquire window.
var dataLockAcquiredHook func()

// acquireDataLock completes any pending restore and takes the exclusive
// data-directory lock. The pending check is repeated after the lock is held:
// a restore can crash between the first check and the acquire, and acting on
// the half-restored tree is exactly what the journal exists to prevent.
func acquireDataLock(ctx context.Context, cfg config.Config) (*datalock.Lock, error) {
	for {
		if err := ensureNoPendingRestore(ctx, cfg); err != nil {
			return nil, err
		}
		lock, err := datalock.Acquire(cfg.DataDir)
		if err != nil {
			return nil, err
		}
		if dataLockAcquiredHook != nil {
			dataLockAcquiredHook()
		}
		pending, err := backup.PendingRestore(cfg.DataDir)
		if err != nil {
			_ = lock.Close()
			return nil, err
		}
		if !pending {
			return lock, nil
		}
		// A restore started between the journal check and taking the lock won
		// the race; release the lock and recover before trying again.
		if err := lock.Close(); err != nil {
			return nil, fmt.Errorf("release data lock: %w", err)
		}
	}
}

// ensureNoPendingRestore completes an interrupted restore before the caller
// takes the data-directory lock. Recovery takes its own lock on the directory
// it operates on, so callers must not already hold the data lock.
func ensureNoPendingRestore(ctx context.Context, cfg config.Config) error {
	pending, err := backup.PendingRestore(cfg.DataDir)
	if err != nil {
		return err
	}
	if !pending {
		return nil
	}
	// Commands that build their config from flags alone have no tool paths;
	// recovery needs the same env-configured client binaries as backup does.
	if cfg.PGRestorePath == "" || cfg.PSQLPath == "" {
		_, restoreTool, psqlTool := config.ToolPaths()
		if cfg.PGRestorePath == "" {
			cfg.PGRestorePath = restoreTool
		}
		if cfg.PSQLPath == "" {
			cfg.PSQLPath = psqlTool
		}
	}
	if err := backup.RecoverPending(ctx, cfg); err != nil {
		return fmt.Errorf("recover pending restore: %w", err)
	}
	return nil
}

// openStore locks cfg.DataDir and opens the PostgreSQL store, migrating it to
// the current schema. Callers own the handle and must Close it.
func openStore(cfg config.Config) (*storeHandle, error) {
	if strings.TrimSpace(cfg.DataDir) == "" {
		return nil, errors.New("empty data directory")
	}
	if strings.TrimSpace(cfg.DatabaseURL) == "" {
		return nil, errors.New("database URL required: pass -db or set NOTEBOOK_DATABASE_URL")
	}
	// Finish any interrupted restore before taking the lock: its journal owns
	// the data directory until the database and the tree agree again. The
	// pending check is repeated under the lock to close the check/acquire race.
	lock, err := acquireDataLock(context.Background(), cfg)
	if err != nil {
		return nil, err
	}
	db, err := store.OpenWithOptions(cfg.DatabaseURL, store.Options{MaxOpenConns: cfg.DBMaxConns})
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	if err := db.Migrate(); err != nil {
		_ = db.Close()
		_ = lock.Close()
		return nil, err
	}
	return &storeHandle{DB: db, lock: lock}, nil
}

func dataFlag(fs *flag.FlagSet) *string {
	return fs.String("data", config.DefaultDataDir, "data directory")
}

// failf prints a verb error and returns the conventional exit code.
func failf(stderr io.Writer, format string, args ...any) int {
	fmt.Fprintf(stderr, "notebook: "+format+"\n", args...)
	return 1
}

func userCmd(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "notebook: user needs a subcommand: add, list, reset-password, disable, enable")
		return 2
	}
	switch args[0] {
	case "add":
		return userAdd(args[1:], stdout, stderr)
	case "list":
		return userList(args[1:], stdout, stderr)
	case "reset-password":
		return userResetPassword(args[1:], stdout, stderr)
	case "disable", "enable":
		return userSetDisabled(args[0] == "disable", args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "notebook: unknown user command %q\n", args[0])
		return 2
	}
}

func userAdd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("notebook user add", flag.ContinueOnError)
	fs.SetOutput(stderr)
	data := dataFlag(fs)
	dsn := config.AddDBFlag(fs)
	username := fs.String("username", "", "account name")
	admin := fs.Bool("admin", false, "grant the admin role")
	password := fs.String("password", "", "set this password instead of generating one")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	name, err := account.NormalizeUsername(*username)
	if err != nil {
		return failf(stderr, "%v", err)
	}
	pw := *password
	generated := pw == ""
	if generated {
		if pw, err = account.NewTempPassword(); err != nil {
			return failf(stderr, "%v", err)
		}
	}
	if err := account.ValidatePassword(pw); err != nil {
		return failf(stderr, "%v", err)
	}
	hash, err := auth.HashPassword(pw)
	if err != nil {
		return failf(stderr, "hash password: %v", err)
	}
	id, err := account.NewUserID()
	if err != nil {
		return failf(stderr, "%v", err)
	}
	role := store.RoleUser
	if *admin {
		role = store.RoleAdmin
	}

	db, err := openStore(config.Config{DataDir: *data, DatabaseURL: *dsn})
	if err != nil {
		return failf(stderr, "open store: %v", err)
	}
	defer db.Close()
	u := store.User{ID: id, Username: name, Hash: hash, Role: role, CreatedAt: time.Now().UTC()}
	if err := db.CreateUser(context.Background(), u); err != nil {
		if errors.Is(err, store.ErrDuplicate) {
			return failf(stderr, "username %q already exists", name)
		}
		return failf(stderr, "create user: %v", err)
	}
	auditWarn(stderr, db.DB, store.AuditCreateUser, id)

	if generated {
		// stdout carries exactly the password so a script can capture it.
		fmt.Fprintln(stdout, pw)
	}
	fmt.Fprintf(stderr, "notebook: created user %s (%s)\n", name, role)
	return 0
}

func userList(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("notebook user list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	data := dataFlag(fs)
	dsn := config.AddDBFlag(fs)
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	db, err := openStore(config.Config{DataDir: *data, DatabaseURL: *dsn})
	if err != nil {
		return failf(stderr, "open store: %v", err)
	}
	defer db.Close()
	users, err := db.ListUsers(context.Background())
	if err != nil {
		return failf(stderr, "list users: %v", err)
	}
	tw := tabwriter.NewWriter(stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tUSERNAME\tROLE\tDISABLED\tCREATED")
	for _, u := range users {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%t\t%s\n", u.ID, u.Username, u.Role, u.Disabled, u.CreatedAt.Format(time.RFC3339))
	}
	if err := tw.Flush(); err != nil {
		return failf(stderr, "write users: %v", err)
	}
	return 0
}

func userResetPassword(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("notebook user reset-password", flag.ContinueOnError)
	fs.SetOutput(stderr)
	data := dataFlag(fs)
	dsn := config.AddDBFlag(fs)
	username := fs.String("username", "", "account name")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	name, err := account.NormalizeUsername(*username)
	if err != nil {
		return failf(stderr, "%v", err)
	}
	db, err := openStore(config.Config{DataDir: *data, DatabaseURL: *dsn})
	if err != nil {
		return failf(stderr, "open store: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	u, err := db.UserByName(ctx, name)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return failf(stderr, "unknown user %q", name)
		}
		return failf(stderr, "look up user: %v", err)
	}
	pw, err := account.NewTempPassword()
	if err != nil {
		return failf(stderr, "%v", err)
	}
	hash, err := auth.HashPassword(pw)
	if err != nil {
		return failf(stderr, "hash password: %v", err)
	}
	if err := db.SetUserPassword(ctx, u.ID, hash); err != nil {
		return failf(stderr, "set password: %v", err)
	}
	// A reset must evict existing sessions, otherwise a stolen cookie outlives
	// the credential it was issued for.
	if err := db.DeleteUserSessions(ctx, u.ID); err != nil {
		return failf(stderr, "delete sessions: %v", err)
	}
	auditWarn(stderr, db.DB, store.AuditResetPassword, u.ID)
	fmt.Fprintln(stdout, pw)
	fmt.Fprintf(stderr, "notebook: reset password for %s\n", name)
	return 0
}

func userSetDisabled(disable bool, args []string, stdout, stderr io.Writer) int {
	verb := "enable"
	if disable {
		verb = "disable"
	}
	fs := flag.NewFlagSet("notebook user "+verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	data := dataFlag(fs)
	dsn := config.AddDBFlag(fs)
	username := fs.String("username", "", "account name")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	name, err := account.NormalizeUsername(*username)
	if err != nil {
		return failf(stderr, "%v", err)
	}
	db, err := openStore(config.Config{DataDir: *data, DatabaseURL: *dsn})
	if err != nil {
		return failf(stderr, "open store: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	u, err := db.UserByName(ctx, name)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return failf(stderr, "unknown user %q", name)
		}
		return failf(stderr, "look up user: %v", err)
	}
	if err := db.SetUserDisabledGuarded(ctx, u.ID, disable); err != nil {
		if errors.Is(err, store.ErrLastAdmin) {
			return failf(stderr, "refusing to disable the last enabled admin")
		}
		return failf(stderr, "%s user: %v", verb, err)
	}
	if disable {
		auditWarn(stderr, db.DB, store.AuditDisableUser, u.ID)
	} else {
		auditWarn(stderr, db.DB, store.AuditEnableUser, u.ID)
	}
	fmt.Fprintf(stdout, "%s %s\n", verb, name)
	return 0
}

// auditWarn records a CLI action but never turns a successful mutation into a
// failure because the audit insert alone failed.
func auditWarn(stderr io.Writer, db *store.DB, action, target string) {
	if err := db.AppendAudit(context.Background(), cliActor, action, target); err != nil {
		fmt.Fprintf(stderr, "notebook: warning: audit %s: %v\n", action, err)
	}
}

func reindexCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("notebook reindex", flag.ContinueOnError)
	fs.SetOutput(stderr)
	data := dataFlag(fs)
	dsn := config.AddDBFlag(fs)
	dryRun := fs.Bool("dry-run", false, "report changes without writing them")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	ctx := context.Background()
	// A pending restore is an interrupted write to the data directory and the
	// database; finish it before either dry-run or a real reindex reads them.
	if err := ensureNoPendingRestore(ctx, config.Config{DataDir: *data, DatabaseURL: *dsn}); err != nil {
		return failf(stderr, "%v", err)
	}
	var db *store.DB
	if *dryRun {
		// A dry run must not write anything to the database or the data
		// directory, so it opens the store without migrating and never takes
		// the data-directory lock (which creates a lock file). The database
		// must already be migrated; there is no schema to create in dry-run.
		if strings.TrimSpace(*dsn) == "" {
			return failf(stderr, "database URL required: pass -db or set NOTEBOOK_DATABASE_URL")
		}
		opened, err := store.Open(*dsn)
		if err != nil {
			return failf(stderr, "open store: %v", err)
		}
		defer opened.Close()
		db = opened
	} else {
		h, err := openStore(config.Config{DataDir: *data, DatabaseURL: *dsn})
		if err != nil {
			return failf(stderr, "open store: %v", err)
		}
		defer h.Close()
		db = h.DB
	}
	st, err := reindex.RunWithOptions(ctx, *data, db, reindex.Options{DryRun: *dryRun})
	if err != nil {
		return failf(stderr, "reindex: %v", err)
	}
	prefix := ""
	if *dryRun {
		prefix = "dry-run "
	}
	fmt.Fprintf(stdout, "%sscanned=%d inserted=%d updated=%d deleted=%d skipped=%d trashed=%d misplaced=%d kept-tagged=%d\n",
		prefix, st.Scanned, st.Inserted, st.Updated, st.Deleted, st.SkippedInvalid, st.Trashed, st.Misplaced, st.KeptTagged)
	return 0
}

func backupCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("notebook backup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	data := dataFlag(fs)
	dsn := config.AddDBFlag(fs)
	now := fs.Bool("now", true, "take a snapshot immediately (the only mode today)")
	offsite := fs.String("offsite", "", "copy the snapshot to this directory")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	_ = now // an immediate snapshot is the only mode v1 has
	dumpTool, restoreTool, psqlTool := config.ToolPaths()
	cfg := config.Config{
		DataDir:       *data,
		DatabaseURL:   *dsn,
		PGDumpPath:    dumpTool,
		PGRestorePath: restoreTool,
		PSQLPath:      psqlTool,
	}
	// pg_dump reads a consistent snapshot of the live database; holding the
	// data-directory lock keeps a serve from writing notes into the tree at the
	// same time. acquireDataLock also closes the pending-restore check/acquire
	// race by re-checking under the lock.
	lock, err := acquireDataLock(context.Background(), cfg)
	if err != nil {
		return failf(stderr, "%v", err)
	}
	defer lock.Close()
	snap, err := backup.Create(context.Background(), cfg)
	if err != nil {
		return failf(stderr, "%v", err)
	}
	fmt.Fprintf(stdout, "%s notes=%d trashed=%d\n", snap.Path, snap.Manifest.Counts.Notes, snap.Manifest.Counts.Trashed)
	if *offsite != "" {
		dest, err := backup.Offsite(context.Background(), snap, *offsite)
		if err != nil {
			return failf(stderr, "offsite: %v", err)
		}
		fmt.Fprintf(stderr, "notebook: offsite copy at %s\n", dest)
	}
	return 0
}

// restoreWithOptions is a test seam for the restore command's retry loop.
var restoreWithOptions = backup.RestoreWithOptions

func restoreCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("notebook restore", flag.ContinueOnError)
	fs.SetOutput(stderr)
	data := dataFlag(fs)
	dsn := config.AddDBFlag(fs)
	from := fs.String("from", "", "snapshot directory to restore")
	force := fs.Bool("force", false, "replace a non-empty data directory")
	// The flag package stops at the first positional, which would leave
	// "restore <snapshot> -force" with -force unparsed and the restore refused.
	// Peel positionals out first so the flags work on either side.
	flagArgs, args2 := splitPositionals(fs, args)
	if err := fs.Parse(flagArgs); err != nil {
		return parseExit(err)
	}
	var snap string
	switch len(args2) {
	case 0:
		snap = *from
	case 1:
		if *from != "" {
			fmt.Fprintln(stderr, "notebook: pass the snapshot as an argument or with -from, not both")
			return 2
		}
		snap = args2[0]
	default:
		fmt.Fprintln(stderr, "notebook: restore takes exactly one snapshot path")
		return 2
	}
	if snap == "" {
		fmt.Fprintln(stderr, "notebook: restore needs a snapshot path")
		return 2
	}
	dumpTool, restoreTool, psqlTool := config.ToolPaths()
	cfg := config.Config{
		DataDir:       *data,
		DatabaseURL:   *dsn,
		PGDumpPath:    dumpTool,
		PGRestorePath: restoreTool,
		PSQLPath:      psqlTool,
	}
	for {
		if err := ensureNoPendingRestore(context.Background(), cfg); err != nil {
			return failf(stderr, "%v", err)
		}
		err := restoreWithOptions(context.Background(), cfg, snap, backup.RestoreOptions{Force: *force})
		if errors.Is(err, backup.ErrPendingRestore) {
			// A restore crashed and released its lock between the pending
			// check above and RestoreWithOptions taking the lock. Recover it
			// and try this restore again.
			continue
		}
		if err != nil {
			return failf(stderr, "%v", err)
		}
		break
	}
	fmt.Fprintf(stdout, "restored %s from %s\n", *data, snap)
	return 0
}

func purgeCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("notebook purge", flag.ContinueOnError)
	fs.SetOutput(stderr)
	data := dataFlag(fs)
	dsn := config.AddDBFlag(fs)
	days := fs.Int("older-than", 30, "purge trash deleted at least this many days ago")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	if *days < 0 {
		fmt.Fprintln(stderr, "notebook: -older-than must be zero or more")
		return 2
	}
	cfg := config.Config{DataDir: *data, DatabaseURL: *dsn}
	lock, err := acquireDataLock(context.Background(), cfg)
	if err != nil {
		return failf(stderr, "%v", err)
	}
	defer lock.Close()
	st, err := backup.Purge(context.Background(), cfg, time.Duration(*days)*24*time.Hour)
	if err != nil {
		return failf(stderr, "%v", err)
	}
	fmt.Fprintf(stdout, "purged notes=%d files=%d\n", st.Notes, st.Files)
	return 0
}

func renderCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("notebook render", flag.ContinueOnError)
	fs.SetOutput(stderr)
	data := dataFlag(fs)
	dsn := config.AddDBFlag(fs)
	stale := fs.Bool("stale", false, "queue notes whose artifact is not for the current revision")
	all := fs.Bool("all", false, "queue every live note")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	if !*stale && !*all {
		fmt.Fprintln(stderr, "notebook: render needs -stale or -all")
		return 2
	}
	db, err := openStore(config.Config{DataDir: *data, DatabaseURL: *dsn})
	if err != nil {
		return failf(stderr, "open store: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	var n int64
	if *all {
		n, err = db.QueueAllRenders(ctx)
	} else {
		n, err = db.QueueStaleRenders(ctx)
	}
	if err != nil {
		return failf(stderr, "render: %v", err)
	}
	fmt.Fprintf(stdout, "queued=%d\n", n)
	return 0
}

func migrateSQLiteCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("notebook migrate-sqlite", flag.ContinueOnError)
	fs.SetOutput(stderr)
	data := dataFlag(fs)
	dsn := config.AddDBFlag(fs)
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	if strings.TrimSpace(*dsn) == "" {
		return failf(stderr, "database URL required: pass -db or set NOTEBOOK_DATABASE_URL")
	}
	cfg := config.Config{DataDir: *data, DatabaseURL: *dsn}
	lock, err := acquireDataLock(context.Background(), cfg)
	if err != nil {
		return failf(stderr, "%v", err)
	}
	defer lock.Close()
	summary, err := migrate.Run(context.Background(), cfg)
	if summary.Tables != nil {
		printMigrateSummary(stdout, summary)
	}
	if err != nil {
		return failf(stderr, "migrate-sqlite: %v", err)
	}
	return 0
}

func printMigrateSummary(w io.Writer, s migrate.Summary) {
	names := make([]string, 0, len(s.Tables))
	for name := range s.Tables {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, fmt.Sprintf("%s=%d", name, s.Tables[name]))
	}
	fmt.Fprintf(w, "tables: %s\n", strings.Join(parts, " "))
	fmt.Fprintf(w, "associations=%d ignored_unknown=%d ignored_foreign=%d file_only=%d dropped_db_only=%d missing_note_files=%d stripped_files=%d\n",
		s.Associations, s.IgnoredUnknown, s.IgnoredForeign, s.FileOnly, len(s.DroppedDBOnly), len(s.MissingNoteFiles), s.StrippedFiles)
	for _, link := range s.DroppedDBOnly {
		fmt.Fprintf(w, "dropped: user=%s note=%s tag=%s\n", link.UserID, link.NoteID, link.TagID)
	}
	for _, id := range s.MissingNoteFiles {
		fmt.Fprintf(w, "missing_note: %s\n", id)
	}
	archive := s.ArchivedDB
	if archive == "" {
		archive = "-"
	}
	fmt.Fprintf(w, "archive: %s\n", archive)
}

// splitPositionals separates flag arguments from positional ones so a command
// accepts flags on either side of its positional argument. The flag package
// stops parsing at the first positional, so "restore <snapshot> -force" would
// otherwise silently drop -force.
//
// A non-boolean flag consumes the next argument unless the value is attached
// with "="; boolean flags never do. "-" is a positional and "--" ends flag
// parsing. Unknown flags are passed through untouched so Parse reports them.
func splitPositionals(fs *flag.FlagSet, args []string) (flags, positionals []string) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positionals = append(positionals, args[i+1:]...)
			break
		}
		if len(arg) < 2 || arg[0] != '-' || arg == "-" {
			positionals = append(positionals, arg)
			continue
		}
		flags = append(flags, arg)
		name := strings.TrimLeft(arg, "-")
		if eq := strings.IndexByte(name, '='); eq >= 0 {
			name = name[:eq]
		}
		f := fs.Lookup(name)
		if f == nil {
			continue
		}
		if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
			continue
		}
		if strings.Contains(arg, "=") {
			continue
		}
		if i+1 < len(args) {
			i++
			flags = append(flags, args[i])
		}
	}
	return flags, positionals
}

// parseExit maps a flag parse failure to an exit code. -h is a success.
func parseExit(err error) int {
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	return 2
}
