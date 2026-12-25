package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	pathpkg "path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"notebook/internal/note"
	"notebook/internal/render"
	"notebook/internal/store"
)

const (
	tagCollectionPageSize     = 30
	tagCollectionScanChunk    = 64
	tagCollectionScanLimit    = 300
	maxTagCollectionOffset    = 1_000_000_000
	collectionUnavailableHTML = "<!doctype html>\n<html lang=\"zh-CN\">\n<head>\n<meta charset=\"utf-8\">\n" +
		"<meta name=\"viewport\" content=\"width=device-width, initial-scale=1\">\n" +
		"<meta name=\"referrer\" content=\"no-referrer\">\n" +
		"<title>暂不可读</title>\n</head>\n<body>\n<main><p>暂不可读</p></main>\n</body>\n</html>\n"
)

type collectionNoteView struct {
	ID    string
	Title string
}

type tagCollectionPageData struct {
	TagName string
	Notes   []collectionNoteView
	NextURL string
}

// tagCollectionLink resolves the token on the request through its digest. The
// raw capability token never reaches the store, the logs, or a rendered page.
func (s *Server) tagCollectionLink(w http.ResponseWriter, r *http.Request) (store.TagShare, bool) {
	if s.db == nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return store.TagShare{}, false
	}
	raw := r.PathValue("token")
	sum := sha256.Sum256([]byte(raw))
	link, err := s.db.ResolveTagShare(r.Context(), hex.EncodeToString(sum[:]), time.Now().UTC())
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "not found")
			return store.TagShare{}, false
		}
		slog.Error("httpapi: resolve tag collection", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return store.TagShare{}, false
	}
	return link, true
}

func canonicalNoteID(id string) bool {
	return note.ValidULID(id) && id == strings.ToUpper(id)
}

// collectionLiveNote validates one index candidate against the note file.
// Membership comes from the index query over note_tags; the file must still
// exist, belong to ownerID, and be live. Stale candidates are skipped, not
// errors.
func (s *Server) collectionLiveNote(ownerID string, row store.Note) (collectionNoteView, bool, error) {
	if row.UserID != ownerID || !canonicalNoteID(row.ID) {
		return collectionNoteView{}, false, nil
	}
	dir, err := note.NoteDir(s.cfg.DataDir, ownerID, row.ID)
	if err != nil {
		return collectionNoteView{}, false, err
	}
	noteFile := filepath.Join(dir, noteFileName)
	info, err := os.Stat(noteFile)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return collectionNoteView{}, false, nil
		}
		return collectionNoteView{}, false, err
	}
	if !info.Mode().IsRegular() {
		return collectionNoteView{}, false, nil
	}
	doc, err := note.Read(noteFile)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) ||
			errors.Is(err, note.ErrMissingFrontMatter) ||
			errors.Is(err, note.ErrDuplicateFrontMatter) ||
			errors.Is(err, note.ErrInvalidFrontMatter) ||
			errors.Is(err, note.ErrBodyTooLarge) {
			return collectionNoteView{}, false, nil
		}
		return collectionNoteView{}, false, err
	}
	if !canonicalNoteID(doc.Front.ID) || doc.Front.ID != row.ID ||
		doc.Front.Owner != ownerID || doc.Front.DeletedAt != nil {
		return collectionNoteView{}, false, nil
	}
	return collectionNoteView{ID: row.ID, Title: doc.Front.Title}, true, nil
}

// collectionNotes scans a bounded window of index candidates and returns one
// page of notes whose files are still live members of the collection. The
// returned offset is the exact candidate position where the next page resumes,
// so stale rows can be skipped forever without losing or duplicating live rows.
func (s *Server) collectionNotes(ctx context.Context, ownerID, tagID string, start int) ([]collectionNoteView, int, bool, error) {
	if start < 0 {
		start = 0
	}
	if start > maxTagCollectionOffset {
		start = maxTagCollectionOffset
	}
	items := make([]collectionNoteView, 0, tagCollectionPageSize)
	offset := start
	scanned := 0
	for scanned < tagCollectionScanLimit {
		remaining := tagCollectionScanLimit - scanned
		chunk := tagCollectionScanChunk
		if chunk > remaining {
			chunk = remaining
		}
		rows, err := s.db.ListTaggedNotesPage(ctx, ownerID, "", tagID, chunk, offset)
		if err != nil {
			return nil, 0, false, err
		}
		if len(rows) == 0 {
			return items, offset, false, nil
		}
		exhausted := len(rows) < chunk
		for _, row := range rows {
			candidateOffset := offset
			offset++
			scanned++
			view, ok, err := s.collectionLiveNote(ownerID, row)
			if err != nil {
				return nil, 0, false, err
			}
			if len(items) >= tagCollectionPageSize {
				if ok {
					return items, candidateOffset, true, nil
				}
				continue
			}
			if ok {
				items = append(items, view)
			}
		}
		if exhausted {
			return items, offset, false, nil
		}
	}
	return items, offset, true, nil
}

func collectionStartOffset(r *http.Request) int {
	q := r.URL.Query()
	if raw := q.Get("after"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 0 {
			if n > maxTagCollectionOffset {
				n = maxTagCollectionOffset
			}
			return n
		}
	}
	if raw := q.Get("page"); raw != "" {
		if page, err := strconv.Atoi(raw); err == nil && page > 1 {
			if page-1 > maxTagCollectionOffset/tagCollectionPageSize {
				return maxTagCollectionOffset
			}
			return (page - 1) * tagCollectionPageSize
		}
	}
	return 0
}

func setTagCollectionPageHeaders(h http.Header) {
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", artifactCSP)
}

func writeTagCollectionUnavailable(w http.ResponseWriter, r *http.Request) {
	setTagCollectionPageHeaders(w.Header())
	w.WriteHeader(http.StatusServiceUnavailable)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write([]byte(collectionUnavailableHTML))
}

// collectionArtifactNote performs the shared live-note and membership check
// for detail, asset, and note redirect routes. Index membership alone never
// grants access: the note file must exist, belong to the link owner, not be in
// the trash, and still carry the collection's tag in note_tags.
func (s *Server) collectionArtifactNote(w http.ResponseWriter, r *http.Request, link store.TagShare) (note.Doc, string, bool) {
	doc, notePath, ok := s.loadArtifactNote(w, r, link.UserID, r.PathValue("id"))
	if !ok {
		return note.Doc{}, "", false
	}
	if s.db == nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return note.Doc{}, "", false
	}
	member, err := s.db.NoteHasTag(r.Context(), link.UserID, doc.Front.ID, link.TagID)
	if err != nil {
		slog.Error("httpapi: check collection membership", "note", doc.Front.ID, "tag", link.TagID, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return note.Doc{}, "", false
	}
	if !member {
		writeError(w, http.StatusNotFound, "not_found", "not found")
		return note.Doc{}, "", false
	}
	return doc, notePath, true
}

func (s *Server) handleTagCollectionNotFound(w http.ResponseWriter, r *http.Request) {
	writeError(w, http.StatusNotFound, "not_found", "not found")
}

func (s *Server) handleTagCollectionRedirect(w http.ResponseWriter, r *http.Request) {
	if !requireMethods(w, r, http.MethodGet, http.MethodHead) {
		return
	}
	if _, ok := s.tagCollectionLink(w, r); !ok {
		return
	}
	target := tagShareCollectionPathPrefix + r.PathValue("token") + "/"
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	http.Redirect(w, r, target, http.StatusMovedPermanently)
}

func (s *Server) handleTagCollectionPage(w http.ResponseWriter, r *http.Request) {
	if !requireMethods(w, r, http.MethodGet, http.MethodHead) {
		return
	}
	link, ok := s.tagCollectionLink(w, r)
	if !ok {
		return
	}
	tag, err := s.db.GetTag(r.Context(), link.UserID, link.TagID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "not found")
			return
		}
		slog.Error("httpapi: load tag collection", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	notes, nextOffset, hasMore, err := s.collectionNotes(r.Context(), link.UserID, link.TagID, collectionStartOffset(r))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "not found")
			return
		}
		slog.Error("httpapi: list tag collection notes", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	data := tagCollectionPageData{TagName: tag.Name, Notes: notes}
	if hasMore {
		data.NextURL = fmt.Sprintf("?after=%d", nextOffset)
	}
	writeTagCollectionPage(w, http.StatusOK, data)
}

func (s *Server) handleTagCollectionNoteRedirect(w http.ResponseWriter, r *http.Request) {
	if !requireMethods(w, r, http.MethodGet, http.MethodHead) {
		return
	}
	link, ok := s.tagCollectionLink(w, r)
	if !ok {
		return
	}
	doc, _, ok := s.collectionArtifactNote(w, r, link)
	if !ok {
		return
	}
	target := tagShareCollectionPathPrefix + r.PathValue("token") + "/notes/" + doc.Front.ID + "/"
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	http.Redirect(w, r, target, http.StatusMovedPermanently)
}

func (s *Server) handleTagCollectionNotePage(w http.ResponseWriter, r *http.Request) {
	if !requireMethods(w, r, http.MethodGet, http.MethodHead) {
		return
	}
	link, ok := s.tagCollectionLink(w, r)
	if !ok {
		return
	}
	doc, notePath, ok := s.collectionArtifactNote(w, r, link)
	if !ok {
		return
	}
	f, err := render.OpenCurrentArtifact(filepath.Join(filepath.Dir(notePath), artifactFileName), doc)
	if err != nil {
		if errors.Is(err, render.ErrArtifactStale) {
			writeTagCollectionUnavailable(w, r)
			return
		}
		slog.Error("httpapi: open tag collection artifact", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		slog.Error("httpapi: stat tag collection artifact", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if !info.Mode().IsRegular() {
		writeTagCollectionUnavailable(w, r)
		return
	}
	w.Header().Set("Referrer-Policy", "no-referrer")
	s.serveArtifactFile(w, r, f, info, "no-store")
}

func (s *Server) handleTagCollectionAsset(w http.ResponseWriter, r *http.Request) {
	if !requireMethods(w, r, http.MethodGet, http.MethodHead) {
		return
	}
	link, ok := s.tagCollectionLink(w, r)
	if !ok {
		return
	}
	doc, notePath, ok := s.collectionArtifactNote(w, r, link)
	if !ok {
		return
	}
	name := r.PathValue("name")
	if name == "" {
		writeError(w, http.StatusNotFound, "not_found", "not found")
		return
	}
	f, err := render.OpenCurrentArtifact(filepath.Join(filepath.Dir(notePath), artifactFileName), doc)
	if err != nil {
		if errors.Is(err, render.ErrArtifactStale) {
			writeError(w, http.StatusNotFound, "not_found", "not found")
			return
		}
		slog.Error("httpapi: open tag collection artifact for asset", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	defer f.Close()
	allowed, err := render.ArtifactAssetNames(f)
	if err != nil {
		slog.Error("httpapi: read tag collection artifact assets", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if _, ok := allowed[name]; !ok {
		writeError(w, http.StatusNotFound, "not_found", "not found")
		return
	}
	prefix := tagShareCollectionPathPrefix + r.PathValue("token") + "/notes/" + doc.Front.ID + "/assets/"
	w.Header().Set("Referrer-Policy", "no-referrer")
	s.serveNoteAsset(w, r, doc, notePath, prefix, name, "no-store")
}

func isCollectionNamespacePath(raw string) bool {
	for _, candidate := range []string{raw, pathpkg.Clean("/" + raw)} {
		trimmed := strings.TrimPrefix(candidate, "/")
		if trimmed == "collections" || strings.HasPrefix(trimmed, "collections/") {
			return true
		}
	}
	return false
}

type collectionResponseWriter struct {
	http.ResponseWriter
	head        bool
	wroteHeader bool
}

func (w *collectionResponseWriter) applyHeaders() {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
}

func (w *collectionResponseWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.applyHeaders()
	w.wroteHeader = true
	w.ResponseWriter.WriteHeader(status)
}

func (w *collectionResponseWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.head {
		return len(b), nil
	}
	return w.ResponseWriter.Write(b)
}

func (w *collectionResponseWriter) Flush() {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// collectionCleanPath mirrors the path-cleaning ServeMux applies (via net/http
// cleanPath) before matching, including preserving a trailing slash. It is
// applied to the escaped path because that is what ServeMux canonicalizes.
func collectionCleanPath(p string) string {
	if p == "" {
		return "/"
	}
	if p[0] != '/' {
		p = "/" + p
	}
	np := pathpkg.Clean(p)
	if p[len(p)-1] == '/' && np != "/" {
		if len(p) == len(np)+1 && strings.HasPrefix(p, np) {
			np = p
		} else {
			np += "/"
		}
	}
	return np
}

// withCollectionSecurity applies the capability-link privacy headers to every
// response in the collection namespace, including errors and explicit
// redirects. It also rejects noncanonical paths in that namespace before the
// mux can issue an implicit clean-path redirect ahead of token authorization.
// Inner handlers cannot weaken the headers because cache and referrer headers
// are rewritten immediately before the status line is committed.
func (s *Server) withCollectionSecurity(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isCollectionNamespacePath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		cw := &collectionResponseWriter{ResponseWriter: w, head: r.Method == http.MethodHead}
		// CONNECT requests are not path-cleaned by ServeMux.
		if r.Method != http.MethodConnect {
			escapedPath := r.URL.EscapedPath()
			if collectionCleanPath(escapedPath) != escapedPath {
				s.handleTagCollectionNotFound(cw, r)
				return
			}
		}
		next.ServeHTTP(cw, r)
		if !cw.wroteHeader {
			cw.WriteHeader(http.StatusOK)
		}
	})
}
