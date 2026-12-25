// Package migrate imports a notebook data directory from the retired SQLite
// store into a PostgreSQL store. The note files are authoritative for tag
// associations; the old SQLite database only supplies the remaining rows and
// is archived after a successful migration.
package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"notebook/internal/config"
	"notebook/internal/note"
	"notebook/internal/store"
)

// Link is one file-derived note/tag association.
type Link struct {
	UserID string
	NoteID string
	TagID  string
}

// Summary describes the outcome of a migration. Tables holds the source row
// counts read from the old SQLite database. Associations is the number of
// file-derived note_tags rows written to PostgreSQL.
type Summary struct {
	Tables           map[string]int
	Associations     int
	IgnoredUnknown   int
	IgnoredForeign   int
	DroppedDBOnly    []Link
	FileOnly         int
	MissingNoteFiles []string
	StrippedFiles    int
	ArchivedDB       string
}

var tableNames = []string{
	"users",
	"sessions",
	"audit_log",
	"notes",
	"api_tokens",
	"share_links",
	"tags",
	"note_tags",
	"tag_share_links",
	"settings",
}

type noteFile struct {
	path string
	id   string
}

type migrationPlan struct {
	files          []noteFile
	links          []Link
	ignoredUnknown int
	ignoredForeign int
	droppedDBOnly  []Link
	fileOnly       int
	missingFiles   []string
}

// Run migrates <cfg.DataDir>/notebook.db into cfg.DatabaseURL. The caller must
// hold the data directory lock. Run does not modify the old SQLite database;
// it is archived only after the PostgreSQL transaction has committed.
func Run(ctx context.Context, cfg config.Config) (Summary, error) {
	if strings.TrimSpace(cfg.DataDir) == "" {
		return Summary{}, errors.New("migrate: data directory is required")
	}
	if strings.TrimSpace(cfg.DatabaseURL) == "" {
		return Summary{}, errors.New("migrate: database URL is required")
	}

	old, err := readOldDatabase(ctx, cfg.DataDir)
	if err != nil {
		return Summary{}, err
	}

	db, err := store.Open(cfg.DatabaseURL)
	if err != nil {
		return Summary{}, fmt.Errorf("migrate: open target database: %w", err)
	}
	defer db.Close()

	if err := db.Migrate(); err != nil {
		return Summary{}, fmt.Errorf("migrate: migrate target database: %w", err)
	}
	if err := ensureTargetEmpty(ctx, db); err != nil {
		return Summary{}, err
	}

	plan, err := buildPlan(ctx, cfg.DataDir, &old)
	if err != nil {
		return Summary{}, err
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return Summary{}, fmt.Errorf("migrate: begin transaction: %w", err)
	}
	defer tx.Rollback()

	if err := insertAll(ctx, tx, &old, plan.links); err != nil {
		return Summary{}, err
	}
	if err := verifyMigration(ctx, tx, &old, plan.links); err != nil {
		return Summary{}, err
	}
	if err := tx.Commit(); err != nil {
		return Summary{}, fmt.Errorf("migrate: commit target transaction: %w", err)
	}

	summary := Summary{
		Tables:           tableCounts(&old),
		Associations:     len(plan.links),
		IgnoredUnknown:   plan.ignoredUnknown,
		IgnoredForeign:   plan.ignoredForeign,
		DroppedDBOnly:    plan.droppedDBOnly,
		FileOnly:         plan.fileOnly,
		MissingNoteFiles: plan.missingFiles,
	}

	var postCommitErrs []error
	for _, file := range plan.files {
		rewritten, err := stripLegacyTagIDs(file.path)
		if err != nil {
			postCommitErrs = append(postCommitErrs, fmt.Errorf("migrate: strip tagIds from %s: %w", file.path, err))
			continue
		}
		if rewritten {
			summary.StrippedFiles++
		}
	}

	archivePath, archiveErr := archiveOldDatabaseFn(cfg.DataDir)
	if archivePath != "" {
		summary.ArchivedDB = archivePath
	}
	if archiveErr != nil {
		postCommitErrs = append(postCommitErrs, archiveErr)
	}
	if len(postCommitErrs) > 0 {
		return summary, errors.Join(postCommitErrs...)
	}
	return summary, nil
}

func ensureTargetEmpty(ctx context.Context, db *store.DB) error {
	var nonEmpty []string
	for _, table := range tableNames {
		var count int
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&count); err != nil {
			return fmt.Errorf("migrate: count target table %s: %w", table, err)
		}
		if count > 0 {
			nonEmpty = append(nonEmpty, fmt.Sprintf("%s=%d", table, count))
		}
	}
	if len(nonEmpty) > 0 {
		return fmt.Errorf("migrate: target database is not empty (%s)", strings.Join(nonEmpty, ", "))
	}
	var version int
	if err := db.QueryRowContext(ctx, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&version); err != nil {
		return fmt.Errorf("migrate: read target schema version: %w", err)
	}
	if version != store.SchemaVersion {
		return fmt.Errorf("migrate: target database schema version is %d, want %d", version, store.SchemaVersion)
	}
	return nil
}

func buildPlan(ctx context.Context, dataDir string, old *oldData) (migrationPlan, error) {
	paths, err := collectNoteFiles(ctx, dataDir)
	if err != nil {
		return migrationPlan{}, err
	}

	notesByID := make(map[string]oldNote, len(old.Notes))
	for _, row := range old.Notes {
		notesByID[row.ID] = row
	}
	tagsByID := make(map[string]oldTag, len(old.Tags))
	for _, tag := range old.Tags {
		tagsByID[tag.ID] = tag
	}
	oldLinks := make(map[Link]struct{}, len(old.NoteTags))
	oldLinkCountByNote := make(map[string]int)
	for _, nt := range old.NoteTags {
		link := Link{UserID: nt.UserID, NoteID: nt.NoteID, TagID: nt.TagID}
		oldLinks[link] = struct{}{}
		oldLinkCountByNote[nt.NoteID]++
	}

	var plan migrationPlan
	seenFiles := make(map[string]string, len(paths))
	linkSet := make(map[Link]struct{}, len(old.NoteTags))
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return migrationPlan{}, err
		}
		doc, err := note.Read(path)
		if err != nil {
			return migrationPlan{}, fmt.Errorf("migrate: structural error: parse note file %s: %w", path, err)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return migrationPlan{}, fmt.Errorf("migrate: structural error: read note file %s: %w", path, err)
		}
		tagIDs, _, err := note.LegacyTagIDs(raw)
		if err != nil {
			return migrationPlan{}, fmt.Errorf("migrate: structural error: legacy tagIds in %s: %w", path, err)
		}

		if previous, duplicate := seenFiles[doc.Front.ID]; duplicate {
			return migrationPlan{}, fmt.Errorf("migrate: structural error: note id %q appears in both %s and %s", doc.Front.ID, previous, path)
		}
		seenFiles[doc.Front.ID] = path

		row, exists := notesByID[doc.Front.ID]
		if !exists {
			return migrationPlan{}, fmt.Errorf("migrate: structural error: note file %s has id %q but the old database has no notes row for it", path, doc.Front.ID)
		}
		if row.UserID != doc.Front.Owner {
			return migrationPlan{}, fmt.Errorf("migrate: structural error: note %q in %s belongs to %q but the old notes row belongs to %q", doc.Front.ID, path, doc.Front.Owner, row.UserID)
		}

		for _, tagID := range tagIDs {
			tag, exists := tagsByID[tagID]
			if !exists {
				plan.ignoredUnknown++
				continue
			}
			if tag.UserID != doc.Front.Owner {
				plan.ignoredForeign++
				continue
			}
			link := Link{UserID: doc.Front.Owner, NoteID: doc.Front.ID, TagID: tagID}
			if _, duplicate := linkSet[link]; duplicate {
				continue
			}
			linkSet[link] = struct{}{}
			plan.links = append(plan.links, link)
		}
		plan.files = append(plan.files, noteFile{path: path, id: doc.Front.ID})
	}

	sort.Slice(plan.links, func(i, j int) bool { return lessLink(plan.links[i], plan.links[j]) })

	for _, nt := range old.NoteTags {
		link := Link{UserID: nt.UserID, NoteID: nt.NoteID, TagID: nt.TagID}
		if _, kept := linkSet[link]; !kept {
			plan.droppedDBOnly = append(plan.droppedDBOnly, link)
		}
	}
	sort.Slice(plan.droppedDBOnly, func(i, j int) bool {
		return lessLink(plan.droppedDBOnly[i], plan.droppedDBOnly[j])
	})

	for _, row := range old.Notes {
		if _, exists := seenFiles[row.ID]; exists {
			continue
		}
		if oldLinkCountByNote[row.ID] > 0 {
			plan.missingFiles = append(plan.missingFiles, row.ID)
		}
	}
	sort.Strings(plan.missingFiles)

	for _, link := range plan.links {
		if _, existed := oldLinks[link]; !existed {
			plan.fileOnly++
		}
	}
	return plan, nil
}

func collectNoteFiles(ctx context.Context, dataDir string) ([]string, error) {
	var paths []string
	for _, dir := range []string{"notes", "trash"} {
		root := filepath.Join(dataDir, dir)
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, os.ErrNotExist) && path == root {
					return nil
				}
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if entry.IsDir() || entry.Name() != "note.md" {
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return nil
			}
			paths = append(paths, path)
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("migrate: walk %s: %w", root, err)
		}
	}
	sort.Strings(paths)
	return paths, nil
}

func lessLink(a, b Link) bool {
	if a.UserID != b.UserID {
		return a.UserID < b.UserID
	}
	if a.NoteID != b.NoteID {
		return a.NoteID < b.NoteID
	}
	return a.TagID < b.TagID
}

func tableCounts(old *oldData) map[string]int {
	return map[string]int{
		"users":           len(old.Users),
		"sessions":        len(old.Sessions),
		"audit_log":       len(old.AuditLog),
		"notes":           len(old.Notes),
		"api_tokens":      len(old.APITokens),
		"share_links":     len(old.ShareLinks),
		"tags":            len(old.Tags),
		"note_tags":       len(old.NoteTags),
		"tag_share_links": len(old.TagShareLinks),
		"settings":        len(old.Settings),
	}
}

func insertAll(ctx context.Context, tx *sql.Tx, old *oldData, links []Link) error {
	for _, r := range old.Users {
		if _, err := tx.ExecContext(ctx, `INSERT INTO users (id, username, pass_hash, role, disabled, created_at, last_login_at) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			r.ID, r.Username, r.PassHash, r.Role, r.Disabled, r.CreatedAt, nullableTimeArg(r.LastLoginAt)); err != nil {
			return fmt.Errorf("migrate: insert user %q: %w", r.ID, err)
		}
	}
	for _, r := range old.Sessions {
		if _, err := tx.ExecContext(ctx, `INSERT INTO sessions (id, user_id, created_at, expires_at, ua) VALUES ($1, $2, $3, $4, $5)`,
			r.ID, r.UserID, r.CreatedAt, r.ExpiresAt, r.UA); err != nil {
			return fmt.Errorf("migrate: insert session %q: %w", r.ID, err)
		}
	}
	for _, r := range old.APITokens {
		if _, err := tx.ExecContext(ctx, `INSERT INTO api_tokens (id, user_id, name, token_hash, prefix, created_at, last_used_at, revoked_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			r.ID, r.UserID, r.Name, r.TokenHash, r.Prefix, r.CreatedAt, nullableTimeArg(r.LastUsedAt), nullableTimeArg(r.RevokedAt)); err != nil {
			return fmt.Errorf("migrate: insert api token %q: %w", r.ID, err)
		}
	}
	for _, r := range old.AuditLog {
		if _, err := tx.ExecContext(ctx, `INSERT INTO audit_log (id, actor_id, action, target_id, at) VALUES ($1, $2, $3, $4, $5)`,
			r.ID, r.ActorID, r.Action, r.TargetID, r.At); err != nil {
			return fmt.Errorf("migrate: insert audit entry %q: %w", r.ID, err)
		}
	}
	for _, r := range old.Notes {
		if _, err := tx.ExecContext(ctx, `INSERT INTO notes (id, user_id, title, created_at, updated_at, revision, body_text, rendered_revision, render_status, render_error, render_started_at, deleted_at, size_bytes, has_mermaid) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)`,
			r.ID, r.UserID, r.Title, r.CreatedAt, r.UpdatedAt, r.Revision, r.BodyText, nullableIntArg(r.RenderedRevision), r.RenderStatus, nullableStringArg(r.RenderError), nullableTimeArg(r.RenderStartedAt), nullableTimeArg(r.DeletedAt), r.SizeBytes, r.HasMermaid); err != nil {
			return fmt.Errorf("migrate: insert note %q: %w", r.ID, err)
		}
	}
	for _, r := range old.Tags {
		if _, err := tx.ExecContext(ctx, `INSERT INTO tags (id, user_id, name, name_key) VALUES ($1, $2, $3, $4)`,
			r.ID, r.UserID, r.Name, r.NameKey); err != nil {
			return fmt.Errorf("migrate: insert tag %q: %w", r.ID, err)
		}
	}
	for _, link := range links {
		if _, err := tx.ExecContext(ctx, `INSERT INTO note_tags (user_id, note_id, tag_id) VALUES ($1, $2, $3)`,
			link.UserID, link.NoteID, link.TagID); err != nil {
			return fmt.Errorf("migrate: insert note tag (%s, %s, %s): %w", link.UserID, link.NoteID, link.TagID, err)
		}
	}
	for _, r := range old.TagShareLinks {
		if _, err := tx.ExecContext(ctx, `INSERT INTO tag_share_links (id, user_id, tag_id, token_hash, created_at, expires_at, revoked_at) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			r.ID, r.UserID, r.TagID, r.TokenHash, r.CreatedAt, nullableTimeArg(r.ExpiresAt), nullableTimeArg(r.RevokedAt)); err != nil {
			return fmt.Errorf("migrate: insert tag share link %q: %w", r.ID, err)
		}
	}
	for _, r := range old.ShareLinks {
		if _, err := tx.ExecContext(ctx, `INSERT INTO share_links (id, user_id, note_id, token_hash, created_at, expires_at, revoked_at) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			r.ID, r.UserID, r.NoteID, r.TokenHash, r.CreatedAt, r.ExpiresAt, nullableTimeArg(r.RevokedAt)); err != nil {
			return fmt.Errorf("migrate: insert share link %q: %w", r.ID, err)
		}
	}
	for _, r := range old.Settings {
		if _, err := tx.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES ($1, $2)`, r.Key, r.Value); err != nil {
			return fmt.Errorf("migrate: insert setting %q: %w", r.Key, err)
		}
	}
	return nil
}

func verifyMigration(ctx context.Context, tx *sql.Tx, old *oldData, links []Link) error {
	expectedCounts := tableCounts(old)
	expectedCounts["note_tags"] = len(links)
	for _, table := range tableNames {
		var count int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&count); err != nil {
			return fmt.Errorf("migrate: verify table %s: %w", table, err)
		}
		if want := expectedCounts[table]; count != want {
			return fmt.Errorf("migrate: verification failed: table %s has %d rows, want %d", table, count, want)
		}
	}

	wantUserIDs := make([]string, 0, len(old.Users))
	for _, r := range old.Users {
		wantUserIDs = append(wantUserIDs, r.ID)
	}
	if err := verifyStringSet(ctx, tx, "users", "id", wantUserIDs); err != nil {
		return err
	}

	wantNoteIDs := make([]string, 0, len(old.Notes))
	for _, r := range old.Notes {
		wantNoteIDs = append(wantNoteIDs, r.ID)
	}
	if err := verifyStringSet(ctx, tx, "notes", "id", wantNoteIDs); err != nil {
		return err
	}

	wantTags := make([]string, 0, len(old.Tags))
	for _, r := range old.Tags {
		wantTags = append(wantTags, r.ID+"\x00"+r.Name+"\x00"+r.UserID)
	}
	if err := verifyTripleSet(ctx, tx, "tags", "id", "name", "user_id", wantTags); err != nil {
		return err
	}

	wantShareHashes := make([]string, 0, len(old.ShareLinks))
	for _, r := range old.ShareLinks {
		wantShareHashes = append(wantShareHashes, r.ID+"\x00"+r.TokenHash)
	}
	if err := verifyPairSet(ctx, tx, "share_links", "id", "token_hash", wantShareHashes); err != nil {
		return err
	}
	wantTagShareHashes := make([]string, 0, len(old.TagShareLinks))
	for _, r := range old.TagShareLinks {
		wantTagShareHashes = append(wantTagShareHashes, r.ID+"\x00"+r.TokenHash)
	}
	if err := verifyPairSet(ctx, tx, "tag_share_links", "id", "token_hash", wantTagShareHashes); err != nil {
		return err
	}

	rows, err := tx.QueryContext(ctx, `SELECT user_id, note_id, tag_id FROM note_tags`)
	if err != nil {
		return fmt.Errorf("migrate: verify note_tags: %w", err)
	}
	defer rows.Close()
	gotLinks := make(map[Link]struct{}, len(links))
	for rows.Next() {
		var link Link
		if err := rows.Scan(&link.UserID, &link.NoteID, &link.TagID); err != nil {
			return fmt.Errorf("migrate: scan note_tags during verification: %w", err)
		}
		gotLinks[link] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("migrate: verify note_tags: %w", err)
	}
	if len(gotLinks) != len(links) {
		return fmt.Errorf("migrate: verification failed: note_tags has %d distinct rows, want %d", len(gotLinks), len(links))
	}
	for _, link := range links {
		if _, ok := gotLinks[link]; !ok {
			return fmt.Errorf("migrate: verification failed: note_tags is missing (%s, %s, %s)", link.UserID, link.NoteID, link.TagID)
		}
	}
	return nil
}

func verifyStringSet(ctx context.Context, tx *sql.Tx, table, column string, want []string) error {
	rows, err := tx.QueryContext(ctx, "SELECT "+column+" FROM "+table)
	if err != nil {
		return fmt.Errorf("migrate: verify %s.%s: %w", table, column, err)
	}
	defer rows.Close()
	got := make(map[string]struct{}, len(want))
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return fmt.Errorf("migrate: scan %s.%s during verification: %w", table, column, err)
		}
		got[value] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("migrate: verify %s.%s: %w", table, column, err)
	}
	if len(got) != len(want) {
		return fmt.Errorf("migrate: verification failed: %s.%s has %d distinct values, want %d", table, column, len(got), len(want))
	}
	for _, value := range want {
		if _, ok := got[value]; !ok {
			return fmt.Errorf("migrate: verification failed: %s.%s is missing %q", table, column, value)
		}
	}
	return nil
}

func verifyPairSet(ctx context.Context, tx *sql.Tx, table, col1, col2 string, want []string) error {
	rows, err := tx.QueryContext(ctx, "SELECT "+col1+", "+col2+" FROM "+table)
	if err != nil {
		return fmt.Errorf("migrate: verify %s: %w", table, err)
	}
	defer rows.Close()
	got := make(map[string]struct{}, len(want))
	for rows.Next() {
		var a, b string
		if err := rows.Scan(&a, &b); err != nil {
			return fmt.Errorf("migrate: scan %s during verification: %w", table, err)
		}
		got[a+"\x00"+b] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("migrate: verify %s: %w", table, err)
	}
	if len(got) != len(want) {
		return fmt.Errorf("migrate: verification failed: %s has %d distinct keys, want %d", table, len(got), len(want))
	}
	for _, key := range want {
		if _, ok := got[key]; !ok {
			return fmt.Errorf("migrate: verification failed: %s is missing key %q", table, strings.ReplaceAll(key, "\x00", "/"))
		}
	}
	return nil
}

func verifyTripleSet(ctx context.Context, tx *sql.Tx, table, col1, col2, col3 string, want []string) error {
	rows, err := tx.QueryContext(ctx, "SELECT "+col1+", "+col2+", "+col3+" FROM "+table)
	if err != nil {
		return fmt.Errorf("migrate: verify %s: %w", table, err)
	}
	defer rows.Close()
	got := make(map[string]struct{}, len(want))
	for rows.Next() {
		var a, b, c string
		if err := rows.Scan(&a, &b, &c); err != nil {
			return fmt.Errorf("migrate: scan %s during verification: %w", table, err)
		}
		got[a+"\x00"+b+"\x00"+c] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("migrate: verify %s: %w", table, err)
	}
	if len(got) != len(want) {
		return fmt.Errorf("migrate: verification failed: %s has %d distinct keys, want %d", table, len(got), len(want))
	}
	for _, key := range want {
		if _, ok := got[key]; !ok {
			return fmt.Errorf("migrate: verification failed: %s is missing key %q", table, strings.ReplaceAll(key, "\x00", "/"))
		}
	}
	return nil
}

func nullableTimeArg(value *time.Time) any {
	if value == nil {
		return nil
	}
	return *value
}

func nullableStringArg(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

func nullableIntArg(value *int) any {
	if value == nil {
		return nil
	}
	return *value
}

// stripLegacyTagIDs and archiveOldDatabaseFn are seams for tests that need
// to exercise a failure after the PostgreSQL transaction has committed.
var (
	stripLegacyTagIDs    = note.StripLegacyTagIDs
	archiveOldDatabaseFn = archiveOldDatabase
)

// archiveOldDatabase moves notebook.db and any SQLite WAL/SHM sidecars to
// notebook.db.migrated-<UTC>[-wal|-shm]. The sidecars must travel with the
// database: a -wal file can hold committed transactions that were never
// checkpointed into notebook.db, so deleting it would silently lose data on
// rollback. The data directory is fsynced after all renames.
func archiveOldDatabase(dataDir string) (string, error) {
	oldPath := filepath.Join(dataDir, "notebook.db")
	archivePath := oldPath + ".migrated-" + time.Now().UTC().Format("20060102T150405Z")

	entries := []string{"", "-wal", "-shm"}
	for _, suffix := range entries {
		dst := archivePath + suffix
		if _, err := os.Lstat(dst); err == nil {
			return "", fmt.Errorf("migrate: archive %s already exists", dst)
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("migrate: check archive path %s: %w", dst, err)
		}
	}

	type movedFile struct{ src, dst string }
	moved := make([]movedFile, 0, len(entries))
	revert := func() error {
		var errs []error
		for i := len(moved) - 1; i >= 0; i-- {
			if err := os.Rename(moved[i].dst, moved[i].src); err != nil {
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}

	for _, suffix := range entries {
		src := oldPath + suffix
		dst := archivePath + suffix
		if _, err := os.Lstat(src); err != nil {
			if suffix != "" && errors.Is(err, os.ErrNotExist) {
				continue
			}
			if rbErr := revert(); rbErr != nil {
				return "", errors.Join(fmt.Errorf("migrate: inspect old database %s: %w", src, err), fmt.Errorf("migrate: roll back archive: %w", rbErr))
			}
			return "", fmt.Errorf("migrate: inspect old database %s: %w", src, err)
		}
		if err := os.Rename(src, dst); err != nil {
			if rbErr := revert(); rbErr != nil {
				return "", errors.Join(fmt.Errorf("migrate: archive %s: %w", src, err), fmt.Errorf("migrate: roll back archive: %w", rbErr))
			}
			return "", fmt.Errorf("migrate: archive %s: %w", src, err)
		}
		moved = append(moved, movedFile{src: src, dst: dst})
	}

	if err := syncDir(dataDir); err != nil {
		return archivePath, fmt.Errorf("migrate: sync data directory after archiving: %w", err)
	}
	return archivePath, nil
}

func syncDir(path string) error {
	d, err := os.Open(path)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		// Some filesystems reject fsync on a directory; the files themselves
		// were renamed within this directory, so treat it as unsupported.
		if errors.Is(err, os.ErrInvalid) {
			return nil
		}
		return err
	}
	return nil
}
