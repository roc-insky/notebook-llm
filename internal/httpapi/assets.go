package httpapi

// Asset upload and trash routes.
//
// The note directory is the unit of deletion: DELETE first writes the new
// front matter (so the file describes itself as deleted) and only then moves
// the whole directory under data/trash. Keeping the move last means a crash or
// a failed rename leaves a note that is deleted but still in place — visible to
// the index as deleted, invisible to every normal route, and impossible for a
// reindex to resurrect — instead of a half-moved note.
//
// Uploads are content addressed: <sha256[:16]>-<slug><ext>. Two uploads of the
// same bytes under the same name produce the same path, and an upload never
// replaces a different file that happens to carry that name.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"notebook/internal/auth"
	"notebook/internal/note"
	"notebook/internal/upload"
)

const (
	// assetRequestSlack is how much multipart framing may surround the file.
	// The file itself is still capped at exactly the policy's limit.
	assetRequestSlack = 1 << 20
	// assetMemoryLimit is how much of the form ParseMultipartForm keeps in
	// memory; the rest spills to its own temp files, which RemoveAll deletes.
	assetMemoryLimit = 1 << 20
	// assetFormField is the only accepted file field.
	assetFormField = "file"
	// assetSniffLen is what http.DetectContentType looks at. The client's
	// Content-Type and the file extension are never consulted.
	assetSniffLen = 512
	// assetSlugMax bounds the human-readable part of a stored name.
	assetSlugMax = 40
	// assetFileMode is how an uploaded file lands under assets/.
	assetFileMode = 0o600
	// assetDirMode is the mode of the assets directory itself.
	assetDirMode = 0o700
)

// assetExts maps the four sniffed image types to the extension they are stored
// under. These types are always accepted, independent of the configured
// extension list. Every other upload is admitted by its extension against the
// policy; the sniffed type only labels the response and never decides access
// for non-images.
var assetExts = map[string]string{
	"image/png":  ".png",
	"image/jpeg": ".jpg",
	"image/webp": ".webp",
	"image/gif":  ".gif",
}

// assetPayload is the upload response. markdown is ready to paste into a note
// (an image embed for images, the attachment link otherwise); linkMarkdown is
// always the attachment link; url is where the rendered page will find it.
type assetPayload struct {
	Name         string `json:"name"`
	Filename     string `json:"filename"`
	Markdown     string `json:"markdown"`
	LinkMarkdown string `json:"linkMarkdown"`
	URL          string `json:"url"`
	SizeBytes    int64  `json:"sizeBytes"`
	Type         string `json:"type"`
}

// trashItem is one row of GET /api/trash.
type trashItem struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	DeletedAt time.Time `json:"deletedAt"`
	Revision  int       `json:"revision"`
}

type trashListResponse struct {
	Items []trashItem `json:"items"`
}

// handleNoteAssets serves POST /api/notes/{id}/assets.
func (s *Server) handleNoteAssets(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.UserFrom(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	if _, ok := noteLockKey(r); !ok {
		writeError(w, http.StatusNotFound, "not_found", "note not found")
		return
	}
	// Refuse a note the caller cannot write before reading the body, so a
	// non-owner cannot make the server buffer a large upload. The check runs
	// again under the lock below, where it is authoritative.
	if _, _, ok := s.resolveNote(w, r, u); !ok {
		return
	}

	policy := s.uploadPolicy(r.Context())
	received, cleanup, ok := s.receiveAsset(w, r, policy)
	// cleanup is meaningful even on failure: a rejected upload can already
	// have spilled multipart temp files, and RemoveAll must delete them.
	defer cleanup()
	if !ok {
		return
	}

	// Streaming is done; only now take the note lock. An upload therefore
	// serializes against delete/restore but never pins the note while a slow
	// client is still sending.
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

	s.storeAsset(w, doc, path, received)
}

// receivedAsset is one uploaded file already spooled to a private temp file.
// The note lock is not held while it is produced.
type receivedAsset struct {
	tmpPath   string
	filename  string
	ext       string
	mediaType string
	isImage   bool
}

// tooLargeBody is the user-facing size message. Sizes are always stated in MB
// (1 MB = 1 MiB).
func tooLargeBody(policy upload.Policy) string {
	return fmt.Sprintf("asset exceeds %d MB", policy.MaxMB())
}

// receiveAsset parses the multipart request, sniffs the file and copies it to a
// temp file outside the note tree. The returned cleanup always runs, including
// after a rejection, so multipart temp files never linger.
func (s *Server) receiveAsset(w http.ResponseWriter, r *http.Request, policy upload.Policy) (receivedAsset, func(), bool) {
	noop := func() {}
	r.Body = http.MaxBytesReader(w, r.Body, policy.MaxBytes+assetRequestSlack)
	if err := r.ParseMultipartForm(assetMemoryLimit); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "asset_too_large", tooLargeBody(policy))
			return receivedAsset{}, noop, false
		}
		writeError(w, http.StatusBadRequest, "invalid_multipart", "request must be multipart/form-data with one file")
		return receivedAsset{}, noop, false
	}
	cleanupForm := func() { _ = r.MultipartForm.RemoveAll() }

	files := r.MultipartForm.File[assetFormField]
	if len(files) != 1 {
		// One file per request keeps the response unambiguous: the client asked
		// for exactly one markdown snippet and one url.
		writeError(w, http.StatusBadRequest, "invalid_file_field", "exactly one file is required in the file field")
		return receivedAsset{}, cleanupForm, false
	}
	fh := files[0]
	if fh.Size > policy.MaxBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "asset_too_large", tooLargeBody(policy))
		return receivedAsset{}, cleanupForm, false
	}

	f, err := fh.Open()
	if err != nil {
		slog.Error("open uploaded file", "filename", fh.Filename, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return receivedAsset{}, cleanupForm, false
	}
	defer f.Close()

	head := make([]byte, assetSniffLen)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		slog.Error("read uploaded file", "filename", fh.Filename, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return receivedAsset{}, cleanupForm, false
	}
	head = head[:n]
	if n == 0 {
		writeError(w, http.StatusBadRequest, "empty_file", "file is empty")
		return receivedAsset{}, cleanupForm, false
	}
	mediaType := http.DetectContentType(head)
	ext, isImage := assetExts[mediaType]
	if !isImage {
		// Images are admitted by their sniffed bytes; everything else is
		// admitted by its extension against the live policy, never by the
		// client's Content-Type. The sniffed type is still what the response
		// reports.
		extName := upload.FileExt(fh.Filename)
		if extName == "" || !policy.Allows(extName) {
			writeError(w, http.StatusUnsupportedMediaType, "unsupported_file_type", "file type is not allowed")
			return receivedAsset{}, cleanupForm, false
		}
		ext = "." + extName
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		slog.Error("rewind uploaded file", "filename", fh.Filename, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return receivedAsset{}, cleanupForm, false
	}

	tmp, err := os.CreateTemp("", "notebook-asset-*")
	if err != nil {
		slog.Error("create upload temp file", "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return receivedAsset{}, cleanupForm, false
	}
	tmpPath := tmp.Name()
	removeTemp := func() { _ = os.Remove(tmpPath) }

	// LimitReader is the real cap: the multipart framing (and FileHeader.Size,
	// which the parser owns) must not decide how much a client can store.
	written, copyErr := io.Copy(tmp, io.LimitReader(f, policy.MaxBytes+1))
	if closeErr := tmp.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		removeTemp()
		slog.Error("spool uploaded file", "filename", fh.Filename, "error", copyErr)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return receivedAsset{}, cleanupForm, false
	}
	if written > policy.MaxBytes {
		removeTemp()
		writeError(w, http.StatusRequestEntityTooLarge, "asset_too_large", tooLargeBody(policy))
		return receivedAsset{}, cleanupForm, false
	}

	cleanup := func() {
		removeTemp()
		cleanupForm()
	}
	return receivedAsset{
		tmpPath:   tmpPath,
		filename:  upload.BaseName(fh.Filename),
		ext:       ext,
		mediaType: mediaType,
		isImage:   isImage,
	}, cleanup, true
}

// storeAsset moves a received upload into <note>/assets under its content
// address. The caller holds the note lock and has already resolved a live note.
func (s *Server) storeAsset(w http.ResponseWriter, doc note.Doc, notePath string, up receivedAsset) {
	data, err := os.ReadFile(up.tmpPath)
	if err != nil {
		slog.Error("read spooled upload", "note", doc.Front.ID, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	name := assetName(data, up.filename, up.ext)

	dir := filepath.Join(filepath.Dir(notePath), noteAssetsDir)
	if !ensureAssetsDir(w, doc.Front.ID, dir) {
		return
	}
	dest := filepath.Join(dir, name)

	existing, err := os.Lstat(dest)
	switch {
	case err == nil:
		// Same content under the same name is a successful re-upload. A
		// different file there is never replaced silently: the name is a
		// content address, so this means a collision or a hand-placed file.
		if !existing.Mode().IsRegular() {
			slog.Error("asset path is not a regular file", "note", doc.Front.ID, "asset", name, "mode", existing.Mode())
			writeError(w, http.StatusConflict, "asset_conflict", "an asset with this name already exists")
			return
		}
		current, err := os.ReadFile(dest)
		if err != nil {
			slog.Error("read existing asset", "note", doc.Front.ID, "asset", name, "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
		if !bytes.Equal(current, data) {
			slog.Error("asset name collision", "note", doc.Front.ID, "asset", name)
			writeError(w, http.StatusConflict, "asset_conflict", "an asset with this name already exists")
			return
		}
	case errors.Is(err, fs.ErrNotExist):
		if err := note.WriteFileAtomic(dest, data, assetFileMode); err != nil {
			slog.Error("write asset", "note", doc.Front.ID, "asset", name, "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
			return
		}
	default:
		slog.Error("stat asset destination", "note", doc.Front.ID, "asset", name, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}

	link := upload.LinkMarkdown(up.filename, name)
	markdown := link
	if up.isImage {
		markdown = "![](assets/" + name + ")"
	}
	writeNoteJSON(w, http.StatusOK, assetPayload{
		Name:         name,
		Filename:     up.filename,
		Markdown:     markdown,
		LinkMarkdown: link,
		URL:          "/n/" + doc.Front.ID + "/assets/" + name,
		SizeBytes:    int64(len(data)),
		Type:         up.mediaType,
	})
}

// ensureAssetsDir creates assets/ with the note-tree mode and refuses to use a
// symlink or a non-directory in its place. The 404 matches newAssetFS: a
// tampered assets path is treated as if the note had none, and nothing is
// written through it.
func ensureAssetsDir(w http.ResponseWriter, noteID, dir string) bool {
	if err := os.MkdirAll(dir, assetDirMode); err != nil {
		// A symlink to a directory makes MkdirAll succeed; anything that blocks
		// creation (a regular file in the way, a broken link) lands here.
		if info, lerr := os.Lstat(dir); lerr == nil && (info.Mode()&fs.ModeSymlink != 0 || !info.IsDir()) {
			slog.Warn("assets path is not a real directory", "note", noteID, "path", dir, "mode", info.Mode())
			writeError(w, http.StatusNotFound, "not_found", "note not found")
			return false
		}
		slog.Error("create assets directory", "note", noteID, "path", dir, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return false
	}
	info, err := os.Lstat(dir)
	if err != nil {
		slog.Error("stat assets directory", "note", noteID, "path", dir, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return false
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		slog.Warn("assets path is not a real directory", "note", noteID, "path", dir, "mode", info.Mode())
		writeError(w, http.StatusNotFound, "not_found", "note not found")
		return false
	}
	return true
}

// assetName is the stored name: content hash, sanitized original stem, and the
// extension of the sniffed type. Never the client's name and never its type.
func assetName(data []byte, original, ext string) string {
	sum := sha256.Sum256(data)
	prefix := hex.EncodeToString(sum[:])[:16]
	slug := assetSlug(original)
	if slug == "" {
		return prefix + ext
	}
	return prefix + "-" + slug + ext
}

// assetSlug reduces the original file name to an inert path segment: the base
// name without its extension, lowercased, everything outside [a-z0-9-] folded
// to a single dash, and the result truncated. It may be empty.
func assetSlug(name string) string {
	// filepath.Base only understands the host separator; folding backslashes
	// first makes a Windows-style name safe on Unix too.
	name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	name = strings.TrimSuffix(name, filepath.Ext(name))

	var b strings.Builder
	lastDash := true // suppress a leading dash
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
		if b.Len() >= assetSlugMax {
			break
		}
	}
	return strings.TrimRight(b.String(), "-")
}

// handleTrash serves GET /api/trash: the caller's deleted notes, newest first.
func (s *Server) handleTrash(w http.ResponseWriter, r *http.Request) {
	u, ok := auth.UserFrom(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if !requireMethods(w, r, http.MethodGet) {
		return
	}
	if s.db == nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	rows, err := s.db.ListDeletedNotes(r.Context(), u.ID)
	if err != nil {
		slog.Error("list trash", "user", u.ID, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
		return
	}
	items := make([]trashItem, 0, len(rows))
	for _, n := range rows {
		if n.DeletedAt == nil {
			continue
		}
		items = append(items, trashItem{
			ID:        n.ID,
			Title:     n.Title,
			DeletedAt: *n.DeletedAt,
			Revision:  n.Revision,
		})
	}
	writeNoteJSON(w, http.StatusOK, trashListResponse{Items: items})
}

// trashDirPath returns <dataDir>/trash/<userID>/<id>. It validates both
// segments itself: the trash root is a filesystem destination, so it must not
// rely on the caller having validated anything.
func trashDirPath(dataDir, userID, id string) (string, error) {
	if dataDir == "" {
		return "", errors.New("trash: empty data dir")
	}
	if !note.ValidULID(id) {
		return "", fmt.Errorf("trash: invalid note id %q", id)
	}
	if !validPathSegment(userID) {
		return "", fmt.Errorf("trash: invalid user id %q", userID)
	}
	root := filepath.Join(dataDir, "trash")
	p := filepath.Join(root, userID, id)
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return "", fmt.Errorf("trash: resolve %q: %w", p, err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("trash: path %q escapes %q", p, root)
	}
	return p, nil
}

// validPathSegment accepts a single non-empty path segment.
func validPathSegment(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	return !strings.ContainsAny(s, "/\\") && !strings.ContainsRune(s, 0)
}

// moveNoteDir moves src to dst, which must not exist. os.Rename is the normal
// path (same filesystem); EXDEV falls back to copy-then-remove so a data
// directory on another volume still works.
func moveNoteDir(src, dst string) error {
	if _, err := os.Lstat(dst); err == nil {
		return fmt.Errorf("trash: destination %s already exists", dst)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("trash: stat destination %s: %w", dst, err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return fmt.Errorf("trash: create %s: %w", filepath.Dir(dst), err)
	}

	err := os.Rename(src, dst)
	if err == nil {
		return nil
	}
	if !errors.Is(err, syscall.EXDEV) {
		return fmt.Errorf("trash: rename %s: %w", src, err)
	}

	// Cross-device: copy every regular file, then remove the source. A partial
	// copy is removed so the destination either exists complete or not at all.
	if err := copyDir(src, dst); err != nil {
		_ = os.RemoveAll(dst)
		return fmt.Errorf("trash: copy %s: %w", src, err)
	}
	if err := os.RemoveAll(src); err != nil {
		return fmt.Errorf("trash: remove %s: %w", src, err)
	}
	return nil
}

// copyDir copies a note directory. Anything that is not a regular file or a
// directory is refused rather than followed, matching copyNoteAssets.
func copyDir(src, dst string) error {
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
			return fmt.Errorf("trash: %s is not a regular file", p)
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			out.Close()
			return err
		}
		if err := out.Sync(); err != nil {
			out.Close()
			return err
		}
		return out.Close()
	})
}

// pathExists reports whether p exists, without following a final symlink.
func pathExists(p string) (bool, error) {
	_, err := os.Lstat(p)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return false, err
}
