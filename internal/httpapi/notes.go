package httpapi

// Note routes. The invariant, stated once and enforced everywhere below:
// note.md is the truth and the PostgreSQL row is a disposable index.
//
// Every mutation therefore writes the file first — note.WriteAtomic is the
// single commit point and the caller bumps Revision and UpdatedAt before
// calling it — and only then upserts the derived row from the document that
// was actually written. For a write without tagIds, an index failure is logged
// and never returned: the write already succeeded, and "notebook reindex"
// rebuilds the row from the file. A write that explicitly sets tagIds treats
// the note row and its note_tags links as one commit: if that index write
// fails, the response is 500 rather than a success whose tags were not
// recorded. Tag catalog rows and note_tags links are authoritative database
// data, not file-derived; note.md carries content only.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"notebook/internal/auth"
	"notebook/internal/mdtext"
	"notebook/internal/note"
	"notebook/internal/render"
	"notebook/internal/store"
)

const (
	// noteFileName is the single file that holds a note.
	noteFileName = "note.md"
	// noteAssetsDir holds the note's images and attachments, copied on fork.
	noteAssetsDir = "assets"
	// forkTitleSuffix is appended to the source title, per the plan.
	forkTitleSuffix = " (副本)"
	// untitledNote is the create default when the client omits a title.
	untitledNote = "未命名"
	// maxNoteTitleRunes bounds a title in characters, not bytes.
	maxNoteTitleRunes = 200
	// notesRequestLimit leaves room for JSON escaping around a 2 MiB body. The
	// exact limit is checked on the decoded body, so an oversized note gets a
	// 413 instead of a truncated-JSON 400.
	notesRequestLimit = 4*note.MaxBodyBytes + (1 << 16)
	// notesDefaultLimit and notesMaxLimit bound the list page size.
	notesDefaultLimit = 50
	notesMaxLimit     = 200
)

// notePayload is the full note representation: create, get, update, restore and
// fork all return it, so a client never has to guess which fields changed.
type notePayload struct {
	ID           string     `json:"id"`
	Title        string     `json:"title"`
	Body         string     `json:"body"`
	Revision     int        `json:"revision"`
	CreatedAt    time.Time  `json:"createdAt"`
	UpdatedAt    time.Time  `json:"updatedAt"`
	DeletedAt    *time.Time `json:"deletedAt"`
	SizeBytes    int64      `json:"sizeBytes"`
	HasMermaid   bool       `json:"hasMermaid"`
	TagIDs       []string   `json:"tagIds"`
	SharedTagIDs []string   `json:"sharedTagIds"`
}

// noteListItem is one row of GET /api/notes. It omits the body on purpose: a
// page of 200 notes must not load 400 MiB of text.
type noteListItem struct {
	ID         string    `json:"id"`
	Title      string    `json:"title"`
	UpdatedAt  time.Time `json:"updatedAt"`
	Revision   int       `json:"revision"`
	SizeBytes  int64     `json:"sizeBytes"`
	HasMermaid bool      `json:"hasMermaid"`
	TagIDs     []string  `json:"tagIds"`
}

type noteListResponse struct {
	Items []noteListItem `json:"items"`
}

// createNoteRequest uses pointers so an omitted title is distinguishable from
// an explicitly empty one: omitted means "give me the default", empty is a 400.
type createNoteRequest struct {
	Title  *string     `json:"title"`
	Body   *string     `json:"body"`
	TagIDs tagIDsField `json:"tagIds"`
}

// updateNoteRequest mirrors createNoteRequest and adds the revision the client
// believes it is editing.
type updateNoteRequest struct {
	Revision *int        `json:"revision"`
	Title    *string     `json:"title"`
	Body     *string     `json:"body"`
	TagIDs   tagIDsField `json:"tagIds"`
}

// handleNotes serves /api/notes.
func (s *Server) handleNotes(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.UserFrom(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if !requireMethods(w, r, http.MethodGet, http.MethodPost) {
		return
	}
	if r.Method == http.MethodPost {
		s.createNote(w, r, u)
		return
	}
	s.listNotes(w, r, u)
}

// handleNote serves /api/notes/{id}.
func (s *Server) handleNote(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.UserFrom(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if !requireMethods(w, r, http.MethodGet, http.MethodPut, http.MethodDelete) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		s.getNote(w, r, u)
	case http.MethodPut:
		s.updateNote(w, r, u)
	default:
		s.deleteNote(w, r, u)
	}
}

func (s *Server) createNote(w http.ResponseWriter, r *http.Request, u auth.User) {
	var req createNoteRequest
	if !decodeNoteRequest(w, r, &req) {
		return
	}
	title, err := requestedTitle(req.Title, untitledNote)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_title", err.Error())
		return
	}
	body := ""
	if req.Body != nil {
		body = *req.Body
	}
	if !checkNoteBody(w, body) {
		return
	}

	var tagIDs []string
	if req.TagIDs.set {
		unlockTags := s.lockTagWrites(u.ID)
		defer unlockTags()
		var err error
		tagIDs, err = s.validateTagIDs(r.Context(), u.ID, req.TagIDs.ids)
		if err != nil {
			writeTagIDsError(w, err)
			return
		}
	}

	now := time.Now().UTC()
	id := note.NewID()
	path, ok := s.notePath(w, u.ID, id)
	if !ok {
		return
	}
	doc := note.Doc{
		Front: note.Front{
			ID:        id,
			Title:     title,
			Owner:     u.ID,
			CreatedAt: now,
			UpdatedAt: now,
			Revision:  1,
		},
		Body: body,
	}

	if req.TagIDs.set {
		if !s.confirmTagExposure(w, r, u.ID, exposureOperationCreate, "", 0, doc, tagIDs, tagIDs) {
			return
		}
	}

	written, err := note.WriteAtomic(path, doc)
	if err != nil {
		slog.Error("write new note", "note", id, "user", u.ID, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	indexTags := tagIDs
	if !req.TagIDs.set {
		indexTags = nil
	}
	if err := s.indexNote(r.Context(), written, indexTags); err != nil {
		if req.TagIDs.set {
			// A tag-bearing create must not report success with no stored
			// links. The file was written; remove the fresh directory on a
			// best-effort basis so the failed create leaves nothing behind.
			if rmErr := os.RemoveAll(filepath.Dir(path)); rmErr != nil {
				slog.Error("remove new note after index failure", "note", id, "user", u.ID, "error", rmErr)
			}
			slog.Error("index new note with tags", "note", id, "user", u.ID, "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
		slog.Error("note index update failed; reindex rebuilds it",
			"note", id, "revision", written.Front.Revision, "error", err)
	}
	s.writeNoteMutationResponse(w, r, http.StatusCreated, written, tagIDs)
}

func (s *Server) listNotes(w http.ResponseWriter, r *http.Request, u auth.User) {
	limit, ok := parseListLimit(w, r)
	if !ok {
		return
	}
	query := r.URL.Query().Get("q")
	tagID := r.URL.Query().Get("tag")

	var (
		rows []store.Note
		err  error
	)
	if tagID != "" {
		rows, err = s.db.ListTaggedNotesPage(r.Context(), u.ID, query, tagID, limit, 0)
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "tag not found")
			return
		}
	} else {
		rows, err = s.db.ListNotes(r.Context(), u.ID, query, limit)
	}
	if err != nil {
		slog.Error("list notes", "user", u.ID, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	items := make([]noteListItem, 0, len(rows))
	for _, n := range rows {
		tagIDs := n.TagIDs
		if tagIDs == nil {
			tagIDs = []string{}
		}
		items = append(items, noteListItem{
			ID:         n.ID,
			Title:      n.Title,
			UpdatedAt:  n.UpdatedAt,
			Revision:   n.Revision,
			SizeBytes:  n.SizeBytes,
			HasMermaid: n.HasMermaid,
			TagIDs:     tagIDs,
		})
	}
	writeNoteJSON(w, http.StatusOK, noteListResponse{Items: items})
}

func (s *Server) getNote(w http.ResponseWriter, r *http.Request, u auth.User) {
	doc, _, ok := s.resolveNote(w, r, u)
	if !ok {
		return
	}
	if doc.Front.DeletedAt != nil {
		// A trashed note is gone for every route except restore; restore is the
		// only caller allowed to resolve it.
		writeError(w, http.StatusNotFound, "not_found", "note not found")
		return
	}
	s.writeNoteResponse(w, r, http.StatusOK, doc)
}

func (s *Server) updateNote(w http.ResponseWriter, r *http.Request, u auth.User) {
	// Decode before locking: the upload body is the slow part, so a stalled
	// client must not pin this note against every other writer.
	var req updateNoteRequest
	if !decodeNoteRequest(w, r, &req) {
		return
	}
	if req.TagIDs.set {
		unlockTags := s.lockTagWrites(u.ID)
		defer unlockTags()
	}
	unlock, ok := s.lockNoteRequest(w, r)
	if !ok {
		return
	}
	defer unlock()

	doc, path, ok := s.resolveNote(w, r, u)
	if !ok {
		return
	}
	if doc.Front.DeletedAt != nil {
		writeError(w, http.StatusNotFound, "not_found", "note not found")
		return
	}

	expected, force := updatePrecondition(r, req.Revision)
	if expected == nil && !force {
		writeError(w, http.StatusBadRequest, "revision_required", "update requires the current revision in the body")
		return
	}

	current := doc.Front.Revision
	stale := expected == nil || *expected != current
	if stale && !force {
		writeRevisionConflict(w, doc)
		return
	}

	title, err := requestedTitle(req.Title, doc.Front.Title)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_title", err.Error())
		return
	}
	body := doc.Body
	if req.Body != nil {
		body = *req.Body
	}
	if !checkNoteBody(w, body) {
		return
	}

	existingTagIDs, err := s.db.NoteTagIDs(r.Context(), u.ID, doc.Front.ID)
	if err != nil {
		slog.Error("resolve existing note tags", "note", doc.Front.ID, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	nextTagIDs := existingTagIDs
	if req.TagIDs.set {
		nextTagIDs, err = s.validateTagIDs(r.Context(), u.ID, req.TagIDs.ids)
		if err != nil {
			writeTagIDsError(w, err)
			return
		}
	}

	existingSet := make(map[string]struct{}, len(existingTagIDs))
	for _, tagID := range existingTagIDs {
		existingSet[tagID] = struct{}{}
	}
	addedTagIDs := make([]string, 0, len(nextTagIDs))
	for _, tagID := range nextTagIDs {
		if _, ok := existingSet[tagID]; !ok {
			addedTagIDs = append(addedTagIDs, tagID)
		}
	}

	now := time.Now().UTC()
	next := doc
	next.Front.Title = title
	next.Front.Revision = current + 1
	next.Front.UpdatedAt = now
	next.Body = body

	if req.TagIDs.set {
		if !s.confirmTagExposure(w, r, u.ID, exposureOperationUpdate, doc.Front.ID, current, next, nextTagIDs, addedTagIDs) {
			return
		}
	}

	if stale {
		// A forced overwrite replaces a revision the client does not hold.
		// Keep the version being replaced beside it as note.conflict-<unix>.md
		// before the atomic rename can destroy it.
		if _, err := note.BackupConflict(path, now); err != nil {
			slog.Error("back up conflicting note", "note", doc.Front.ID, "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
	}

	written, err := note.WriteAtomic(path, next)
	if err != nil {
		slog.Error("write note", "note", doc.Front.ID, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	indexTags := nextTagIDs
	if !req.TagIDs.set {
		indexTags = nil
	}
	if err := s.indexNote(r.Context(), written, indexTags); err != nil {
		if req.TagIDs.set {
			// Links rolled back with the failed transaction while the file
			// carries the new revision. Report the failure instead of a
			// success the database did not record; the client can refresh
			// and retry.
			slog.Error("index updated note with tags", "note", doc.Front.ID, "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
		slog.Error("note index update failed; reindex rebuilds it",
			"note", doc.Front.ID, "revision", written.Front.Revision, "error", err)
	}
	s.writeNoteMutationResponse(w, r, http.StatusOK, written, nextTagIDs)
}

func (s *Server) deleteNote(w http.ResponseWriter, r *http.Request, u auth.User) {
	unlock, ok := s.lockNoteRequest(w, r)
	if !ok {
		return
	}
	defer unlock()

	doc, path, ok := s.resolveNote(w, r, u)
	if !ok {
		return
	}
	if doc.Front.DeletedAt != nil {
		writeError(w, http.StatusNotFound, "not_found", "note not found")
		return
	}

	now := time.Now().UTC()
	// Bump the revision on delete: an editor still holding the live revision
	// must get a 412 instead of resurrecting the note with a stale save.
	next := doc
	next.Front.Revision = doc.Front.Revision + 1
	next.Front.UpdatedAt = now
	deleted := now
	next.Front.DeletedAt = &deleted

	written, err := note.WriteAtomic(path, next)
	if err != nil {
		slog.Error("delete note", "note", doc.Front.ID, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if err := s.indexNote(r.Context(), written, nil); err != nil {
		slog.Error("note index update failed; reindex rebuilds it",
			"note", doc.Front.ID, "revision", written.Front.Revision, "error", err)
	}

	// The front matter is now self-describing (it carries deletedAt), so the
	// whole directory can move. The move is last on purpose: if it fails the
	// note stays deleted in place, where the index and reindex both still see
	// it as deleted, instead of becoming a half-moved directory.
	trashDir, err := trashDirPath(s.cfg.DataDir, u.ID, doc.Front.ID)
	if err != nil {
		slog.Error("build trash path", "note", doc.Front.ID, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if err := moveNoteDir(filepath.Dir(path), trashDir); err != nil {
		slog.Error("trash move failed; note remains deleted in place", "note", doc.Front.ID, "user", u.ID, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleRestore serves POST /api/notes/{id}/restore. A deleted note normally
// lives under data/trash, so this route cannot use resolveNote: it locates the
// directory in either place, moves it back when needed, and only then clears
// deletedAt.
func (s *Server) handleRestore(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.UserFrom(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if !requireMethods(w, r, http.MethodPost) {
		return
	}
	unlockTags := s.lockTagWrites(u.ID)
	defer unlockTags()
	unlock, ok := s.lockNoteRequest(w, r)
	if !ok {
		return
	}
	defer unlock()

	id, ok := noteLockKey(r)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "note not found")
		return
	}
	if s.db == nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	row, rowErr := s.db.NoteByID(r.Context(), id)
	switch {
	case rowErr == nil && row.UserID != u.ID:
		writeError(w, http.StatusNotFound, "not_found", "note not found")
		return
	case rowErr != nil && !errors.Is(rowErr, store.ErrNotFound):
		slog.Error("resolve restore", "note", id, "error", rowErr)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}

	liveDir, err := note.NoteDir(s.cfg.DataDir, u.ID, id)
	if err != nil {
		slog.Error("build note path", "note", id, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	trashDir, err := trashDirPath(s.cfg.DataDir, u.ID, id)
	if err != nil {
		slog.Error("build trash path", "note", id, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	liveHas, err := pathExists(liveDir)
	if err != nil {
		slog.Error("stat note directory", "note", id, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	trashHas, err := pathExists(trashDir)
	if err != nil {
		slog.Error("stat trash directory", "note", id, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	orphan := false
	if liveHas {
		// A render that raced a delete can leave the live directory behind with
		// only index.html in it. note.md is the truth, so a directory without it
		// is an orphan: keeping it would make this restore a permanent 409 that
		// no refresh can fix. Remove the artifact and fall back to the trashed
		// copy — but only when the directory holds nothing else. A directory with
		// assets/ and no note.md (a manual rm, a half-finished copy) is
		// inconsistent in a way only a human can resolve: deleting it would
		// destroy the only copy of those images, so refuse and say so.
		if _, err := os.Stat(filepath.Join(liveDir, noteFileName)); errors.Is(err, fs.ErrNotExist) {
			entries, err := os.ReadDir(liveDir)
			if err != nil {
				slog.Error("read orphan note directory", "note", id, "error", err)
				writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
				return
			}
			removable := true
			for _, entry := range entries {
				if entry.Name() != artifactFileName {
					removable = false
					break
				}
			}
			if !removable {
				slog.Warn("restore refused: live directory has files but no note.md", "note", id)
				writeError(w, http.StatusConflict, "restore_conflict",
					"note directory exists without note.md; move it aside before restoring")
				return
			}
			orphan = true
		} else if err != nil {
			slog.Error("stat note.md while restoring", "note", id, "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
	}
	if liveHas && !orphan && trashHas {
		// Never merge or guess: a live directory and a trashed copy of the same
		// note is a state only a human should resolve.
		writeError(w, http.StatusConflict, "restore_conflict", "note directory already exists")
		return
	}
	if (!liveHas && !trashHas) || (orphan && !trashHas) {
		// The content is gone; clearing the flag would only create a row that
		// points at a missing file.
		writeError(w, http.StatusNotFound, "not_found", "note not found")
		return
	}

	sourceDir := liveDir
	if !liveHas || orphan {
		sourceDir = trashDir
	}
	doc, err := note.Read(filepath.Join(sourceDir, noteFileName))
	if errors.Is(err, fs.ErrNotExist) {
		writeError(w, http.StatusNotFound, "not_found", "note not found")
		return
	}
	if err != nil {
		slog.Error("read note for restore", "note", id, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if doc.Front.ID != id {
		slog.Error("note file does not match its path", "note", id, "front_id", doc.Front.ID)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if doc.Front.Owner != u.ID {
		writeError(w, http.StatusNotFound, "not_found", "note not found")
		return
	}

	// The file is the truth about deletion, but a crash can leave the index and
	// the front matter disagreeing. Either saying "deleted" makes this a
	// restore; only a note that both consider live is a 409.
	deleted := doc.Front.DeletedAt != nil
	if !deleted && rowErr == nil && row.DeletedAt != nil {
		deleted = true
	}
	if !deleted {
		writeError(w, http.StatusConflict, "not_deleted", "note is not deleted")
		return
	}

	now := time.Now().UTC()
	// Restore bumps the revision too, so a client that cached the trashed note's
	// revision cannot keep saving against it after it comes back.
	next := doc
	next.Front.Revision = doc.Front.Revision + 1
	next.Front.UpdatedAt = now
	next.Front.DeletedAt = nil

	// A restored note with saved tags that have live collection links becomes
	// publicly readable again. Confirm before moving the trash directory, so a
	// rejected restore leaves the note in place.
	restoreTagIDs := []string{}
	if rowErr == nil && len(row.TagIDs) > 0 {
		restoreTagIDs = row.TagIDs
	}
	if !s.confirmTagExposure(w, r, u.ID, exposureOperationRestore, id, doc.Front.Revision, next, restoreTagIDs, restoreTagIDs) {
		return
	}

	if orphan {
		slog.Warn("removing orphan render artifact without note.md", "note", id)
		if err := os.Remove(filepath.Join(liveDir, artifactFileName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			slog.Error("remove orphan artifact", "note", id, "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
		if err := os.Remove(liveDir); err != nil && !errors.Is(err, fs.ErrNotExist) {
			slog.Error("remove orphan note directory", "note", id, "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
	}

	if sourceDir == trashDir {
		if err := moveNoteDir(trashDir, liveDir); err != nil {
			slog.Error("restore move failed; note remains in trash", "note", id, "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
	}

	written, err := note.WriteAtomic(filepath.Join(liveDir, noteFileName), next)
	if err != nil {
		slog.Error("restore note", "note", doc.Front.ID, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if err := s.indexNote(r.Context(), written, nil); err != nil {
		slog.Error("note index update failed; reindex rebuilds it",
			"note", doc.Front.ID, "revision", written.Front.Revision, "error", err)
	}
	s.writeNoteMutationResponse(w, r, http.StatusCreated, written, restoreTagIDs)
}

// handleFork serves POST /api/notes/{id}/fork. It deliberately takes no revision
// precondition: the point of a fork is that a client holding stale content can
// still save its own copy. The new note is owned by the caller, copies the body
// and the assets directory, and starts at revision 1 with a fresh ULID.
func (s *Server) handleFork(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.UserFrom(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if !requireMethods(w, r, http.MethodPost) {
		return
	}
	unlock, ok := s.lockNoteRequest(w, r)
	if !ok {
		return
	}
	defer unlock()

	doc, path, ok := s.resolveNote(w, r, u)
	if !ok {
		return
	}
	if doc.Front.DeletedAt != nil {
		writeError(w, http.StatusNotFound, "not_found", "note not found")
		return
	}

	newID := note.NewID()
	dstPath, ok := s.notePath(w, u.ID, newID)
	if !ok {
		return
	}
	dstDir := filepath.Dir(dstPath)

	if err := copyNoteAssets(filepath.Dir(path), dstDir); err != nil {
		slog.Error("fork note assets", "note", doc.Front.ID, "fork", newID, "error", err)
		_ = os.RemoveAll(dstDir)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}

	now := time.Now().UTC()
	fork := note.Doc{
		Front: note.Front{
			ID:        newID,
			Title:     forkTitle(doc.Front.Title),
			Owner:     u.ID,
			CreatedAt: now,
			UpdatedAt: now,
			Revision:  1,
		},
		Body: doc.Body,
	}

	written, err := note.WriteAtomic(dstPath, fork)
	if err != nil {
		slog.Error("write forked note", "note", doc.Front.ID, "fork", newID, "error", err)
		_ = os.RemoveAll(dstDir)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	if err := s.indexNote(r.Context(), written, nil); err != nil {
		slog.Error("note index update failed; reindex rebuilds it",
			"note", newID, "revision", written.Front.Revision, "error", err)
	}
	s.writeNoteMutationResponse(w, r, http.StatusCreated, written, nil)
}

// noteLockKey returns the canonical ULID in the request path, if any. The lock
// map is keyed by this, never by the raw path segment: a client must not be
// able to mint lock entries with arbitrary or arbitrarily long ids, and the
// canonical spelling is the only one that resolves.
func noteLockKey(r *http.Request) (string, bool) {
	id := r.PathValue("id")
	if !note.ValidULID(id) || id != strings.ToUpper(id) {
		return "", false
	}
	return id, true
}

// lockNoteRequest takes the write lock for the note in the path. An unusable id
// gets the same 404 resolveNote emits, so the lock map never sees it.
func (s *Server) lockNoteRequest(w http.ResponseWriter, r *http.Request) (func(), bool) {
	id, ok := noteLockKey(r)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "note not found")
		return nil, false
	}
	return s.lockNote(id), true
}

// resolveNote maps the {id} path segment to a document the caller may act on.
//
// The id is validated before it is used to build a path. Ownership is checked
// against the index row when there is one, and against the front matter when
// the row is missing (a lost index must not hide content); either mismatch is
// a 404, never a 403, so the API does not confirm that someone else's note
// exists. The returned document comes from disk, so its revision is the truth.
func (s *Server) resolveNote(w http.ResponseWriter, r *http.Request, u auth.User) (note.Doc, string, bool) {
	return s.resolveNoteByID(w, r, u.ID, r.PathValue("id"))
}

// resolveNoteByID is resolveNote with the owner and id passed explicitly, so a
// share link (whose URL carries a token, not a note id) can resolve the note
// behind it. Everything else -- validation, ownership, front-matter checks --
// is identical: a share link never gets a looser reading of the tree than its
// owner does.
func (s *Server) resolveNoteByID(w http.ResponseWriter, r *http.Request, ownerID, id string) (note.Doc, string, bool) {
	if !note.ValidULID(id) {
		writeError(w, http.StatusNotFound, "not_found", "note not found")
		return note.Doc{}, "", false
	}
	if id != strings.ToUpper(id) {
		// ULIDs are canonical uppercase Crockford base32. A lowercase id is not
		// an alias: on a case-insensitive filesystem it would reach the same
		// directory yet fail the front-matter identity check, so reject it here
		// before any store or filesystem lookup.
		writeError(w, http.StatusNotFound, "not_found", "note not found")
		return note.Doc{}, "", false
	}
	if s.db == nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return note.Doc{}, "", false
	}

	row, err := s.db.NoteByID(r.Context(), id)
	switch {
	case err == nil && row.UserID != ownerID:
		writeError(w, http.StatusNotFound, "not_found", "note not found")
		return note.Doc{}, "", false
	case err != nil && !errors.Is(err, store.ErrNotFound):
		slog.Error("resolve note", "note", id, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return note.Doc{}, "", false
	}

	path, ok := s.notePath(w, ownerID, id)
	if !ok {
		return note.Doc{}, "", false
	}
	doc, err := note.Read(path)
	if errors.Is(err, fs.ErrNotExist) {
		writeError(w, http.StatusNotFound, "not_found", "note not found")
		return note.Doc{}, "", false
	}
	if err != nil {
		slog.Error("read note", "note", id, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return note.Doc{}, "", false
	}
	if doc.Front.ID != id {
		slog.Error("note file does not match its path", "note", id, "front_id", doc.Front.ID)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return note.Doc{}, "", false
	}
	if doc.Front.Owner != ownerID {
		writeError(w, http.StatusNotFound, "not_found", "note not found")
		return note.Doc{}, "", false
	}
	return doc, path, true
}

// notePath returns <dataDir>/notes/<userID>/<id>/note.md.
func (s *Server) notePath(w http.ResponseWriter, ownerID, id string) (string, bool) {
	dir, err := note.NoteDir(s.cfg.DataDir, ownerID, id)
	if err != nil {
		slog.Error("build note path", "note", id, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return "", false
	}
	return filepath.Join(dir, noteFileName), true
}

// indexNote upserts the row derived from doc. tagIDs == nil calls UpsertNote,
// which leaves note_tags untouched; a non-nil slice (including an empty one)
// replaces the link set atomically with the row. The returned error is left to
// the caller: a tag-bearing write must surface it, best-effort callers log it.
func (s *Server) indexNote(ctx context.Context, doc note.Doc, tagIDs []string) error {
	if s.db == nil {
		return nil
	}
	// Do not let a client disconnect cancel the index write after the file has
	// already been committed; otherwise a dropped request leaves a fine file
	// and a missing row for no reason.
	ctx = context.WithoutCancel(ctx)
	n := store.Note{
		ID:        doc.Front.ID,
		UserID:    doc.Front.Owner,
		Title:     doc.Front.Title,
		CreatedAt: doc.Front.CreatedAt,
		UpdatedAt: doc.Front.UpdatedAt,
		Revision:  doc.Front.Revision,
		// body_text is visible text, not markdown: search results must match
		// what the reader sees, and reindex derives the same text from the file.
		BodyText:   mdtext.Plain(doc.Body),
		DeletedAt:  doc.Front.DeletedAt,
		SizeBytes:  int64(len(doc.Body)),
		HasMermaid: mdtext.HasMermaid(doc.Body),
	}
	var err error
	if tagIDs == nil {
		err = s.db.UpsertNote(ctx, n)
	} else {
		err = s.db.UpsertNoteWithTags(ctx, n, tagIDs)
	}
	if err != nil {
		return err
	}
	if s.queue != nil && doc.Front.DeletedAt == nil {
		// Wake the worker now instead of waiting for its next poll. The database
		// is the queue, so a dropped wakeup loses nothing.
		s.queue.Enqueue(render.Job{NoteID: doc.Front.ID, UserID: doc.Front.Owner, Revision: doc.Front.Revision})
	}
	return nil
}

// decodeNoteRequest decodes exactly one JSON object into dst. An oversized
// request body is a 413; anything else that is not one JSON object is a 400.
func decodeNoteRequest(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, notesRequestLimit)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "body_too_large", "note body exceeds 2 MiB")
			return false
		}
		if errors.Is(err, errInvalidTagIDs) {
			writeError(w, http.StatusBadRequest, "invalid_tag_ids", err.Error())
			return false
		}
		writeError(w, http.StatusBadRequest, "invalid_json", "request body must be a JSON object")
		return false
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_json", "request body must be a single JSON object")
		return false
	}
	return true
}

// requestedTitle validates a client-supplied title. nil means "keep what is
// there" (current); a title is trimmed and must be 1..200 runes. Titles are
// labels only: they are never slugified and never appear in a path.
func requestedTitle(raw *string, current string) (string, error) {
	if raw == nil {
		return current, nil
	}
	title := strings.TrimSpace(*raw)
	if title == "" {
		return "", errors.New("title must not be empty")
	}
	if utf8.RuneCountInString(title) > maxNoteTitleRunes {
		return "", fmt.Errorf("title must be at most %d characters", maxNoteTitleRunes)
	}
	return title, nil
}

// checkNoteBody enforces the 2 MiB body cap and writes the 413 envelope.
func checkNoteBody(w http.ResponseWriter, body string) bool {
	if len(body) <= note.MaxBodyBytes {
		return true
	}
	writeError(w, http.StatusRequestEntityTooLarge, "body_too_large", "note body exceeds 2 MiB")
	return false
}

// updatePrecondition reads the two revision channels: the JSON body's
// "revision" (the primary contract) and the If-Match header (compatibility;
// quoted ETag or bare number, "*" meaning force). ?force=1 is the explicit
// overwrite switch. A force without an expected revision always backs up.
func updatePrecondition(r *http.Request, revision *int) (expected *int, force bool) {
	if revision != nil {
		v := *revision
		expected = &v
	}
	if im := strings.TrimSpace(r.Header.Get("If-Match")); im != "" {
		im = strings.Trim(im, "\"")
		if im == "*" {
			force = true
		} else if expected == nil {
			if n, err := strconv.Atoi(im); err == nil {
				expected = &n
			}
		}
	}
	switch strings.ToLower(strings.TrimSpace(r.URL.Query().Get("force"))) {
	case "1", "true", "yes", "on":
		force = true
	}
	return expected, force
}

// writeRevisionConflict emits the 412 body the editor expects: the current
// revision and title travel with it, so showing the conflict banner needs no
// second request.
func writeRevisionConflict(w http.ResponseWriter, doc note.Doc) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusPreconditionFailed)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error":           "revision conflict",
		"currentRevision": doc.Front.Revision,
		"title":           doc.Front.Title,
	})
}

// parseListLimit reads ?limit=, defaulting to 50 and capping at 200. A
// non-positive or non-numeric limit is a client error, not a silent fallback.
func parseListLimit(w http.ResponseWriter, r *http.Request) (int, bool) {
	raw := strings.TrimSpace(r.URL.Query().Get("limit"))
	if raw == "" {
		return notesDefaultLimit, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		writeError(w, http.StatusBadRequest, "invalid_limit", "limit must be a positive integer")
		return 0, false
	}
	if n > notesMaxLimit {
		n = notesMaxLimit
	}
	return n, true
}

// forkTitle appends the copy suffix, truncating the base so the result still
// fits the 200-rune title limit.
func forkTitle(title string) string {
	title = strings.TrimSpace(title)
	if title == "" {
		title = untitledNote
	}
	runes := []rune(title)
	if max := maxNoteTitleRunes - utf8.RuneCountInString(forkTitleSuffix); len(runes) > max {
		runes = runes[:max]
	}
	return string(runes) + forkTitleSuffix
}

// copyNoteAssets copies <srcDir>/assets into <dstDir>/assets. A source without
// an assets directory is normal and not an error; anything that is not a
// regular file is refused rather than followed, so a fork cannot copy through a
// symlink to somewhere else.
func copyNoteAssets(srcDir, dstDir string) error {
	src := filepath.Join(srcDir, noteAssetsDir)
	info, err := os.Stat(src)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat assets: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("assets path %s is not a directory", src)
	}

	dst := filepath.Join(dstDir, noteAssetsDir)
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("asset %s is not a regular file", p)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o600)
	})
}

func newNotePayload(doc note.Doc, tagIDs, sharedTagIDs []string) notePayload {
	if tagIDs == nil {
		tagIDs = []string{}
	}
	if sharedTagIDs == nil {
		sharedTagIDs = []string{}
	}
	return notePayload{
		ID:           doc.Front.ID,
		Title:        doc.Front.Title,
		Body:         doc.Body,
		Revision:     doc.Front.Revision,
		CreatedAt:    doc.Front.CreatedAt,
		UpdatedAt:    doc.Front.UpdatedAt,
		DeletedAt:    doc.Front.DeletedAt,
		SizeBytes:    int64(len(doc.Body)),
		HasMermaid:   mdtext.HasMermaid(doc.Body),
		TagIDs:       tagIDs,
		SharedTagIDs: sharedTagIDs,
	}
}

// writeNoteResponse reads the note's tag IDs from note_tags before writing its
// JSON payload.
func (s *Server) writeNoteResponse(w http.ResponseWriter, r *http.Request, status int, doc note.Doc) {
	if s.db == nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	tagIDs, err := s.db.NoteTagIDs(r.Context(), doc.Front.Owner, doc.Front.ID)
	if err != nil {
		slog.Error("resolve note tags", "note", doc.Front.ID, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	sharedTagIDs, err := s.sharedTagIDs(r.Context(), doc.Front.Owner, tagIDs, time.Now().UTC())
	if err != nil {
		slog.Error("resolve shared note tags", "note", doc.Front.ID, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	writeNoteJSON(w, status, newNotePayload(doc, tagIDs, sharedTagIDs))
}

// writeNoteMutationResponse writes the response after a note file has already
// been committed atomically by create, update, restore, or fork. Tag IDs and
// shared IDs are informational: a lookup failure must not turn a committed
// mutation into a misleading 500. Tag IDs fall back to the tags the caller
// committed; shared IDs fall back to an empty slice.
func (s *Server) writeNoteMutationResponse(w http.ResponseWriter, r *http.Request, status int, doc note.Doc, knownTagIDs []string) {
	// The caller knows the tags it just committed, so a post-write lookup
	// failure must not erase them from the response.
	tagIDs := append([]string{}, knownTagIDs...)
	sharedTagIDs := []string{}
	if s.db != nil {
		resolvedTagIDs, err := noteTagIDsAfterWrite(r.Context(), s.db, doc.Front.Owner, doc.Front.ID)
		if err != nil {
			slog.Error("resolve note tags after write", "note", doc.Front.ID, "error", err)
		} else {
			tagIDs = resolvedTagIDs
		}
		resolvedSharedTagIDs, err := s.sharedTagIDs(r.Context(), doc.Front.Owner, tagIDs, time.Now().UTC())
		if err != nil {
			slog.Error("resolve shared note tags after write", "note", doc.Front.ID, "error", err)
		} else {
			sharedTagIDs = resolvedSharedTagIDs
		}
	}
	writeNoteJSON(w, status, newNotePayload(doc, tagIDs, sharedTagIDs))
}

// noteTagIDsAfterWrite is a test seam for the post-write tag lookup.
var noteTagIDsAfterWrite = func(ctx context.Context, db *store.DB, userID, noteID string) ([]string, error) {
	return db.NoteTagIDs(ctx, userID, noteID)
}

// sharedTagIDs returns the live tags among tagIDs that currently have at least
// one unrevoked, unexpired collection link. It is used for note detail
// responses so clients can show which tags are public right now.
func (s *Server) sharedTagIDs(ctx context.Context, userID string, tagIDs []string, now time.Time) ([]string, error) {
	shared := make([]string, 0, len(tagIDs))
	for _, tagID := range tagIDs {
		shares, err := s.db.ListTagShares(ctx, userID, tagID, now)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if len(shares) > 0 {
			shared = append(shared, tagID)
		}
	}
	return shared, nil
}

// writeNoteJSON writes a note response. Note payloads are per-user content and
// are never cacheable by a shared cache.
func writeNoteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
