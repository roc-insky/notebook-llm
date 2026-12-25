package config_test

import (
	"flag"
	"strings"
	"testing"

	"notebook/internal/config"
)

func TestLoadUsesDatabaseFlagOverEnv(t *testing.T) {
	t.Setenv("NOTEBOOK_DATABASE_URL", "postgres://env/db")
	cfg, err := config.Load([]string{"-db", "postgres://flag/db"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.DatabaseURL != "postgres://flag/db" {
		t.Fatalf("DatabaseURL = %q, want flag value", cfg.DatabaseURL)
	}
}

func TestLoadUsesDatabaseEnvWhenFlagAbsent(t *testing.T) {
	t.Setenv("NOTEBOOK_DATABASE_URL", "postgres://env/db")
	cfg, err := config.Load(nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.DatabaseURL != "postgres://env/db" {
		t.Fatalf("DatabaseURL = %q, want env value", cfg.DatabaseURL)
	}
}

func TestLoadRequiresDatabaseURL(t *testing.T) {
	t.Setenv("NOTEBOOK_DATABASE_URL", "")
	_, err := config.Load(nil)
	if err == nil {
		t.Fatal("Load without a database URL: want error, got nil")
	}
	if !strings.Contains(err.Error(), "database URL required: pass -db or set NOTEBOOK_DATABASE_URL") {
		t.Fatalf("err = %q, want missing-database message", err)
	}
}

func TestLoadParsesDBMaxConns(t *testing.T) {
	t.Setenv("NOTEBOOK_DATABASE_URL", "postgres://env/db")
	cfg, err := config.Load([]string{"-db-max-conns", "25"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.DBMaxConns != 25 {
		t.Fatalf("DBMaxConns = %d, want 25", cfg.DBMaxConns)
	}
}

func TestToolPathsEnvAndDefaults(t *testing.T) {
	t.Setenv("NOTEBOOK_PG_DUMP", "")
	t.Setenv("NOTEBOOK_PG_RESTORE", "")
	t.Setenv("NOTEBOOK_PSQL", "")
	dump, restore, psql := config.ToolPaths()
	if dump != "pg_dump" || restore != "pg_restore" || psql != "psql" {
		t.Fatalf("ToolPaths defaults = %q, %q, %q", dump, restore, psql)
	}

	t.Setenv("NOTEBOOK_PG_DUMP", "/opt/pg17/bin/pg_dump")
	t.Setenv("NOTEBOOK_PG_RESTORE", "/opt/pg17/bin/pg_restore")
	t.Setenv("NOTEBOOK_PSQL", "/opt/pg17/bin/psql")
	dump, restore, psql = config.ToolPaths()
	if dump != "/opt/pg17/bin/pg_dump" || restore != "/opt/pg17/bin/pg_restore" || psql != "/opt/pg17/bin/psql" {
		t.Fatalf("ToolPaths env = %q, %q, %q", dump, restore, psql)
	}

	t.Setenv("NOTEBOOK_DATABASE_URL", "postgres://env/db")
	cfg, err := config.Load(nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.PGDumpPath != "/opt/pg17/bin/pg_dump" || cfg.PGRestorePath != "/opt/pg17/bin/pg_restore" || cfg.PSQLPath != "/opt/pg17/bin/psql" {
		t.Fatalf("Load tool paths = %q, %q, %q", cfg.PGDumpPath, cfg.PGRestorePath, cfg.PSQLPath)
	}
}

func TestAddDBFlag(t *testing.T) {
	t.Setenv("NOTEBOOK_DATABASE_URL", "postgres://env/db")
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	db := config.AddDBFlag(fs)
	if err := fs.Parse([]string{"-db", "postgres://flag/db"}); err != nil {
		t.Fatal(err)
	}
	if *db != "postgres://flag/db" {
		t.Fatalf("-db = %q, want flag value", *db)
	}
}
