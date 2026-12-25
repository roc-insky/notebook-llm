package backup

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func envValue(env []string, key string) (string, bool) {
	prefix := key + "="
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			return strings.TrimPrefix(kv, prefix), true
		}
	}
	return "", false
}

func TestPgEnvMapsConnectionSettings(t *testing.T) {
	// An inherited PGOPTIONS must not override the DSN's search_path.
	t.Setenv("PGOPTIONS", "-c statement_timeout=999")
	t.Setenv("PGSSLMODE", "disable")

	dsn := "postgres://alice:pw@127.0.0.1:5544/notebook?sslmode=require&search_path=tenant_a&application_name=notebook-backup&connect_timeout=7"
	env, schemas, err := pgEnv(dsn)
	if err != nil {
		t.Fatalf("pgEnv: %v", err)
	}
	want := map[string]string{
		"PGHOST":            "127.0.0.1",
		"PGPORT":            "5544",
		"PGUSER":            "alice",
		"PGPASSWORD":        "pw",
		"PGDATABASE":        "notebook",
		"PGSSLMODE":         "require",
		"PGAPPNAME":         "notebook-backup",
		"PGCONNECT_TIMEOUT": "7",
		"PGOPTIONS":         "-c search_path=tenant_a",
	}
	for key, value := range want {
		got, ok := envValue(env, key)
		if !ok || got != value {
			t.Errorf("%s = %q (present %v), want %q", key, got, ok, value)
		}
	}
	if len(schemas) != 1 || schemas[0] != "tenant_a" {
		t.Fatalf("schemas = %v, want [tenant_a]", schemas)
	}
}

func TestPgEnvDisablesSSLForTestDSN(t *testing.T) {
	dsn := "postgres://notebook:notebook@127.0.0.1:55432/notebook_test?sslmode=disable"
	env, _, err := pgEnv(dsn)
	if err != nil {
		t.Fatalf("pgEnv: %v", err)
	}
	if got, _ := envValue(env, "PGSSLMODE"); got != "disable" {
		t.Fatalf("PGSSLMODE = %q, want disable", got)
	}
}

func TestPgSSLModeMapping(t *testing.T) {
	for _, mode := range []string{"disable", "allow", "prefer", "require", "verify-ca", "verify-full"} {
		t.Run(mode, func(t *testing.T) {
			cfg, err := pgx.ParseConfig("postgres://u:p@localhost:5432/notebook?sslmode=" + mode)
			if err != nil {
				t.Fatalf("ParseConfig: %v", err)
			}
			if got := pgSSLMode(cfg); got != mode {
				t.Fatalf("pgSSLMode = %q, want %q", got, mode)
			}
		})
	}
}

func TestDSNParam(t *testing.T) {
	cases := []struct {
		name string
		dsn  string
		key  string
		want string
	}{
		{
			name: "url",
			dsn:  "postgres://u:p@localhost/db?sslmode=verify-full&sslrootcert=%2Fetc%2Fca.pem",
			key:  "sslrootcert",
			want: "/etc/ca.pem",
		},
		{
			name: "keyword quoted",
			dsn:  "host=localhost port=5432 sslmode=verify-ca sslrootcert='/tmp/ca cert.pem' user=u",
			key:  "sslrootcert",
			want: "/tmp/ca cert.pem",
		},
		{
			name: "keyword plain",
			dsn:  "host=localhost sslcert=/tmp/client.crt sslkey=/tmp/client.key",
			key:  "sslcert",
			want: "/tmp/client.crt",
		},
		{
			name: "first duplicate wins",
			dsn:  "host=localhost dbname=my dbname=other",
			key:  "dbname",
			want: "my",
		},
		{
			name: "missing",
			dsn:  "host=localhost user=u",
			key:  "sslmode",
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := dsnParam(tc.dsn, tc.key); got != tc.want {
				t.Fatalf("dsnParam(%q, %q) = %q, want %q", tc.dsn, tc.key, got, tc.want)
			}
		})
	}
}
