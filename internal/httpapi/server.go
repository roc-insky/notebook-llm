package httpapi

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"notebook/internal/auth"
	"notebook/internal/config"
	"notebook/internal/render"
	"notebook/internal/store"
)

// Deps carries the collaborators handlers need.
//
// Queue is optional: a server built without a render worker (unit tests, or a
// read-only deployment) still serves every route, and the manual retry falls
// back to moving the row itself. A wired server passes the worker so a retry
// also wakes it instead of waiting for the next poll.
type Deps struct {
	DB    *store.DB
	Queue render.Queue
}

// Server is the HTTP handler tree. It owns the database, the login rate
// limiter and the router, so tests can drive it directly with ServeHTTP.
type Server struct {
	cfg     config.Config
	db      *store.DB
	queue   render.Queue
	limiter *loginLimiter
	handler http.Handler

	// noteLocks serializes the read-modify-write of one note. The API is a
	// single-process writer, so a per-id mutex closes the lost-update window
	// between reading the current revision and renaming the new file into
	// place. Entries are never evicted: deleting a lock that another goroutine
	// is about to wait on would reintroduce the race it prevents.
	noteLocks sync.Map // map[string]*sync.Mutex

	// tagLocks serializes tag deletes, collection link changes and explicit
	// note tag writes for one account. Note handlers take this lock before
	// noteLocks.
	tagLocks sync.Map // map[string]*sync.Mutex

	// exposureChallenges holds short-lived, one-shot confirmations for note
	// writes that newly expose a tag with live collection links. Only the
	// SHA-256 digest of each confirmation is stored.
	exposureMu         sync.Mutex
	exposureChallenges map[string]exposureChallenge
}

// lockNote takes the per-note write lock and returns its release function.
func (s *Server) lockNote(id string) func() {
	m, _ := s.noteLocks.LoadOrStore(id, &sync.Mutex{})
	mu := m.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// New builds the HTTP handler. The session and origin middleware are applied
// once around the whole mux (see withOriginCheck) so a newly registered write
// route cannot silently opt out of CSRF defence; auth.RequireUser stays on the
// individual routes that need an authenticated principal.
func New(cfg config.Config, deps Deps) *Server {
	s := &Server{
		cfg:     cfg,
		db:      deps.DB,
		queue:   deps.Queue,
		limiter: newLoginLimiter(),
	}

	if s.db != nil {
		// Drop rows left behind by a previous process. Expired sessions are
		// otherwise only removed by logout or when their cookie is presented.
		if n, err := s.db.DeleteExpiredSessions(context.Background(), time.Now().UTC()); err != nil {
			log.Printf("httpapi: delete expired sessions: %v", err)
		} else if n > 0 {
			log.Printf("httpapi: deleted %d expired sessions", n)
		}
		// Expired share links are already unusable; this only keeps the table
		// bounded. The 24h window leaves a revoked-or-expired link visible to
		// a log investigation for a day.
		if n, err := s.db.DeleteExpiredShareLinks(context.Background(), time.Now().UTC().Add(-24*time.Hour)); err != nil {
			log.Printf("httpapi: delete expired share links: %v", err)
		} else if n > 0 {
			log.Printf("httpapi: deleted %d expired share links", n)
		}
	}

	mux := http.NewServeMux()
	mux.Handle("/healthz", http.HandlerFunc(handleHealthz))
	mux.Handle("/api/login", http.HandlerFunc(s.handleLogin))
	mux.Handle("/api/logout", http.HandlerFunc(s.handleLogout))
	mux.Handle("/api/me", auth.RequireUser(http.HandlerFunc(s.handleMe)))
	mux.Handle("POST /api/password", auth.RequireUser(http.HandlerFunc(s.handlePassword)))
	mux.Handle("/api/tokens", auth.RequireUser(http.HandlerFunc(s.handleAPITokens)))
	mux.Handle("/api/tokens/{id}", auth.RequireUser(http.HandlerFunc(s.handleAPIToken)))
	mux.Handle("/api/preview", auth.RequireUser(s.previewHandler()))
	mux.Handle("/api/admin/users", auth.RequireAdmin(http.HandlerFunc(s.handleAdminUsers)))
	mux.Handle("/api/admin/users/{id}", auth.RequireAdmin(http.HandlerFunc(s.handleAdminUser)))
	mux.Handle("/api/audit", auth.RequireAdmin(http.HandlerFunc(s.handleAudit)))
	mux.Handle("/api/trash", auth.RequireUser(http.HandlerFunc(s.handleTrash)))
	mux.Handle("/api/notes", auth.RequireUser(http.HandlerFunc(s.handleNotes)))
	mux.Handle("/api/tags", auth.RequireUser(http.HandlerFunc(s.handleTags)))
	mux.Handle("/api/tags/{tagID}", auth.RequireUser(http.HandlerFunc(s.handleTag)))
	mux.Handle("/api/tags/{tagID}/shares", auth.RequireUser(http.HandlerFunc(s.handleTagShares)))
	mux.Handle("/api/tags/{tagID}/shares/{shareID}", auth.RequireUser(http.HandlerFunc(s.handleTagShareRevoke)))
	mux.Handle("/api/tags/{tagID}/shares/{shareID}/replace", auth.RequireUser(http.HandlerFunc(s.handleTagShareReplace)))
	mux.Handle("/api/notes/{id}", auth.RequireUser(http.HandlerFunc(s.handleNote)))
	mux.Handle("/api/notes/{id}/assets", auth.RequireUser(http.HandlerFunc(s.handleNoteAssets)))
	mux.Handle("/api/notes/{id}/fork", auth.RequireUser(http.HandlerFunc(s.handleFork)))
	mux.Handle("/api/notes/{id}/restore", auth.RequireUser(http.HandlerFunc(s.handleRestore)))
	mux.Handle("/api/notes/{id}/render", auth.RequireUser(http.HandlerFunc(s.handleRender)))
	mux.Handle("/api/notes/{id}/share", auth.RequireUser(http.HandlerFunc(s.handleNoteShare)))
	mux.Handle("/api/notes/{id}/shares", auth.RequireUser(http.HandlerFunc(s.handleNoteShares)))
	mux.Handle("/api/notes/{id}/shares/{shareId}", auth.RequireUser(http.HandlerFunc(s.handleNoteShareRevoke)))
	// The artifact lives under /n/, outside the JSON API, because the page and
	// its relative asset URLs have to keep working in a plain browser. The
	// no-slash pattern is a redirect, not a second copy of the page.
	mux.Handle("/n/{id}", auth.RequireUser(http.HandlerFunc(s.handleArtifactRedirect)))
	mux.Handle("/n/{id}/", auth.RequireUser(http.HandlerFunc(s.handleArtifact)))
	mux.Handle("/n/{id}/assets/{name...}", auth.RequireUser(http.HandlerFunc(s.handleAsset)))
	// Share links are capability URLs: the token in the path is the only
	// credential, so these routes deliberately sit outside auth.RequireUser.
	// They are still under withSession, so a bad Bearer token fails closed
	// instead of being ignored as "anonymous".
	mux.Handle("/s/{token}", http.HandlerFunc(s.handleShareRedirect))
	mux.Handle("/s/{token}/", http.HandlerFunc(s.handleSharePage))
	mux.Handle("/s/{token}/assets/{name...}", http.HandlerFunc(s.handleShareAsset))
	// Tag collection links are capability URLs too. The exact subpaths cover
	// this namespace; the fallback keeps unknown collection paths out of the
	// login redirect that owns the generic "/" handler.
	mux.HandleFunc("/collections", s.handleTagCollectionNotFound)
	mux.HandleFunc("/collections/", s.handleTagCollectionNotFound)
	mux.HandleFunc("/collections/{token}", s.handleTagCollectionRedirect)
	mux.HandleFunc("/collections/{token}/{$}", s.handleTagCollectionPage)
	mux.HandleFunc("/collections/{token}/notes/{id}", s.handleTagCollectionNoteRedirect)
	mux.HandleFunc("/collections/{token}/notes/{id}/{$}", s.handleTagCollectionNotePage)
	mux.HandleFunc("/collections/{token}/notes/{id}/assets/{name...}", s.handleTagCollectionAsset)
	// HTML surface. The list page owns "/"; everything unmatched renders the
	// same not-found page instead of leaking the mux's plain-text 404.
	mux.HandleFunc("GET /login", s.handleLoginPage)
	mux.HandleFunc("POST /login", s.handleLoginSubmit)
	mux.HandleFunc("POST /logout", s.handleLogoutPage)
	mux.HandleFunc("GET /{$}", s.handleListPage)
	mux.HandleFunc("GET /edit/{id}", s.handleEditorPage)
	mux.HandleFunc("GET /tags", s.handleTagsPage)
	mux.HandleFunc("GET /trash", s.handleTrashPage)
	mux.HandleFunc("GET /admin/users", s.handleAdminUsersPage)
	mux.HandleFunc("POST /admin/users", s.handleAdminCreateUserPage)
	mux.HandleFunc("POST /admin/users/{id}/reset", s.handleAdminResetPasswordPage)
	mux.HandleFunc("POST /admin/users/{id}/toggle", s.handleAdminToggleUserPage)
	mux.HandleFunc("GET /admin/uploads", s.handleAdminUploadsPage)
	mux.HandleFunc("POST /admin/uploads", s.handleAdminSaveUploadsPage)
	mux.HandleFunc("GET /account", s.handleAccountPage)
	mux.HandleFunc("POST /account", s.handleAccountSubmit)
	mux.HandleFunc("POST /account/tokens", s.handleAccountTokenCreate)
	mux.HandleFunc("POST /account/tokens/{id}/revoke", s.handleAccountTokenRevoke)
	mux.HandleFunc("GET /preview-frame", s.handlePreviewFrame)
	mux.Handle("/static/", s.handleStatic())
	mux.HandleFunc("/", s.handlePageNotFound)

	// Order matters: the origin check runs first so a cross-site write is
	// rejected before the session lookup touches the database. The collection
	// security wrapper is outermost so it rejects noncanonical collection paths
	// before the mux can redirect, and covers every early error/redirect in that
	// namespace.
	s.handler = s.withCollectionSecurity(s.withOriginCheck(s.withSession(mux)))
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

// withSession resolves the session cookie, if any, into the request context.
// It leaves anonymous requests alone (routes that need a user wrap themselves
// in auth.RequireUser) but reports a genuine database failure as 500 rather
// than pretending the caller is logged out.
func (s *Server) withSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.db == nil {
			next.ServeHTTP(w, r)
			return
		}
		// An API token is checked first: a request that presents one is
		// authenticated by it, and an invalid token must fail closed rather
		// than silently fall back to a cookie the caller did not mean to use.
		if token := auth.BearerToken(r); token != "" {
			u, err := s.db.UserByAPIToken(r.Context(), token)
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					writeError(w, http.StatusUnauthorized, "unauthorized", "invalid or revoked API token")
					return
				}
				log.Printf("httpapi: resolve API token: %v", err)
				writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
				return
			}
			ctx := auth.WithUser(r.Context(), auth.User{
				ID:       u.ID,
				Username: u.Username,
				Role:     u.Role,
			})
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}

		c, err := r.Cookie(auth.CookieName)
		if err != nil || c.Value == "" {
			next.ServeHTTP(w, r)
			return
		}
		info, err := s.db.SessionInfo(r.Context(), c.Value)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				next.ServeHTTP(w, r)
				return
			}
			log.Printf("httpapi: resolve session: %v", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
		// The browser's cookie carries the Max-Age set at login. When the
		// server slides expires_at it must re-issue the cookie too, otherwise
		// an active user is logged out exactly seven days after logging in.
		// Login and logout manage their own cookie, so skip them.
		if info.Slid && !managesOwnCookie(r.URL.Path) {
			auth.SetSessionCookie(w, r, c.Value, info.TTL)
		}
		ctx := auth.WithUser(r.Context(), auth.User{
			ID:       info.User.ID,
			Username: info.User.Username,
			Role:     info.User.Role,
		})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// managesOwnCookie reports the routes whose handlers set or clear the session
// cookie themselves, where the sliding re-issue would only add a duplicate
// Set-Cookie header.
func managesOwnCookie(path string) bool {
	return path == "/api/login" || path == "/api/logout"
}

// withOriginCheck rejects state-changing requests that a browser marks as
// cross-origin. It is installed once around the whole mux, so every current and
// future route is covered by construction.
//
// Rule: GET and HEAD pass without an origin check because reads cannot change
// state. Every other method must omit Origin (curl, CLI, proxies that strip it)
// or present an Origin whose host equals the request Host; Sec-Fetch-Site:
// cross-site is rejected in all cases.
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
