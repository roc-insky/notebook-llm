// Package reindex rebuilds the SQLite note index from the only source of
// truth: the note.md files. It is the recovery path after a restore, a lost
// or corrupted database, and a hand-edited tree. It never renames, rewrites or
// deletes a note file; a disagreement is reported, not guessed.
package reindex

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"

	"notebook/internal/mdtext"
	"notebook/internal/note"
	"notebook/internal/store"
)

// Stats is the outcome of one pass. Inserted and Updated split the writes by
// whether the row existed; Deleted counts rows whose directory is gone;
// SkippedInvalid counts note.md files whose front matter cannot be trusted;
// Trashed counts the notes indexed from the trash tree; Misplaced counts live
// directories whose note.md claims deletedAt (a deleted note belongs under
// data/trash), which are reported and skipped instead of being indexed as
// deleted from the live tree.
type Stats struct {
	Scanned        int
	Inserted       int
	Updated        int
	Deleted        int
	SkippedInvalid int
	Trashed        int
	Misplaced      int
}

// Options controls a pass. DryRun performs the scan and the comparison but
// writes nothing, so an operator can inspect the diff first.
type Options struct {
	DryRun bool
}

// Run rebuilds the index. It expects a migrated database; the caller owns the
// handle and the data directory.
func Run(ctx context.Context, dataDir string, db *store.DB) (Stats, error) {
	return RunWithOptions(ctx, dataDir, db, Options{})
}

// RunWithOptions is Run with explicit options. Two runs in a row are
// idempotent: the second sees identical rows and reports no writes.
//
// A dry run may pass a nil database: the tree is scanned and every note is
// reported as would-be inserted, which is the truth for a data directory that
// has no index yet. Pass a read-only handle when one exists so the dry run can
// report the real insert/update/delete split.
func RunWithOptions(ctx context.Context, dataDir string, db *store.DB, opt Options) (Stats, error) {
	var st Stats
	if db == nil && !opt.DryRun {
		return st, errors.New("reindex: nil database")
	}
	if dataDir == "" {
		return st, errors.New("reindex: empty data directory")
	}

	var existing []store.IndexRow
	if db != nil {
		var err error
		existing, err = db.AllNotes(ctx)
		if err != nil {
			return st, err
		}
	}
	byID := make(map[string]store.IndexRow, len(existing))
	for _, row := range existing {
		byID[row.ID] = row
	}

	seen := make(map[string]bool, len(existing))
	for _, root := range []struct {
		dir   string
		trash bool
	}{
		{filepath.Join(dataDir, "notes"), false},
		{filepath.Join(dataDir, "trash"), true},
	} {
		if err := scanRoot(ctx, db, &st, root.dir, root.trash, byID, seen, opt); err != nil {
			return st, err
		}
	}

	// Anything still in the index but absent from both trees is a dangling
	// row: the directory is the note, so the row goes.
	for _, row := range existing {
		if seen[row.ID] {
			continue
		}
		if err := ctx.Err(); err != nil {
			return st, err
		}
		if !opt.DryRun {
			if _, err := db.DeleteNoteRow(ctx, row.ID); err != nil {
				return st, err
			}
		}
		st.Deleted++
	}

	if !opt.DryRun {
		// render columns are derived from an artifact that may be missing after
		// a restore: any row whose artifact is not for its revision is requeued.
		if _, err := db.QueueStaleRenders(ctx); err != nil {
			return st, err
		}
	}
	return st, nil
}

// scanRoot walks <root>/<userID>/<noteID>/note.md, one level at a time, so a
// symlinked user or note directory is never followed.
func scanRoot(ctx context.Context, db *store.DB, st *Stats, root string, trash bool, byID map[string]store.IndexRow, seen map[string]bool, opt Options) error {
	users, err := os.ReadDir(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("reindex: read %s: %w", root, err)
	}
	for _, userEntry := range users {
		if !userEntry.IsDir() {
			continue // symlinks report IsDir()==false
		}
		userDir := filepath.Join(root, userEntry.Name())
		notes, err := os.ReadDir(userDir)
		if err != nil {
			return fmt.Errorf("reindex: read %s: %w", userDir, err)
		}
		// The file owns tag IDs, but only the durable catalog owns which IDs
		// exist for this owner. Read it once per user and never write it: a
		// tag deleted from the catalog stays deleted even if a note.md still
		// mentions it. A nil database (dry-run only) has no catalog to consult,
		// so no file tag can be indexed.
		var validTagIDs map[string]struct{}
		if db != nil {
			tags, err := db.ListTags(ctx, userEntry.Name(), "")
			if err != nil {
				return fmt.Errorf("reindex: list tags for %s: %w", userEntry.Name(), err)
			}
			validTagIDs = make(map[string]struct{}, len(tags))
			for _, tag := range tags {
				validTagIDs[tag.ID] = struct{}{}
			}
		}
		for _, noteEntry := range notes {
			if !noteEntry.IsDir() {
				continue
			}
			id := noteEntry.Name()
			if !note.ValidULID(id) {
				continue
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			notePath := filepath.Join(root, userEntry.Name(), id, "note.md")
			info, err := os.Lstat(notePath)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					seen[id] = true // directory exists without note.md: keep the row, report nothing new
					continue
				}
				return fmt.Errorf("reindex: stat %s: %w", notePath, err)
			}
			if !info.Mode().IsRegular() {
				seen[id] = true
				st.Scanned++
				st.SkippedInvalid++
				continue
			}
			st.Scanned++

			doc, err := note.Read(notePath)
			if err != nil {
				// A broken front matter is a report, not a fatal error: skip the
				// file, keep any existing row, and let the operator fix it.
				seen[id] = true
				st.SkippedInvalid++
				continue
			}
			if doc.Front.ID != id || doc.Front.Owner != userEntry.Name() {
				seen[id] = true
				st.SkippedInvalid++
				continue
			}
			if trash && doc.Front.DeletedAt == nil {
				// A note in trash whose front matter says it is live is not a
				// deleted note; guessing either way would corrupt the index.
				seen[id] = true
				st.SkippedInvalid++
				continue
			}
			if !trash && doc.Front.DeletedAt != nil {
				// The mirror image: a deleted note lives under data/trash. Indexing
				// this file as deleted would make the live tree the owner of a
				// deleted note, so report the inconsistency and keep the row as it
				// is; only a human (or the HTTP delete path) moves directories.
				seen[id] = true
				st.Misplaced++
				continue
			}
			if trash {
				st.Trashed++
			}
			seen[id] = true

			// The store writes RFC3339 timestamps, so it drops sub-second
			// precision. Normalize here or the comparison would see a difference
			// on every pass and reindex would never be idempotent.
			n := store.Note{
				ID:         doc.Front.ID,
				UserID:     doc.Front.Owner,
				Title:      doc.Front.Title,
				CreatedAt:  truncateSecond(doc.Front.CreatedAt),
				UpdatedAt:  truncateSecond(doc.Front.UpdatedAt),
				Revision:   doc.Front.Revision,
				BodyText:   mdtext.Plain(doc.Body),
				DeletedAt:  truncateDeleted(doc.Front.DeletedAt),
				SizeBytes:  int64(len(doc.Body)),
				HasMermaid: mdtext.HasMermaid(doc.Body),
				TagIDs:     effectiveTagIDs(doc.Front.TagIDs, validTagIDs),
			}

			old, ok := byID[id]
			switch {
			case !ok:
				if !opt.DryRun {
					if err := db.UpsertNoteFromFile(ctx, n); err != nil {
						return err
					}
				}
				st.Inserted++
			case noteDiffers(old.Note, n):
				if !opt.DryRun {
					if err := db.UpsertNoteFromFile(ctx, n); err != nil {
						return err
					}
				}
				st.Updated++
			}
		}
	}
	return nil
}

// truncateSecond matches the precision of the store's RFC3339 timestamps.
func truncateSecond(t time.Time) time.Time { return t.UTC().Truncate(time.Second) }

func truncateDeleted(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := truncateSecond(*t)
	return &v
}

// effectiveTagIDs returns the sorted, unique tag IDs from the file that exist
// in the owner's catalog. Dangling IDs, duplicate IDs and IDs from another
// account are dropped; dropping them is what makes reindex idempotent when a
// note.md still mentions a deleted tag.
func effectiveTagIDs(fileIDs []string, valid map[string]struct{}) []string {
	var out []string
	seen := make(map[string]struct{}, len(fileIDs))
	for _, id := range fileIDs {
		if id == "" {
			continue
		}
		if _, ok := valid[id]; !ok {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// noteDiffers compares every derived column the file owns, including the
// effective tag links. Render columns are absent on purpose: they are not
// derived from note.md.
func noteDiffers(old, n store.Note) bool {
	if old.UserID != n.UserID || old.Title != n.Title || old.Revision != n.Revision ||
		old.BodyText != n.BodyText || old.SizeBytes != n.SizeBytes || old.HasMermaid != n.HasMermaid ||
		!slices.Equal(old.TagIDs, n.TagIDs) {
		return true
	}
	if !old.CreatedAt.Equal(n.CreatedAt) || !old.UpdatedAt.Equal(n.UpdatedAt) {
		return true
	}
	switch {
	case old.DeletedAt == nil && n.DeletedAt == nil:
		return false
	case old.DeletedAt == nil || n.DeletedAt == nil:
		return true
	default:
		return !old.DeletedAt.Equal(*n.DeletedAt)
	}
}
