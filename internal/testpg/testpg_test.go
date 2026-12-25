package testpg

import (
	"database/sql"
	"net/url"
	"os"
	"strings"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"
)

func TestDSN(t *testing.T) {
	env := os.Getenv("NOTEBOOK_TEST_DATABASE_URL")
	if env == "" {
		t.Fatal("NOTEBOOK_TEST_DATABASE_URL must be set; start PostgreSQL with scripts/dev-pg.sh")
	}

	var schemas []string
	t.Run("fresh isolated schemas", func(t *testing.T) {
		dsn1 := DSN(t)
		dsn2 := DSN(t)
		if dsn1 == dsn2 {
			t.Fatalf("DSN returned identical values: %q", dsn1)
		}

		for _, dsn := range []string{dsn1, dsn2} {
			schema := schemaFromDSN(t, dsn)
			db, err := sql.Open("pgx", dsn)
			if err != nil {
				t.Fatalf("sql.Open: %v", err)
			}
			defer db.Close()

			var got string
			if err := db.QueryRow("SELECT current_schema()").Scan(&got); err != nil {
				t.Fatalf("SELECT current_schema(): %v", err)
			}
			if got != schema {
				t.Errorf("current_schema() = %q, want %q", got, schema)
			}
			schemas = append(schemas, schema)
		}

		if schemas[0] == schemas[1] {
			t.Errorf("DSN() reused schema %q", schemas[0])
		}
	})

	t.Run("cleanup drops schemas", func(t *testing.T) {
		if len(schemas) != 2 {
			t.Fatalf("expected 2 schemas from previous subtest, got %d", len(schemas))
		}
		db, err := sql.Open("pgx", env)
		if err != nil {
			t.Fatalf("sql.Open: %v", err)
		}
		defer db.Close()

		for _, schema := range schemas {
			var count int
			if err := db.QueryRow(
				"SELECT count(*) FROM information_schema.schemata WHERE schema_name = $1",
				schema,
			).Scan(&count); err != nil {
				t.Fatalf("count schema %q: %v", schema, err)
			}
			if count != 0 {
				t.Errorf("schema %q still exists after cleanup", schema)
			}
		}
	})
}

func TestWithSearchPath(t *testing.T) {
	urlDSN, err := withSearchPath("postgres://u:p@localhost/db?sslmode=disable", "test_abc")
	if err != nil {
		t.Fatalf("withSearchPath URL: %v", err)
	}
	u, err := url.Parse(urlDSN)
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	if got := u.Query().Get("search_path"); got != "test_abc" {
		t.Errorf("URL search_path = %q, want %q", got, "test_abc")
	}
	if got := u.Query().Get("sslmode"); got != "disable" {
		t.Errorf("URL sslmode = %q, want %q", got, "disable")
	}

	keywordDSN, err := withSearchPath("host=localhost dbname=db", "test_abc")
	if err != nil {
		t.Fatalf("withSearchPath keyword: %v", err)
	}
	if want := "host=localhost dbname=db search_path=test_abc"; keywordDSN != want {
		t.Errorf("keyword DSN = %q, want %q", keywordDSN, want)
	}
}

func TestMissingEnvError(t *testing.T) {
	_, _, err := createSchema("")
	if err == nil {
		t.Fatal("createSchema(\"\") returned nil error")
	}
	if !strings.Contains(err.Error(), "NOTEBOOK_TEST_DATABASE_URL") {
		t.Errorf("error %q does not mention NOTEBOOK_TEST_DATABASE_URL", err)
	}
	if !strings.Contains(err.Error(), "scripts/dev-pg.sh") {
		t.Errorf("error %q does not mention scripts/dev-pg.sh", err)
	}
}

func schemaFromDSN(t *testing.T, dsn string) string {
	t.Helper()
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		if err != nil {
			t.Fatalf("url.Parse(%q): %v", dsn, err)
		}
		schema := u.Query().Get("search_path")
		if schema == "" {
			t.Fatalf("DSN %q has no search_path", dsn)
		}
		return schema
	}
	for _, field := range strings.Fields(dsn) {
		if strings.HasPrefix(field, "search_path=") {
			return strings.TrimPrefix(field, "search_path=")
		}
	}
	t.Fatalf("DSN %q has no search_path", dsn)
	return ""
}
