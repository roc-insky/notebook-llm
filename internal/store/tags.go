package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/oklog/ulid/v2"
)

// MaxTagNameRunes is the longest tag name accepted, counted in runes after
// trimming surrounding whitespace.
const MaxTagNameRunes = 80

// ErrInvalidTagName reports an empty or over-long tag name, or one that is not
// valid UTF-8. The HTTP layer maps it to a validation error.
var ErrInvalidTagName = errors.New("store: invalid tag name")

// Tag is one account's durable tag catalog entry. Name is stored as entered;
// uniqueness is decided on a folded key derived from it.
type Tag struct {
	ID     string
	UserID string
	Name   string
}

// normalizeTagName trims surrounding whitespace and validates the rune length,
// returning the displayed name and the folded uniqueness/search key.
func normalizeTagName(raw string) (name, key string, err error) {
	name = strings.TrimSpace(raw)
	if !utf8.ValidString(name) {
		return "", "", fmt.Errorf("%w: not valid UTF-8", ErrInvalidTagName)
	}
	n := utf8.RuneCountInString(name)
	if n < 1 || n > MaxTagNameRunes {
		return "", "", fmt.Errorf("%w: %d runes (want 1-%d)", ErrInvalidTagName, n, MaxTagNameRunes)
	}
	return name, tagNameKey(name), nil
}

// tagNameKey folds every rune to the smallest rune in its Unicode simple-fold
// cycle. Two names that differ only by simple case map to the same key, and
// the mapping is stable regardless of which member of the cycle was entered.
func tagNameKey(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	for _, r := range name {
		b.WriteRune(foldRune(r))
	}
	return b.String()
}

func foldRune(r rune) rune {
	min := r
	for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
		if f < min {
			min = f
		}
	}
	return min
}

// CreateTag adds a tag to userID's catalog with a fresh never-reused ULID.
// Names are trimmed before validation; a folded duplicate returns ErrDuplicate.
func (db *DB) CreateTag(ctx context.Context, userID, name string) (Tag, error) {
	name, key, err := normalizeTagName(name)
	if err != nil {
		return Tag{}, err
	}
	t := Tag{ID: ulid.Make().String(), UserID: userID, Name: name}
	if _, err := db.Exec(ctx,
		"INSERT INTO tags (id, user_id, name, name_key) VALUES ($1, $2, $3, $4)",
		t.ID, t.UserID, t.Name, key); err != nil {
		if isUniqueViolation(err) {
			return Tag{}, fmt.Errorf("%w: tag %q for user %q", ErrDuplicate, name, userID)
		}
		return Tag{}, fmt.Errorf("store: create tag %q: %w", name, err)
	}
	return t, nil
}

// GetTag returns the tag only when it belongs to userID; another account's tag
// ID is indistinguishable from a missing one.
func (db *DB) GetTag(ctx context.Context, userID, tagID string) (Tag, error) {
	var t Tag
	err := db.QueryRowContext(ctx,
		"SELECT id, user_id, name FROM tags WHERE id = $1 AND user_id = $2", tagID, userID).
		Scan(&t.ID, &t.UserID, &t.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return Tag{}, fmt.Errorf("%w: tag %q for user %q: %w", ErrNotFound, tagID, userID, err)
	}
	if err != nil {
		return Tag{}, fmt.Errorf("store: get tag %q: %w", tagID, err)
	}
	return t, nil
}

// ListTags returns userID's tags, optionally filtered by a folded name query.
// Results are ordered by folded name, then by ID, so paging and display are
// stable.
func (db *DB) ListTags(ctx context.Context, userID, query string) ([]Tag, error) {
	var (
		sqlText strings.Builder
		args    = []any{userID}
	)
	sqlText.WriteString("SELECT id, user_id, name FROM tags WHERE user_id = $1")
	if q := strings.TrimSpace(query); q != "" {
		sqlText.WriteString(" AND name_key LIKE $2 ESCAPE '\\'")
		args = append(args, "%"+escapeLike(tagNameKey(q))+"%")
	}
	sqlText.WriteString(" ORDER BY name_key, id")
	rows, err := db.QueryContext(ctx, sqlText.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("store: list tags for %q: %w", userID, err)
	}
	defer rows.Close()

	tags := make([]Tag, 0)
	for rows.Next() {
		var t Tag
		if err := rows.Scan(&t.ID, &t.UserID, &t.Name); err != nil {
			return nil, fmt.Errorf("store: scan tag: %w", err)
		}
		tags = append(tags, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list tags for %q: %w", userID, err)
	}
	return tags, nil
}

// RenameTag changes the displayed name without changing the ID, so existing
// note associations survive. The new name is trimmed and validated.
func (db *DB) RenameTag(ctx context.Context, userID, tagID, name string) (Tag, error) {
	name, key, err := normalizeTagName(name)
	if err != nil {
		return Tag{}, err
	}
	res, err := db.Exec(ctx,
		"UPDATE tags SET name = $1, name_key = $2 WHERE id = $3 AND user_id = $4",
		name, key, tagID, userID)
	if err != nil {
		if isUniqueViolation(err) {
			return Tag{}, fmt.Errorf("%w: tag %q for user %q", ErrDuplicate, name, userID)
		}
		return Tag{}, fmt.Errorf("store: rename tag %q: %w", tagID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return Tag{}, fmt.Errorf("store: rename tag %q: %w", tagID, err)
	}
	if affected == 0 {
		return Tag{}, fmt.Errorf("%w: tag %q for user %q", ErrNotFound, tagID, userID)
	}
	return Tag{ID: tagID, UserID: userID, Name: name}, nil
}

// DeleteTag removes the tag and its derived note relations in one transaction;
// note.md files are not rewritten. A tag belonging to another account is
// reported as ErrNotFound.
func (db *DB) DeleteTag(ctx context.Context, userID, tagID string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: delete tag %q: %w", tagID, err)
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx,
		"DELETE FROM note_tags WHERE tag_id = $1 AND user_id = $2", tagID, userID); err != nil {
		return fmt.Errorf("store: delete tag %q relations: %w", tagID, err)
	}
	// Collection links must disappear with the tag; the composite foreign key
	// also cascades, but deleting explicitly keeps the invariant independent of
	// foreign-key enforcement settings.
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM tag_share_links WHERE tag_id = $1 AND user_id = $2", tagID, userID); err != nil {
		return fmt.Errorf("store: delete tag %q shares: %w", tagID, err)
	}
	res, err := tx.ExecContext(ctx,
		"DELETE FROM tags WHERE id = $1 AND user_id = $2", tagID, userID)
	if err != nil {
		return fmt.Errorf("store: delete tag %q: %w", tagID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: delete tag %q: %w", tagID, err)
	}
	if affected == 0 {
		return fmt.Errorf("%w: tag %q for user %q", ErrNotFound, tagID, userID)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: delete tag %q: %w", tagID, err)
	}
	return nil
}

// queryer is the QueryContext surface shared by *DB and *sql.Tx, so relation
// helpers can run either directly or inside a save transaction.
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// normalizeTagIDs dedupes, sorts and drops empty tag IDs, always returning a
// non-nil slice so an empty set binds as an empty array rather than NULL.
func normalizeTagIDs(tagIDs []string) []string {
	out := make([]string, 0, len(tagIDs))
	seen := make(map[string]struct{}, len(tagIDs))
	for _, id := range tagIDs {
		if id == "" {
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

// ReplaceNoteTags makes noteID's note_tags links exactly tagIDs for userID.
// The set is deduped and sorted; links not in the set are deleted, and only
// IDs present in userID's catalog are inserted: unknown IDs and IDs belonging
// to another account are ignored rather than rejected. A noteID that does not
// exist for userID returns ErrNotFound.
func (db *DB) ReplaceNoteTags(ctx context.Context, userID, noteID string, tagIDs []string) error {
	if userID == "" || noteID == "" {
		return errors.New("store: replace note tags: user id and note id are required")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: replace note tags for %q: %w", noteID, err)
	}
	defer tx.Rollback()
	var noteExists bool
	if err := tx.QueryRowContext(ctx,
		"SELECT EXISTS (SELECT 1 FROM notes WHERE id = $1 AND user_id = $2)",
		noteID, userID).Scan(&noteExists); err != nil {
		return fmt.Errorf("store: replace note tags for %q: %w", noteID, err)
	}
	if !noteExists {
		return fmt.Errorf("%w: note %q", ErrNotFound, noteID)
	}
	if err := replaceNoteTags(ctx, tx, noteID, userID, tagIDs); err != nil {
		return fmt.Errorf("store: replace note tags for %q: %w", noteID, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: replace note tags for %q: %w", noteID, err)
	}
	return nil
}

// replaceNoteTags makes noteID's relations exactly tagIDs for userID inside an
// existing transaction. Only tag IDs present in that user's catalog are
// indexed; unknown and foreign IDs are ignored.
func replaceNoteTags(ctx context.Context, tx *sql.Tx, noteID, userID string, tagIDs []string) error {
	ids := normalizeTagIDs(tagIDs)
	if _, err := tx.ExecContext(ctx,
		"DELETE FROM note_tags WHERE note_id = $1 AND user_id = $2 AND NOT (tag_id = ANY($3))",
		noteID, userID, ids); err != nil {
		return fmt.Errorf("delete old relations: %w", err)
	}
	for _, tagID := range ids {
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO note_tags (user_id, note_id, tag_id) "+
				"SELECT user_id, $1, id FROM tags WHERE id = $2 AND user_id = $3 "+
				"ON CONFLICT DO NOTHING",
			noteID, tagID, userID); err != nil {
			return fmt.Errorf("insert relation for tag %q: %w", tagID, err)
		}
	}
	return nil
}

// NoteTagIDs returns the sorted tag IDs linked to noteID for userID. A note
// with no links returns an empty non-nil slice.
func (db *DB) NoteTagIDs(ctx context.Context, userID, noteID string) ([]string, error) {
	rows, err := db.QueryContext(ctx,
		"SELECT nt.tag_id FROM note_tags nt "+
			"JOIN tags t ON t.id = nt.tag_id AND t.user_id = nt.user_id "+
			"JOIN notes n ON n.id = nt.note_id AND n.user_id = nt.user_id "+
			"WHERE nt.user_id = $1 AND nt.note_id = $2 "+
			"ORDER BY nt.tag_id", userID, noteID)
	if err != nil {
		return nil, fmt.Errorf("store: note tags for %q: %w", noteID, err)
	}
	defer rows.Close()
	ids := make([]string, 0)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("store: scan note tag: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: note tags for %q: %w", noteID, err)
	}
	return ids, nil
}

// NoteHasTag reports whether noteID is linked to tagID for userID, checking
// ownership on all three rows.
func (db *DB) NoteHasTag(ctx context.Context, userID, noteID, tagID string) (bool, error) {
	var ok bool
	if err := db.QueryRowContext(ctx,
		"SELECT EXISTS (SELECT 1 FROM note_tags nt "+
			"JOIN tags t ON t.id = nt.tag_id AND t.user_id = nt.user_id "+
			"JOIN notes n ON n.id = nt.note_id AND n.user_id = nt.user_id "+
			"WHERE nt.user_id = $1 AND nt.note_id = $2 AND nt.tag_id = $3)",
		userID, noteID, tagID).Scan(&ok); err != nil {
		return false, fmt.Errorf("store: note %q has tag %q: %w", noteID, tagID, err)
	}
	return ok, nil
}

// loadNoteTagIDs returns note_id -> sorted tag IDs for the given notes. The
// joins re-check ownership at read time, so a corrupted or cross-account row
// can never leak into a note's TagIDs.
func loadNoteTagIDs(ctx context.Context, q queryer, noteIDs []string) (map[string][]string, error) {
	out := make(map[string][]string, len(noteIDs))
	if len(noteIDs) == 0 {
		return out, nil
	}
	// Deduplicate before binding: the whole page travels as one text[] parameter.
	ids := make([]string, 0, len(noteIDs))
	seen := make(map[string]struct{}, len(noteIDs))
	for _, id := range noteIDs {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	rows, err := q.QueryContext(ctx,
		"SELECT nt.note_id, nt.tag_id FROM note_tags nt "+
			"JOIN tags t ON t.id = nt.tag_id AND t.user_id = nt.user_id "+
			"JOIN notes n ON n.id = nt.note_id AND n.user_id = nt.user_id "+
			"WHERE nt.note_id = ANY($1) "+
			"ORDER BY nt.note_id, nt.tag_id", ids)
	if err != nil {
		return nil, fmt.Errorf("store: load note tags: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var noteID, tagID string
		if err := rows.Scan(&noteID, &tagID); err != nil {
			return nil, fmt.Errorf("store: scan note tag: %w", err)
		}
		out[noteID] = append(out[noteID], tagID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: load note tags: %w", err)
	}
	return out, nil
}

// populateNoteTags fills TagIDs on a slice of notes returned by a summary
// query. Callers should have closed the note rows first so their connection is
// released.
func populateNoteTags(ctx context.Context, q queryer, notes []Note) error {
	if len(notes) == 0 {
		return nil
	}
	ids := make([]string, len(notes))
	pos := make(map[string]int, len(notes))
	for i := range notes {
		ids[i] = notes[i].ID
		pos[notes[i].ID] = i
	}
	byNote, err := loadNoteTagIDs(ctx, q, ids)
	if err != nil {
		return err
	}
	for id, tags := range byNote {
		if i, ok := pos[id]; ok {
			notes[i].TagIDs = tags
		}
	}
	return nil
}

// taggedNotesWhere builds the single WHERE shared by CountTaggedNotes and
// ListTaggedNotesPage: notesWhere's live-note and keyword rules plus an
// optional owner-checked tag intersection.
func (db *DB) taggedNotesWhere(ctx context.Context, userID, query, tagID string) (string, []any, error) {
	if tagID != "" {
		if _, err := db.GetTag(ctx, userID, tagID); err != nil {
			return "", nil, err
		}
	}
	where, args := notesWhere(userID, query)
	if tagID != "" {
		where += fmt.Sprintf(" AND EXISTS (SELECT 1 FROM note_tags nt "+
			"WHERE nt.note_id = notes.id AND nt.user_id = notes.user_id AND nt.tag_id = $%d)", len(args)+1)
		args = append(args, tagID)
	}
	return where, args, nil
}

// CountTaggedNotes returns how many live notes userID owns that match query
// and carry tagID. An empty tagID means no tag filter; a non-empty tagID must
// exist in userID's catalog or the call returns ErrNotFound. The count and
// ListTaggedNotesPage use the same WHERE, so they always agree.
func (db *DB) CountTaggedNotes(ctx context.Context, userID, query, tagID string) (int, error) {
	where, args, err := db.taggedNotesWhere(ctx, userID, query, tagID)
	if err != nil {
		return 0, err
	}
	var count int
	if err := db.QueryRowContext(ctx,
		"SELECT count(*) FROM notes WHERE "+where, args...).Scan(&count); err != nil {
		return 0, fmt.Errorf("store: count tagged notes for %q: %w", userID, err)
	}
	return count, nil
}

// ListTaggedNotesPage returns one page of userID's live notes matching query
// and carrying tagID, newest first with the same stable ordering as
// ListNotesPage. BodyText is left empty; TagIDs are populated.
func (db *DB) ListTaggedNotesPage(ctx context.Context, userID, q, tagID string, limit, offset int) ([]Note, error) {
	if limit <= 0 {
		limit = 50
	}
	where, args, err := db.taggedNotesWhere(ctx, userID, q, tagID)
	if err != nil {
		return nil, err
	}
	query := fmt.Sprintf("SELECT %s FROM notes WHERE %s ORDER BY updated_at DESC, id DESC LIMIT $%d OFFSET $%d",
		noteSummaryColumns, where, len(args)+1, len(args)+2)
	args = append(args, limit, offset)
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list tagged notes for %q: %w", userID, err)
	}
	defer rows.Close()

	notes := make([]Note, 0, limit)
	for rows.Next() {
		n, err := scanNoteSummary(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list tagged notes for %q: %w", userID, err)
		}
		notes = append(notes, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list tagged notes for %q: %w", userID, err)
	}
	// Close before reading relations so the rows' connection is released.
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: list tagged notes for %q: %w", userID, err)
	}
	if err := populateNoteTags(ctx, db, notes); err != nil {
		return nil, fmt.Errorf("store: list tagged notes for %q tags: %w", userID, err)
	}
	return notes, nil
}
