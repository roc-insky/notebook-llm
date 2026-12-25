// Package config parses the notebook server's runtime configuration.
package config

import (
	"errors"
	"flag"
	"fmt"
	"os"
)

// Config is the server's runtime configuration.
type Config struct {
	// Addr is the HTTP listen address. It defaults to loopback only.
	Addr string
	// DataDir is the root of the on-disk data tree (notes truth lives here).
	DataDir string
	// ChromiumPath is the chrome-headless-shell executable used for rendering.
	// Empty means "discover later" (rendering lands in a later task).
	ChromiumPath string
	// DatabaseURL is the PostgreSQL connection URL. Every command that reads
	// or writes the derived index requires it.
	DatabaseURL string
	// DBMaxConns caps the store connection pool. Zero means the store default.
	DBMaxConns int
	// PGDumpPath, PGRestorePath and PSQLPath are the PostgreSQL client
	// executables used by backups and restores.
	PGDumpPath    string
	PGRestorePath string
	PSQLPath      string
}

const (
	// DefaultAddr keeps the service reachable only from the local machine;
	// remote access goes through an SSH tunnel or a TLS reverse proxy.
	DefaultAddr = "127.0.0.1:8087"
	// DefaultDataDir is the default root for notes and derived data.
	DefaultDataDir = "./data"
	// DefaultDBMaxConns is the default connection pool cap.
	DefaultDBMaxConns = 10
)

// AddDBFlag registers the -db flag on fs with NOTEBOOK_DATABASE_URL as its
// default and returns the target string pointer. Commands that parse only a
// subset of the configuration use it directly.
func AddDBFlag(fs *flag.FlagSet) *string {
	return fs.String("db", os.Getenv("NOTEBOOK_DATABASE_URL"), "PostgreSQL connection URL (default NOTEBOOK_DATABASE_URL)")
}

// ToolPaths returns the PostgreSQL client executables (pg_dump, pg_restore,
// psql) named by NOTEBOOK_PG_DUMP, NOTEBOOK_PG_RESTORE and NOTEBOOK_PSQL, or
// the bare executable names when unset.
func ToolPaths() (dump, restore, psql string) {
	dump = os.Getenv("NOTEBOOK_PG_DUMP")
	if dump == "" {
		dump = "pg_dump"
	}
	restore = os.Getenv("NOTEBOOK_PG_RESTORE")
	if restore == "" {
		restore = "pg_restore"
	}
	psql = os.Getenv("NOTEBOOK_PSQL")
	if psql == "" {
		psql = "psql"
	}
	return dump, restore, psql
}

// Load parses args (without the program name) into a Config.
func Load(args []string) (Config, error) {
	dump, restore, psql := ToolPaths()
	cfg := Config{
		Addr:          DefaultAddr,
		DataDir:       DefaultDataDir,
		DatabaseURL:   os.Getenv("NOTEBOOK_DATABASE_URL"),
		DBMaxConns:    DefaultDBMaxConns,
		PGDumpPath:    dump,
		PGRestorePath: restore,
		PSQLPath:      psql,
	}

	fs := flag.NewFlagSet("notebook", flag.ContinueOnError)
	fs.StringVar(&cfg.Addr, "addr", cfg.Addr, "HTTP listen address")
	fs.StringVar(&cfg.DataDir, "data", cfg.DataDir, "data directory")
	fs.StringVar(&cfg.ChromiumPath, "chromium", cfg.ChromiumPath, "path to chrome-headless-shell executable")
	fs.StringVar(&cfg.DatabaseURL, "db", cfg.DatabaseURL, "PostgreSQL connection URL (default NOTEBOOK_DATABASE_URL)")
	fs.IntVar(&cfg.DBMaxConns, "db-max-conns", cfg.DBMaxConns, "PostgreSQL connection pool size")
	if err := fs.Parse(args); err != nil {
		return Config{}, err
	}

	if cfg.DatabaseURL == "" {
		return Config{}, errors.New("database URL required: pass -db or set NOTEBOOK_DATABASE_URL")
	}
	if cfg.Addr == "" {
		return Config{}, fmt.Errorf("config: -addr must not be empty")
	}
	if cfg.DataDir == "" {
		return Config{}, fmt.Errorf("config: -data must not be empty")
	}
	return cfg, nil
}
