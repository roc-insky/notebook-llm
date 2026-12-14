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
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"notebook/internal/account"
	"notebook/internal/auth"
	"notebook/internal/backup"
	"notebook/internal/config"
	"notebook/internal/httpapi"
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
  notebook [serve] [-addr ADDR] [-data DIR] [-chromium PATH]
  notebook user add -username NAME [-admin] [-password PW] [-data DIR]
  notebook user list [-data DIR]
  notebook user reset-password -username NAME [-data DIR]
  notebook user disable|enable -username NAME [-data DIR]
  notebook reindex [-dry-run] [-data DIR]
  notebook backup [-now] [-offsite DIR] [-data DIR]
  notebook restore <snapshot> [-from PATH] [-force] [-data DIR]
  notebook purge [-older-than DAYS] [-data DIR]
  notebook render -stale|-all [-data DIR]

Run 'notebook help' for this table. -data defaults to ./data.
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
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		fmt.Fprintf(stderr, "notebook: data dir: %v\n", err)
		return 1
	}
	db, err := store.Open(filepath.Join(cfg.DataDir, "notebook.db"))
	if err != nil {
		fmt.Fprintf(stderr, "notebook: open database: %v\n", err)
		return 1
	}
	if err := db.Migrate(); err != nil {
		_ = db.Close()
		fmt.Fprintf(stderr, "notebook: migrate database: %v\n", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	worker := render.NewWorker(db, render.NewChromedpRenderer(cfg.ChromiumPath), cfg.DataDir)
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		worker.Run(ctx)
	}()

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

// openStore opens and migrates the store under dataDir, creating the directory
// if needed. Callers own the handle.
func openStore(dataDir string) (*store.DB, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, errors.New("empty data directory")
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}
	db, err := store.Open(filepath.Join(dataDir, "notebook.db"))
	if err != nil {
		return nil, err
	}
	if err := db.Migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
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

	db, err := openStore(*data)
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
	auditWarn(stderr, db, store.AuditCreateUser, id)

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
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	db, err := openStore(*data)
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
	username := fs.String("username", "", "account name")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	name, err := account.NormalizeUsername(*username)
	if err != nil {
		return failf(stderr, "%v", err)
	}
	db, err := openStore(*data)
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
	auditWarn(stderr, db, store.AuditResetPassword, u.ID)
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
	username := fs.String("username", "", "account name")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	name, err := account.NormalizeUsername(*username)
	if err != nil {
		return failf(stderr, "%v", err)
	}
	db, err := openStore(*data)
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
		auditWarn(stderr, db, store.AuditDisableUser, u.ID)
	} else {
		auditWarn(stderr, db, store.AuditEnableUser, u.ID)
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
	dryRun := fs.Bool("dry-run", false, "report changes without writing them")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	db, err := openStore(*data)
	if err != nil {
		return failf(stderr, "open store: %v", err)
	}
	defer db.Close()
	st, err := reindex.RunWithOptions(context.Background(), *data, db, reindex.Options{DryRun: *dryRun})
	if err != nil {
		return failf(stderr, "reindex: %v", err)
	}
	prefix := ""
	if *dryRun {
		prefix = "dry-run "
	}
	fmt.Fprintf(stdout, "%sscanned=%d inserted=%d updated=%d deleted=%d skipped=%d trashed=%d\n",
		prefix, st.Scanned, st.Inserted, st.Updated, st.Deleted, st.SkippedInvalid, st.Trashed)
	return 0
}

func backupCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("notebook backup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	data := dataFlag(fs)
	now := fs.Bool("now", true, "take a snapshot immediately (the only mode today)")
	offsite := fs.String("offsite", "", "copy the snapshot to this directory")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	_ = now // an immediate snapshot is the only mode v1 has
	cfg := config.Config{DataDir: *data}
	snap, err := backup.Create(context.Background(), cfg)
	if err != nil {
		return failf(stderr, "backup: %v", err)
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

func restoreCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("notebook restore", flag.ContinueOnError)
	fs.SetOutput(stderr)
	data := dataFlag(fs)
	from := fs.String("from", "", "snapshot directory to restore")
	force := fs.Bool("force", false, "replace a non-empty data directory")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	snap := *from
	if fs.NArg() > 0 {
		if snap != "" {
			fmt.Fprintln(stderr, "notebook: pass the snapshot as an argument or with -from, not both")
			return 2
		}
		if fs.NArg() > 1 {
			fmt.Fprintln(stderr, "notebook: restore takes exactly one snapshot path")
			return 2
		}
		snap = fs.Arg(0)
	}
	if snap == "" {
		fmt.Fprintln(stderr, "notebook: restore needs a snapshot path")
		return 2
	}
	cfg := config.Config{DataDir: *data}
	if err := backup.RestoreWithOptions(context.Background(), cfg, snap, backup.RestoreOptions{Force: *force}); err != nil {
		return failf(stderr, "restore: %v", err)
	}
	fmt.Fprintf(stdout, "restored %s from %s\n", *data, snap)
	return 0
}

func purgeCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("notebook purge", flag.ContinueOnError)
	fs.SetOutput(stderr)
	data := dataFlag(fs)
	days := fs.Int("older-than", 30, "purge trash deleted at least this many days ago")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	if *days < 0 {
		fmt.Fprintln(stderr, "notebook: -older-than must be zero or more")
		return 2
	}
	st, err := backup.Purge(context.Background(), config.Config{DataDir: *data}, time.Duration(*days)*24*time.Hour)
	if err != nil {
		return failf(stderr, "purge: %v", err)
	}
	fmt.Fprintf(stdout, "purged notes=%d files=%d\n", st.Notes, st.Files)
	return 0
}

func renderCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("notebook render", flag.ContinueOnError)
	fs.SetOutput(stderr)
	data := dataFlag(fs)
	stale := fs.Bool("stale", false, "queue notes whose artifact is not for the current revision")
	all := fs.Bool("all", false, "queue every live note")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	if !*stale && !*all {
		fmt.Fprintln(stderr, "notebook: render needs -stale or -all")
		return 2
	}
	db, err := openStore(*data)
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

// parseExit maps a flag parse failure to an exit code. -h is a success.
func parseExit(err error) int {
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	return 2
}
