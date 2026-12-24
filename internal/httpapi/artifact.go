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
	"syscall"
	"time"

	"notebook/internal/auth"
	"notebook/internal/note"
	"notebook/internal/render"
	"notebook/internal/store"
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
// the same problem, so neither is on the list. Only the four sniffed image
// types (PNG, JPEG, WebP, GIF) and PDF are inline; .avif is deliberately not
// here even though it is an image type, so it always downloads.
var inlineAssetExts = map[string]bool{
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

	// index.html is rewritten in place on every render, so a cached copy is
	// stale as soon as the note is saved.
	setArtifactPageHeaders(w.Header(), "no-cache")

	if havePage {
		// Keep the legacy owner/share behavior: any regular page is served, even
		// an unmarked one written before the current-note marker existed. Once
		// opened, stream this same handle so a concurrent atomic publish cannot
		// swap the bytes under the response.
		f, openErr := os.Open(indexPath)
		if openErr != nil {
			if errors.Is(openErr, fs.ErrNotExist) {
				havePage = false
			} else {
				slog.Error("open artifact", "note", doc.Front.ID, "error", openErr)
				writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
				return
			}
		} else {
			defer f.Close()
			info, statErr := f.Stat()
			if statErr != nil {
				slog.Error("stat opened artifact", "note", doc.Front.ID, "error", statErr)
				writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
				return
			}
			if info.Mode().IsRegular() {
				s.serveArtifactFile(w, r, f, info, "no-cache")
				return
			}
			slog.Warn("artifact changed to a non-regular file, serving the placeholder",
				"note", doc.Front.ID, "mode", info.Mode())
			havePage = false
		}
	}
	// A failed render never produces a page, and the placeholder's automatic
	// refresh would promise one forever. Say so instead, once: the reader (and
	// the owner in the editor) can retry from there.
	if s.db != nil {
		state, err := s.db.RenderStateByID(r.Context(), doc.Front.ID)
		switch {
		case err == nil && state.Status == "failed":
			http.ServeContent(w, r, artifactFileName, time.Time{},
				bytes.NewReader(render.Failed(doc.Front.Title, state.RenderError)))
			return
		case err != nil && !errors.Is(err, store.ErrNotFound):
			// The index is broken, but the note exists and its artifact does not.
			// Say so instead of serving the "生成中" page, which would hide the
			// failure and keep promising a page every three seconds.
			slog.Error("read render state for artifact", "note", doc.Front.ID, "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
	}
	// The placeholder is generated per request: it carries the note title, and
	// holding it in memory would only cache a title that is about to change.
	http.ServeContent(w, r, artifactFileName, time.Time{},
		bytes.NewReader(render.Placeholder(doc.Front.Title)))
}

// setArtifactPageHeaders applies the page response policy shared by the
// legacy routes and the verified collection route.
func setArtifactPageHeaders(h http.Header, cacheControl string) {
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", cacheControl)
	h.Set("Content-Security-Policy", artifactCSP)
}

// serveArtifactFile streams an already-open artifact handle. It never reopens
// the path, so the bytes sent are the inode the caller verified. ServeContent
// handles HEAD, Range and conditional requests.
func (s *Server) serveArtifactFile(w http.ResponseWriter, r *http.Request, f *os.File, info os.FileInfo, cacheControl string) {
	setArtifactPageHeaders(w.Header(), cacheControl)
	http.ServeContent(w, r, artifactFileName, info.ModTime(), f)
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
	s.serveNoteAsset(w, r, doc, notePath, prefix, r.PathValue("name"), "no-cache")
}

// serveNoteAsset serves one file from a note's assets directory. prefix is the
// URL prefix before "assets/" that the FileServer strips; name is the {name...}
// path value. /n/ and /s/ differ only in that prefix, so the file-serving rules
// (preflight, symlink refusal, disposition, index.html) live here once.
func (s *Server) serveNoteAsset(w http.ResponseWriter, r *http.Request, doc note.Doc, notePath, prefix, name, cacheControl string) {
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

	// Preflight the request through the same filesystem the FileServer will use.
	// Invalid names, symlinks and directories become 404s in the JSON envelope
	// the rest of the API speaks, rather than FileServer's plain-text 404 or a
	// directory listing.
	resolved, err := fsys.resolve("/" + name)
	var info os.FileInfo
	if err == nil {
		info, err = os.Lstat(resolved)
		if err == nil && (info.IsDir() || !info.Mode().IsRegular()) {
			err = fs.ErrNotExist
		}
	}
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrInvalid) {
			writeError(w, http.StatusNotFound, "not_found", "asset not found")
			return
		}
		slog.Error("resolve asset", "note", doc.Front.ID, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}

	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", cacheControl)
	if inlineAssetExts[strings.ToLower(path.Ext(name))] {
		h.Set("Content-Disposition", "inline")
	} else {
		h.Set("Content-Disposition", "attachment")
	}
	// http.FileServer treats a name ending in index.html as a directory index
	// and redirects it to "./", which would hand a browser a directory URL and
	// lose a file the page references by name. Every name here is just a file,
	// so that one is served directly.
	if path.Base(name) == "index.html" {
		f, err := os.Open(resolved)
		if err != nil {
			slog.Error("open asset", "note", doc.Front.ID, "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
		defer f.Close()
		http.ServeContent(w, r, path.Base(name), info.ModTime(), f)
		return
	}
	// StripPrefix shifts the request into the note's assets directory; the
	// filesystem below refuses anything that resolves outside it, and the only
	// paths that reach this point are regular files.
	http.StripPrefix(prefix, http.FileServer(fsys)).ServeHTTP(w, r)
}

// resolveArtifact is the shared ownership check of the artifact routes: the id
// must be canonical, the note must exist, belong to u, and not be in the trash.
func (s *Server) resolveArtifact(w http.ResponseWriter, r *http.Request, u auth.User) (note.Doc, string, bool) {
	id, ok := artifactID(w, r)
	if !ok {
		return note.Doc{}, "", false
	}
	return s.loadArtifactNote(w, r, u.ID, id)
}

// loadArtifactNote is the shared ownership check of the artifact routes: the id
// must be canonical, the note must exist, belong to ownerID, and not be in the
// trash. /n/ takes ownerID from the session, /s/ from the share link.
func (s *Server) loadArtifactNote(w http.ResponseWriter, r *http.Request, ownerID, id string) (note.Doc, string, bool) {
	if !note.ValidULID(id) || id != strings.ToUpper(id) {
		writeError(w, http.StatusNotFound, "not_found", "not found")
		return note.Doc{}, "", false
	}
	doc, notePath, ok := s.resolveNoteByID(w, r, ownerID, id)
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
//
// The directory itself must be real: adopting a symlink here would make its
// target the serving root, and everything under it would be served as if it
// belonged to the note. Only the link is refused — symlinked ancestors are fine
// and are normalized below.
func newAssetFS(dir string) (assetFS, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return assetFS{}, fs.ErrNotExist
		}
		return assetFS{}, err
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return assetFS{}, fs.ErrNotExist
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return assetFS{}, fs.ErrNotExist
		}
		return assetFS{}, err
	}
	return assetFS{root: root}, nil
}

// resolve maps a FileServer name to the real file behind it. Every refusal is
// fs.ErrNotExist: the FileServer turns that into a 404, and no other error
// should tell a caller what it does not need to know.
//
// A symlink is refused even when it points inside the assets directory. The
// response disposition is chosen from the URL's extension while the content
// type comes from the file's name, so x.png -> evil.html would otherwise be
// served inline as HTML in the note's origin.
func (a assetFS) resolve(name string) (string, error) {
	rel := strings.TrimPrefix(name, "/")
	if rel == "" || rel == "." {
		return a.root, nil
	}
	// fs.ValidPath rejects dot-dot elements and empty ones, but accepts a NUL
	// byte, which the OS then rejects with EINVAL.
	if !fs.ValidPath(rel) || strings.ContainsRune(rel, 0) {
		return "", fs.ErrNotExist
	}
	want := filepath.Join(a.root, filepath.FromSlash(rel))
	resolved, err := filepath.EvalSymlinks(want)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrInvalid) || errors.Is(err, syscall.EINVAL) {
			return "", fs.ErrNotExist
		}
		return "", err
	}
	if resolved != want {
		return "", fs.ErrNotExist
	}
	if !withinDir(a.root, resolved) {
		return "", fs.ErrNotExist
	}
	return resolved, nil
}

// Open implements http.FileSystem. http.FileServer calls it with a cleaned,
// slash-separated path that starts with "/". Directories are refused as well:
// the route has no business serving a listing, and FileServer renders one for
// any directory it is allowed to open.
func (a assetFS) Open(name string) (http.File, error) {
	resolved, err := a.resolve(name)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fs.ErrNotExist
		}
		return nil, err
	}
	if info.IsDir() || !info.Mode().IsRegular() {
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
