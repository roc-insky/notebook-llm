package httpapi

import (
	"net/http"
	"strings"
	"sync"

	"notebook/internal/auth"
	"notebook/internal/config"
	"notebook/internal/store"
)

// Deps carries the collaborators handlers need. Later tasks add fields.
type Deps struct {
	DB *store.DB
}

// Server is the HTTP handler tree. It owns the database, the login rate
// limiter and the router, so tests can drive it directly with ServeHTTP.
type Server struct {
	cfg     config.Config
	db      *store.DB
	limiter *loginLimiter
	handler http.Handler

	// noteLocks serializes the read-modify-write of one note. The API is a
	// single-process writer, so a per-id mutex closes the lost-update window
	// between reading the current revision and renaming the new file into
	// place. Entries are never evicted: deleting a lock that another goroutine
	// is about to wait on would reintroduce the race it prevents.
	noteLocks sync.Map // map[string]*sync.Mutex
}

// lockNote takes the per-note write lock and returns its release function.
func (s *Server) lockNote(id string) func() {
	m, _ := s.noteLocks.LoadOrStore(id, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// New builds the HTTP handler. Routes that mutate state pass through the
// origin check and every API route resolves the session cookie before reaching
// its handler.
func New(cfg config.Config, deps Deps) *Server {
	s := &Server{
		cfg:     cfg,
		db:      deps.DB,
		limiter: newLoginLimiter(),
	}

	mux := http.NewServeMux()
	mux.Handle("/healthz", http.HandlerFunc(handleHealthz))
	mux.Handle("/api/login", s.withOriginCheck(s.withSession(http.HandlerFunc(s.handleLogin))))
	mux.Handle("/api/logout", s.withOriginCheck(s.withSession(auth.RequireUser(http.HandlerFunc(s.handleLogout)))))
	mux.Handle("/api/me", s.withOriginCheck(s.withSession(auth.RequireUser(http.HandlerFunc(s.handleMe)))))
	mux.Handle("/api/notes", s.withOriginCheck(s.withSession(auth.RequireUser(http.HandlerFunc(s.handleNotes)))))
	mux.Handle("/api/notes/{id}", s.withOriginCheck(s.withSession(auth.RequireUser(http.HandlerFunc(s.handleNote)))))
	mux.Handle("/api/notes/{id}/fork", s.withOriginCheck(s.withSession(auth.RequireUser(http.HandlerFunc(s.handleFork)))))
	mux.Handle("/api/notes/{id}/restore", s.withOriginCheck(s.withSession(auth.RequireUser(http.HandlerFunc(s.handleRestore)))))
	mux.Handle("/", http.HandlerFunc(handleShell))

	s.handler = mux
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

// withSession resolves the session cookie, if any, into the request context.
// It never rejects: routes that need a user wrap themselves in auth.RequireUser.
func (s *Server) withSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.db == nil {
			next.ServeHTTP(w, r)
			return
		}
		c, err := r.Cookie(auth.CookieName)
		if err != nil || c.Value == "" {
			next.ServeHTTP(w, r)
			return
		}
		u, err := s.db.SessionUser(r.Context(), c.Value)
		if err != nil {
			next.ServeHTTP(w, r)
			return
		}
		ctx := auth.WithUser(r.Context(), auth.User{
			ID:       u.ID,
			Username: u.Username,
			Role:     u.Role,
		})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// withOriginCheck rejects state-changing requests that a browser marks as
// cross-origin. Reads are exempt: they cannot be used to change state.
func (s *Server) withOriginCheck(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if err := auth.CheckOrigin(r, r.Host); err != nil {
				writeError(w, http.StatusForbidden, "forbidden_origin", "cross-origin request rejected")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// requireMethod writes a 405 envelope unless the request uses method.
func requireMethod(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method == method {
		return true
	}
	w.Header().Set("Allow", method)
	writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
	return false
}

// requireMethods is requireMethod for routes that answer several methods. It
// advertises exactly the methods it accepts, so a 405 from /api/notes/{id}
// lists GET, PUT and DELETE in that order.
func requireMethods(w http.ResponseWriter, r *http.Request, allowed ...string) bool {
	for _, method := range allowed {
		if r.Method == method {
			return true
		}
	}
	w.Header().Set("Allow", strings.Join(allowed, ", "))
	writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
	return false
}
