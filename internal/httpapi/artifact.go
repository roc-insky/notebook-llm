package httpapi

// Artifact routes: what a note looks like to a browser. /n/{id}/ is the
// rendered page, /n/{id}/assets/... is everything the page references, and
// /n/{id} is the same page one slash short.
//
// Two rules shape every handler here:
//
//   - Ownership is all or nothing. The note is resolved through the store first
//     and someone else's note is a 404, never a 403: a 403 would confirm that
//     the id exists.
//   - The page URL ends in a slash. The artifact references its assets
//     relatively (assets/x.png), so without the slash the browser resolves them
//     one directory too high. /n/{id} therefore redirects instead of serving.

import (
	"bytes"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"notebook/internal/auth"
	"notebook/internal/note"
	"notebook/internal/render"
)

const (
	// artifactFileName is the page the render pipeline writes into a note
	// directory. Until it exists, the placeholder stands in for it: a note that
	// is still being rendered must not look like a missing note.
	artifactFileName = "index.html"

	// artifactCSP is sent as a response header, not only read from the meta tag
	// the page itself carries, because frame-ancestors has no effect in a meta
	// tag. The rest repeats the meta policy so the header alone is complete.
	artifactCSP = "default-src 'none'; img-src 'self' data:; style-src 'unsafe-inline'; " +
		"base-uri 'none'; object-src 'none'; form-action 'none'; frame-ancestors 'none'"
)

// inlineAssetExts is the allowlist of extensions served with
// Content-Disposition: inline. Everything else downloads: an uploaded .html
// must never get to run in the note page's origin, and .svg is a document with
// the same problem, so neither is on the list.
var inlineAssetExts = map[string]bool{
	".avif": true,
	".gif":  true,
	".jpeg": true,
	".jpg":  true,
	".pdf":  true,
	".png":  true,
	".webp": true,
}

// handleArtifactRedirect serves /n/{id}: the same page, one slash short.
//
// The note is resolved before redirecting even though the target page will be
// checked again: the redirect must not answer differently for an id that exists
// and one that does not.
func (s *Server) handleArtifactRedirect(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.UserFrom(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if !requireMethods(w, r, http.MethodGet, http.MethodHead) {
		return
	}
	doc, _, ok := s.resolveArtifact(w, r, u)
	if !ok {
		return
	}
	target := "/n/" + doc.Front.ID + "/"
	if r.URL.RawQuery != "" {
		// Relative asset URLs inside the page inherit the query string anyway,
		// but a link that was shared with ?print=1 must keep it across the hop.
		target += "?" + r.URL.RawQuery
	}
	http.Redirect(w, r, target, http.StatusMovedPermanently)
}

// handleArtifact serves /n/{id}/.
func (s *Server) handleArtifact(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.UserFrom(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if !requireMethods(w, r, http.MethodGet, http.MethodHead) {
		return
	}
	id, ok := artifactID(w, r)
	if !ok {
		return
	}
	// The /n/{id}/ pattern matches the whole subtree, but only its root is the
	// page. A deeper path (say /n/{id}/note.md) is not a route and must not
	// borrow the prefix to reach the note's files.
	if r.URL.Path != "/n/"+id+"/" {
		writeError(w, http.StatusNotFound, "not_found", "not found")
		return
	}
	doc, notePath, ok := s.resolveArtifact(w, r, u)
	if !ok {
		return
	}
	s.serveArtifactPage(w, r, doc, filepath.Dir(notePath))
}

// serveArtifactPage writes the rendered page, or the placeholder while there is
// none yet.
func (s *Server) serveArtifactPage(w http.ResponseWriter, r *http.Request, doc note.Doc, dir string) {
	indexPath := filepath.Join(dir, artifactFileName)
	info, err := os.Lstat(indexPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.Error("stat artifact", "note", doc.Front.ID, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	havePage := err == nil && info.Mode().IsRegular()
	if err == nil && !havePage {
		// A directory or a device where the page belongs means a render did not
		// finish cleanly (or was interrupted). The placeholder is a better answer
		// than 500: the next render overwrites the path anyway.
		slog.Warn("artifact is not a regular file, serving the placeholder",
			"note", doc.Front.ID, "mode", info.Mode())
	}

	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("X-Content-Type-Options", "nosniff")
	// index.html is rewritten in place on every render, so a cached copy is
	// stale as soon as the note is saved.
	h.Set("Cache-Control", "no-cache")
	h.Set("Content-Security-Policy", artifactCSP)

	if havePage {
		// ServeFile handles HEAD, Range and conditional requests; the headers set
		// above win over its content-type guess because it only fills that in
		// when it is still empty.
		http.ServeFile(w, r, indexPath)
		return
	}
	// The placeholder is generated per request: it carries the note title, and
	// holding it in memory would only cache a title that is about to change.
	http.ServeContent(w, r, artifactFileName, time.Time{},
		bytes.NewReader(render.Placeholder(doc.Front.Title)))
}

// handleAsset serves /n/{id}/assets/{name...}.
func (s *Server) handleAsset(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.UserFrom(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if !requireMethods(w, r, http.MethodGet, http.MethodHead) {
		return
	}
	id, ok := artifactID(w, r)
	if !ok {
		return
	}
	prefix := "/n/" + id + "/assets/"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		writeError(w, http.StatusNotFound, "not_found", "not found")
		return
	}
	doc, notePath, ok := s.resolveArtifact(w, r, u)
	if !ok {
		return
	}
	fsys, err := newAssetFS(filepath.Join(filepath.Dir(notePath), noteAssetsDir))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// No assets directory yet is not an error: the note simply has none.
		writeError(w, http.StatusNotFound, "not_found", "asset not found")
		return
	case err != nil:
		slog.Error("open assets directory", "note", doc.Front.ID, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}

	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	// Uploads replace files in place under the same name, so the browser must
	// revalidate instead of keeping a stale copy of an asset that has changed.
	h.Set("Cache-Control", "no-cache")
	if inlineAssetExts[strings.ToLower(path.Ext(r.PathValue("name")))] {
		h.Set("Content-Disposition", "inline")
	} else {
		h.Set("Content-Disposition", "attachment")
	}
	// StripPrefix shifts the request into the note's assets directory; the
	// filesystem below refuses anything that resolves outside it.
	http.StripPrefix(prefix, http.FileServer(fsys)).ServeHTTP(w, r)
}

// resolveArtifact is the shared ownership check of the artifact routes: the id
// must be canonical, the note must exist, belong to u, and not be in the trash.
func (s *Server) resolveArtifact(w http.ResponseWriter, r *http.Request, u auth.User) (note.Doc, string, bool) {
	if _, ok := artifactID(w, r); !ok {
		return note.Doc{}, "", false
	}
	doc, notePath, ok := s.resolveNote(w, r, u)
	if !ok {
		return note.Doc{}, "", false
	}
	if doc.Front.DeletedAt != nil {
		writeError(w, http.StatusNotFound, "not_found", "note not found")
		return note.Doc{}, "", false
	}
	return doc, notePath, true
}

// artifactID validates the {id} segment before it is used for a store or
// filesystem lookup. Only the canonical upper-case spelling resolves, same as
// the JSON note routes.
func artifactID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("id")
	if !note.ValidULID(id) || id != strings.ToUpper(id) {
		writeError(w, http.StatusNotFound, "not_found", "not found")
		return "", false
	}
	return id, true
}

// assetFS serves the files under one note's assets directory and nothing else.
//
// http.Dir follows a symlink wherever it points, so containment is enforced
// here instead: the request is resolved to its real path — symlinks and all —
// and must still land under the real path of the assets directory. Names that
// are not clean slash-separated relative paths are refused before the
// filesystem is touched at all.
type assetFS struct {
	root string // absolute, symlink-free assets directory
}

// newAssetFS opens dir for serving. A missing directory is reported as
// fs.ErrNotExist so the caller can answer 404 rather than 500.
func newAssetFS(dir string) (assetFS, error) {
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return assetFS{}, fs.ErrNotExist
		}
		return assetFS{}, err
	}
	info, err := os.Stat(root)
	if err != nil {
		return assetFS{}, err
	}
	if !info.IsDir() {
		return assetFS{}, fs.ErrNotExist
	}
	return assetFS{root: root}, nil
}

// Open implements http.FileSystem. http.FileServer calls it with a cleaned,
// slash-separated path that starts with "/".
func (a assetFS) Open(name string) (http.File, error) {
	rel := strings.TrimPrefix(name, "/")
	if rel == "" || rel == "." {
		return os.Open(a.root)
	}
	if !fs.ValidPath(rel) {
		return nil, fs.ErrNotExist
	}
	resolved, err := filepath.EvalSymlinks(filepath.Join(a.root, filepath.FromSlash(rel)))
	if err != nil {
		// A dangling link and a missing file are both absent, which is how the
		// FileServer turns them into a 404.
		return nil, err
	}
	if !withinDir(a.root, resolved) {
		return nil, fs.ErrNotExist
	}
	return os.Open(resolved)
}

// withinDir reports whether p is dir itself or below it. Both paths must be
// absolute and free of symlinks for the comparison to mean anything.
func withinDir(dir, p string) bool {
	rel, err := filepath.Rel(dir, p)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." &&
		!strings.HasPrefix(rel, ".."+string(filepath.Separator)) &&
		!filepath.IsAbs(rel))
}
