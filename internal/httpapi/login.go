package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"notebook/internal/auth"
	"notebook/internal/store"
)

const (
	// loginMaxFailures is how many failures a single key may accumulate before
	// logins are refused for the rest of the window.
	loginMaxFailures = 5
	// loginWindow is the sliding period over which failures are counted.
	loginWindow = 5 * time.Minute
	// loginMaxBuckets bounds the limiter's memory so forged usernames cannot
	// grow it without limit.
	loginMaxBuckets = 4096
	// loginBodyLimit caps the credential body; passwords are never large.
	loginBodyLimit = 1 << 20
)

type credentials struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, loginBodyLimit)
	dec := json.NewDecoder(r.Body)
	var creds credentials
	if err := dec.Decode(&creds); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "request body must be a JSON object")
		return
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_json", "request body must be a single JSON object")
		return
	}

	username := strings.TrimSpace(creds.Username)
	ipKey := "ip:" + clientIP(r)
	userKey := "user:" + username

	if !s.limiter.allow(ipKey) || !s.limiter.allow(userKey) {
		w.Header().Set("Retry-After", strconv.Itoa(int(loginWindow/time.Second)))
		writeError(w, http.StatusTooManyRequests, "too_many_attempts", "too many failed login attempts; try again later")
		return
	}

	if username == "" || creds.Password == "" {
		s.loginFailed(w, ipKey, userKey)
		return
	}
	if s.db == nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}

	u, err := s.db.UserByName(r.Context(), username)
	switch {
	case errors.Is(err, store.ErrNotFound):
		// Spend the same argon2id work a real verification costs so that
		// response timing does not reveal which usernames exist.
		auth.VerifyDummy(creds.Password)
		s.loginFailed(w, ipKey, userKey)
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}

	if u.Disabled {
		// Verify anyway: a disabled account must not answer faster than an
		// active one.
		auth.VerifyPassword(u.Hash, creds.Password)
		s.loginFailed(w, ipKey, userKey)
		return
	}
	if !auth.VerifyPassword(u.Hash, creds.Password) {
		s.loginFailed(w, ipKey, userKey)
		return
	}

	token, err := s.db.CreateSession(r.Context(), u.ID, store.SessionTTL)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}

	s.limiter.reset(ipKey)
	s.limiter.reset(userKey)
	auth.SetSessionCookie(w, r, token, store.SessionTTL)
	w.WriteHeader(http.StatusNoContent)
}

// loginFailed records the failure and emits the single 401 body used both for
// an unknown user and a wrong password.
func (s *Server) loginFailed(w http.ResponseWriter, ipKey, userKey string) {
	s.limiter.fail(ipKey)
	s.limiter.fail(userKey)
	writeError(w, http.StatusUnauthorized, "invalid_credentials", "invalid username or password")
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}

	token := ""
	if c, err := r.Cookie(auth.CookieName); err == nil {
		token = c.Value
	}
	if s.db != nil {
		if err := s.db.DeleteSession(r.Context(), token); err != nil {
			writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
	}
	auth.ClearSessionCookie(w, r)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	u, ok := auth.UserFrom(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"id":       u.ID,
		"username": u.Username,
		"role":     u.Role,
	})
}

// clientIP extracts the peer address. It deliberately ignores X-Forwarded-For:
// the server is reached through an ssh tunnel, and trusting a client-supplied
// header would let an attacker pick a fresh rate-limit bucket per attempt.
func clientIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// loginBucket counts failures for one key inside one window.
type loginBucket struct {
	failures int
	first    time.Time
}

// loginLimiter is a small in-memory failure counter keyed by both client IP and
// username. It is intentionally not persistent: a restart clears it, and it
// exists to slow password guessing, not to be an audit log.
type loginLimiter struct {
	mu      sync.Mutex
	buckets map[string]*loginBucket
	now     func() time.Time
}

func newLoginLimiter() *loginLimiter {
	return &loginLimiter{
		buckets: make(map[string]*loginBucket),
		now:     func() time.Time { return time.Now().UTC() },
	}
}

// allow reports whether key may attempt a login now. An expired window is
// forgotten.
func (l *loginLimiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	b, ok := l.buckets[key]
	if !ok {
		return true
	}
	now := l.now()
	if now.Sub(b.first) >= loginWindow {
		delete(l.buckets, key)
		return true
	}
	return b.failures < loginMaxFailures
}

// fail records a failed attempt for key.
func (l *loginLimiter) fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	if b, ok := l.buckets[key]; ok {
		if now.Sub(b.first) >= loginWindow {
			b.first = now
			b.failures = 1
			return
		}
		b.failures++
		return
	}

	l.evict(now)
	l.buckets[key] = &loginBucket{failures: 1, first: now}
}

// reset clears a key after a successful login.
func (l *loginLimiter) reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.buckets, key)
}

// evict keeps the map bounded: expired buckets go first, then the oldest live
// one. This runs only when a new key arrives at capacity.
func (l *loginLimiter) evict(now time.Time) {
	if len(l.buckets) < loginMaxBuckets {
		return
	}
	var oldestKey string
	var oldest time.Time
	for key, b := range l.buckets {
		if now.Sub(b.first) >= loginWindow {
			delete(l.buckets, key)
			return
		}
		if oldestKey == "" || b.first.Before(oldest) {
			oldestKey, oldest = key, b.first
		}
	}
	if oldestKey != "" {
		delete(l.buckets, oldestKey)
	}
}
