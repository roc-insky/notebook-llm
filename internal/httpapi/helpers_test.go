package httpapi_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"notebook/internal/auth"
	"notebook/internal/config"
	"notebook/internal/httpapi"
	"notebook/internal/store"
)

// testEnv is the fixture the httpapi test suite shares. Later tasks add domain
// helpers (notes, assets, renders) to this file rather than building their own
// server, so every test exercises the same middleware stack.
type testEnv struct {
	T    *testing.T
	S    *httpapi.Server
	HTTP *httptest.Server
	DB   *store.DB
	// Dir is the data directory (cfg.DataDir) the server writes the note tree
	// under. Tests read note.md from it directly to prove the file is truth.
	Dir string
}

// newTestServer opens a migrated database in a temp dir and builds the full
// handler stack around it. No sleeps and no network: serve() calls the handler
// directly.
func newTestServer(t *testing.T) *testEnv {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "notebook.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	if err := db.Migrate(); err != nil {
		db.Close()
		t.Fatalf("store.Migrate: %v", err)
	}
	srv := httpapi.New(config.Config{DataDir: dir}, httpapi.Deps{DB: db})
	hs := httptest.NewServer(srv)
	t.Cleanup(func() {
		hs.Close()
		if err := db.Close(); err != nil {
			t.Errorf("close db: %v", err)
		}
	})
	return &testEnv{T: t, S: srv, HTTP: hs, DB: db, Dir: dir}
}

// newUser inserts an account with a real argon2id hash and returns it.
func (e *testEnv) newUser(username, password, role string) store.User {
	e.T.Helper()
	hash, err := auth.HashPassword(password)
	if err != nil {
		e.T.Fatalf("HashPassword: %v", err)
	}
	if role == "" {
		role = store.RoleUser
	}
	u := store.User{
		ID:        "u-" + username,
		Username:  username,
		Hash:      hash,
		Role:      role,
		CreatedAt: time.Now().UTC(),
	}
	if err := e.DB.CreateUser(context.Background(), u); err != nil {
		e.T.Fatalf("CreateUser %q: %v", username, err)
	}
	return u
}

// session inserts a session row for u and returns the raw cookie token.
func (e *testEnv) session(u store.User) string {
	e.T.Helper()
	token, err := e.DB.CreateSession(context.Background(), u.ID, store.SessionTTL)
	if err != nil {
		e.T.Fatalf("CreateSession: %v", err)
	}
	return token
}

// sessionID is the value the sessions table stores for a token.
func sessionID(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// serve runs req through the server's handler stack.
func serve(e *testEnv, req *http.Request) *httptest.ResponseRecorder {
	e.T.Helper()
	rec := httptest.NewRecorder()
	e.S.ServeHTTP(rec, req)
	return rec
}

// newRequest builds a request with an optional JSON body.
func newRequest(e *testEnv, method, target string, body ...string) *http.Request {
	e.T.Helper()
	var r io.Reader
	if len(body) > 0 && body[0] != "" {
		r = strings.NewReader(body[0])
	}
	req := httptest.NewRequest(method, target, r)
	if r != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req
}

// serveAs is serve with a valid session cookie for u.
func serveAs(e *testEnv, u store.User, method, target string, body ...string) *httptest.ResponseRecorder {
	e.T.Helper()
	req := newRequest(e, method, target, body...)
	req.AddCookie(sessionCookieFor(e, u))
	return serve(e, req)
}

// sessionCookieFor creates a fresh session for u and returns the cookie that
// carries it. Tests that care about row counts should call it once.
func sessionCookieFor(e *testEnv, u store.User) *http.Cookie {
	e.T.Helper()
	return &http.Cookie{Name: auth.CookieName, Value: e.session(u)}
}

// backdateSession rewrites a session's timestamps. Tests use it to model a
// session that was issued earlier and has slid behind its ideal expiry.
func (e *testEnv) backdateSession(token string, created, expires time.Time) {
	e.T.Helper()
	if _, err := e.DB.Exec(context.Background(),
		"UPDATE sessions SET created_at = ?, expires_at = ? WHERE id = ?",
		created.UTC().Format(time.RFC3339), expires.UTC().Format(time.RFC3339), sessionID(token)); err != nil {
		e.T.Fatalf("backdate session: %v", err)
	}
}

// findCookie returns the named cookie from a response.
func findCookie(rec *httptest.ResponseRecorder, name string) (*http.Cookie, bool) {
	for _, c := range rec.Result().Cookies() {
		if c.Name == name {
			return c, true
		}
	}
	return nil, false
}

// decodeErrorBody returns the code and message of the standard error envelope.
func decodeErrorBody(t *testing.T, rec *httptest.ResponseRecorder) (code, message string) {
	t.Helper()
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body %q: %v", rec.Body.String(), err)
	}
	return body.Error.Code, body.Error.Message
}

// countSessions returns the number of session rows.
func countSessions(t *testing.T, db *store.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM sessions").Scan(&n); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	return n
}
