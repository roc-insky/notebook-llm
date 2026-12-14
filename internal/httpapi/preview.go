package httpapi

// POST /api/preview renders markdown for the editor's side-by-side preview.
//
// It is deliberately not a render-and-store pipeline: the browser owns the
// document, the server only typesets what the editor already has. Mermaid fences
// stay placeholders (render.Markdown collects their sources) because the browser
// frame loads the diagram library itself; the server never starts a browser.
//
// The endpoint is expensive relative to the rest of the API (a full markdown
// render per keystroke burst), so it is rate limited per user with a token
// bucket: 5 requests/second, burst 10. A limiter is created once per Server when
// the route is registered, which is why the route is a small handler object
// rather than a method with a Server field.

import (
	"encoding/json"
	"io"
	"log"
	"math"
	"mime"
	"net/http"
	"sync"
	"time"

	"notebook/internal/auth"
	"notebook/internal/render"
)

const (
	// previewMaxBody is the largest markdown document the endpoint renders.
	previewMaxBody = 256 << 10
	// previewRate and previewBurst parameterise the per-user token bucket.
	previewRate  = 5.0
	previewBurst = 10.0
	// previewMaxBuckets bounds the limiter's map. Buckets that have refilled
	// completely are equivalent to absent, so eviction is lossless.
	previewMaxBuckets = 4096
	// previewJSONSlack bounds the encoded JSON envelope before it is parsed.
	// encoding/json can emit up to six bytes per input byte (\uXXXX escapes,
	// including the HTML escapes it applies to <, > and &), so a body at the
	// markdown cap must still fit.
	previewJSONSlack = previewMaxBody*6 + 4096
)

// previewResponse is the wire shape. mermaid is additive (the design table only
// names html) because the preview frame renders diagrams in the browser and
// needs the sources that were replaced by placeholders.
type previewResponse struct {
	HTML    string   `json:"html"`
	Mermaid []string `json:"mermaid"`
}

// previewAPI serves /api/preview with its own limiter.
type previewAPI struct {
	limiter *previewLimiter
}

// previewHandler builds the route handler once per Server, so all requests share
// one bucket map.
func (s *Server) previewHandler() http.Handler {
	return &previewAPI{limiter: newPreviewLimiter()}
}

func (p *previewAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	u, ok := auth.UserFrom(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if !p.limiter.allow(u.ID) {
		// One second is enough for the bucket to have a token again at 5/s.
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusTooManyRequests, "rate_limited", "too many preview requests")
		return
	}

	body, ok := readPreviewBody(w, r)
	if !ok {
		return
	}
	if len(body) == 0 {
		writeJSONNoStore(w, http.StatusOK, previewResponse{HTML: "", Mermaid: []string{}})
		return
	}

	html, mermaid, err := render.Markdown(body)
	if err != nil {
		log.Printf("httpapi: preview render: %v", err)
		writeError(w, http.StatusInternalServerError, "render_failed", "could not render markdown")
		return
	}
	if mermaid == nil {
		mermaid = []string{}
	}
	writeJSONNoStore(w, http.StatusOK, previewResponse{HTML: html, Mermaid: mermaid})
}

// readPreviewBody accepts both shapes the UI can send: a raw markdown body
// (text/plain) and a JSON envelope ({"body":"..."}). Either way the decoded
// markdown is capped at previewMaxBody; 413 is the only answer for a larger
// document.
func readPreviewBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))

	if mediaType == "application/json" {
		raw, err := io.ReadAll(io.LimitReader(r.Body, int64(previewJSONSlack)+1))
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "could not read request body")
			return nil, false
		}
		if len(raw) > previewJSONSlack {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "markdown body is limited to 256 KB")
			return nil, false
		}
		if len(raw) == 0 {
			return nil, true
		}
		var req struct {
			Body string `json:"body"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body")
			return nil, false
		}
		if len(req.Body) > previewMaxBody {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "markdown body is limited to 256 KB")
			return nil, false
		}
		return []byte(req.Body), true
	}

	raw, err := io.ReadAll(io.LimitReader(r.Body, previewMaxBody+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "could not read request body")
		return nil, false
	}
	if len(raw) > previewMaxBody {
		writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "markdown body is limited to 256 KB")
		return nil, false
	}
	return raw, true
}

// previewBucket is the token state of one user.
type previewBucket struct {
	tokens float64
	last   time.Time
}

// previewLimiter is an in-memory per-user token bucket. It is not persistent:
// a restart clears it, exactly like the login limiter, because it protects
// capacity, not the audit trail.
type previewLimiter struct {
	mu      sync.Mutex
	buckets map[string]*previewBucket
	now     func() time.Time
}

func newPreviewLimiter() *previewLimiter {
	return &previewLimiter{
		buckets: make(map[string]*previewBucket),
		now:     func() time.Time { return time.Now().UTC() },
	}
}

// allow takes one token from key's bucket, refilling it for the time elapsed.
// A full bucket and an absent one are equivalent, so eviction never changes a
// decision.
func (l *previewLimiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	b, ok := l.buckets[key]
	if !ok {
		l.evict(now)
		b = &previewBucket{tokens: previewBurst, last: now}
		l.buckets[key] = b
	}
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens = math.Min(previewBurst, b.tokens+elapsed*previewRate)
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// evict keeps the map bounded. A bucket idle for long enough to have refilled
// carries no information, so those go first; if the map is genuinely full of
// active users, the least recently used bucket is dropped (it refills to full
// on its next request, which is the same state it would have reached anyway).
func (l *previewLimiter) evict(now time.Time) {
	if len(l.buckets) < previewMaxBuckets {
		return
	}
	fullAfter := time.Duration(previewBurst / previewRate * float64(time.Second))
	var oldestKey string
	var oldest time.Time
	for key, b := range l.buckets {
		if now.Sub(b.last) >= fullAfter {
			delete(l.buckets, key)
			return
		}
		if oldestKey == "" || b.last.Before(oldest) {
			oldestKey, oldest = key, b.last
		}
	}
	if oldestKey != "" {
		delete(l.buckets, oldestKey)
	}
}
