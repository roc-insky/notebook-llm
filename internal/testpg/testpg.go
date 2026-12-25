// Package testpg provides PostgreSQL helpers for tests.
package testpg

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"

	"notebook/internal/store"
)

const envVar = "NOTEBOOK_TEST_DATABASE_URL"

// DSN creates a fresh schema in the test database and returns the environment
// DSN with search_path set to that schema. The schema is dropped when t
// finishes. It fails the test if NOTEBOOK_TEST_DATABASE_URL is not set or the
// schema cannot be created.
func DSN(t testing.TB) string {
	t.Helper()
	env := os.Getenv(envVar)
	dsn, schema, err := createSchema(env)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := dropSchema(env, schema); err != nil {
			t.Errorf("testpg: drop schema %s: %v", schema, err)
		}
	})
	return dsn
}

// Open returns a store connected to a fresh schema and migrated to the current
// schema version. The connection and schema are cleaned up when t finishes.
func Open(t testing.TB) *store.DB {
	t.Helper()
	db, err := store.Open(DSN(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("testpg: close store: %v", err)
		}
	})
	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}
	return db
}

func createSchema(env string) (dsn, schema string, err error) {
	if env == "" {
		return "", "", fmt.Errorf("%s is not set; start PostgreSQL with scripts/dev-pg.sh and export %s=postgres://notebook:notebook@127.0.0.1:55432/notebook_test?sslmode=disable", envVar, envVar)
	}

	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		return "", "", fmt.Errorf("testpg: generate schema name: %w", err)
	}
	schema = "test_" + hex.EncodeToString(suffix)

	dsn, err = withSearchPath(env, schema)
	if err != nil {
		return "", "", err
	}

	db, err := sql.Open("pgx", env)
	if err != nil {
		return "", "", fmt.Errorf("testpg: open test database: %w", err)
	}
	defer db.Close()

	if err := db.Ping(); err != nil {
		return "", "", fmt.Errorf("testpg: connect to test database (start PostgreSQL with scripts/dev-pg.sh): %w", err)
	}
	if _, err := db.Exec("CREATE SCHEMA " + schema); err != nil {
		return "", "", fmt.Errorf("testpg: create schema %s: %w", schema, err)
	}
	return dsn, schema, nil
}

func dropSchema(env, schema string) error {
	db, err := sql.Open("pgx", env)
	if err != nil {
		return err
	}
	defer db.Close()

	if err := db.Ping(); err != nil {
		return err
	}
	_, err = db.Exec("DROP SCHEMA " + schema + " CASCADE")
	return err
}

func withSearchPath(env, schema string) (string, error) {
	if strings.HasPrefix(env, "postgres://") || strings.HasPrefix(env, "postgresql://") {
		u, err := url.Parse(env)
		if err != nil {
			return "", fmt.Errorf("testpg: parse %s: %w", envVar, err)
		}
		q := u.Query()
		q.Set("search_path", schema)
		u.RawQuery = q.Encode()
		return u.String(), nil
	}
	return strings.TrimSpace(env) + " search_path=" + schema, nil
}
