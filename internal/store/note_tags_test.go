package store_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"notebook/internal/store"
)

func taggedNoteFixture(t *testing.T, db *store.DB, id, userID string) store.Note {
	t.Helper()
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	n := store.Note{
		ID: id, UserID: userID, Title: "title " + id, CreatedAt: now,
		UpdatedAt: now, Revision: 1, BodyText: "body", SizeBytes: 4,
	}
	if err := db.UpsertNote(context.Background(), n); err != nil {
		t.Fatalf("UpsertNote %s: %v", id, err)
	}
	return n
}

func TestReplaceNoteTagsSemantics(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	createTagTestUsers(t, db, "u-alice", "u-bob")
	work, err := db.CreateTag(ctx, "u-alice", "Work")
	if err != nil {
		t.Fatal(err)
	}
	urgent, err := db.CreateTag(ctx, "u-alice", "Urgent")
	if err != nil {
		t.Fatal(err)
	}
	bobWork, err := db.CreateTag(ctx, "u-bob", "Work")
	if err != nil {
		t.Fatal(err)
	}
	n1 := taggedNoteFixture(t, db, "n1", "u-alice")

	// Duplicates collapse, unknown IDs and another account's IDs are ignored,
	// and the stored set is sorted.
	if err := db.ReplaceNoteTags(ctx, "u-alice", n1.ID, []string{urgent.ID, work.ID, work.ID, "01JUNK", bobWork.ID}); err != nil {
		t.Fatalf("ReplaceNoteTags: %v", err)
	}
	want := []string{work.ID, urgent.ID}
	slices.Sort(want)
	got, err := db.NoteTagIDs(ctx, "u-alice", n1.ID)
	if err != nil {
		t.Fatalf("NoteTagIDs: %v", err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("NoteTagIDs = %v, want %v", got, want)
	}
	row, err := db.NoteByID(ctx, n1.ID)
	if err != nil || !slices.Equal(row.TagIDs, want) {
		t.Fatalf("NoteByID TagIDs = %v, %v; want %v", row.TagIDs, err, want)
	}
	if ok, err := db.NoteHasTag(ctx, "u-alice", n1.ID, work.ID); err != nil || !ok {
		t.Fatalf("NoteHasTag work = %v, %v; want true", ok, err)
	}
	if ok, err := db.NoteHasTag(ctx, "u-alice", n1.ID, bobWork.ID); err != nil || ok {
		t.Fatalf("NoteHasTag foreign tag = %v, %v; want false", ok, err)
	}
	if ok, err := db.NoteHasTag(ctx, "u-bob", n1.ID, work.ID); err != nil || ok {
		t.Fatalf("NoteHasTag other account = %v, %v; want false", ok, err)
	}

	// Replacing with a set containing only an unknown/foreign ID clears the
	// old links and inserts nothing.
	if err := db.ReplaceNoteTags(ctx, "u-alice", n1.ID, []string{"01NOPE", bobWork.ID}); err != nil {
		t.Fatalf("ReplaceNoteTags clearing: %v", err)
	}
	got, err = db.NoteTagIDs(ctx, "u-alice", n1.ID)
	if err != nil {
		t.Fatalf("NoteTagIDs after clear: %v", err)
	}
	if got == nil || len(got) != 0 {
		t.Fatalf("NoteTagIDs after clear = %v (nil=%v), want empty non-nil", got, got == nil)
	}
	if ok, err := db.NoteHasTag(ctx, "u-alice", n1.ID, work.ID); err != nil || ok {
		t.Fatalf("NoteHasTag after clear = %v, %v; want false", ok, err)
	}

	// A note with no links reports an empty non-nil slice; wrong owner and
	// unknown notes report empty too.
	n2 := taggedNoteFixture(t, db, "n2", "u-bob")
	for _, tc := range []struct{ user, note string }{
		{"u-alice", n1.ID},
		{"u-bob", n2.ID},
		{"u-bob", n1.ID},
		{"u-alice", "01MISSING"},
	} {
		ids, err := db.NoteTagIDs(ctx, tc.user, tc.note)
		if err != nil || ids == nil || len(ids) != 0 {
			t.Fatalf("NoteTagIDs(%s, %s) = %v, %v (nil=%v); want empty non-nil", tc.user, tc.note, ids, err, ids == nil)
		}
	}
}

func TestReplaceNoteTagsMissingNoteIsNotFound(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	createTagTestUsers(t, db, "u-alice", "u-bob")
	work, err := db.CreateTag(ctx, "u-alice", "Work")
	if err != nil {
		t.Fatal(err)
	}
	bobNote := taggedNoteFixture(t, db, "n-bob", "u-bob")

	// A missing note, an empty tag set on a missing note, and another
	// account's note all report ErrNotFound instead of leaking the raw
	// foreign-key violation from the note_tags insert.
	for _, tc := range []struct {
		name string
		user string
		note string
		tags []string
	}{
		{"missing note with tags", "u-alice", "01MISSING", []string{work.ID}},
		{"missing note without tags", "u-alice", "01MISSING", nil},
		{"other account's note", "u-alice", bobNote.ID, []string{work.ID}},
	} {
		err := db.ReplaceNoteTags(ctx, tc.user, tc.note, tc.tags)
		if !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%s: ReplaceNoteTags err = %v, want ErrNotFound", tc.name, err)
		}
		if got, err := db.NoteTagIDs(ctx, "u-alice", tc.note); err != nil || len(got) != 0 {
			t.Fatalf("%s: NoteTagIDs = %v, %v; want empty", tc.name, got, err)
		}
	}
}

func TestUpsertNoteAtomicityAndLinkPreservation(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	createTagTestUsers(t, db, "u-alice")
	work, err := db.CreateTag(ctx, "u-alice", "Work")
	if err != nil {
		t.Fatal(err)
	}
	urgent, err := db.CreateTag(ctx, "u-alice", "Urgent")
	if err != nil {
		t.Fatal(err)
	}
	n := taggedNoteFixture(t, db, "n1", "u-alice")
	if err := db.ReplaceNoteTags(ctx, "u-alice", n.ID, []string{work.ID}); err != nil {
		t.Fatal(err)
	}

	// UpsertNoteWithTags updates the row and replaces links together.
	updated := n
	updated.Revision = 2
	updated.Title = "title v2"
	if err := db.UpsertNoteWithTags(ctx, updated, []string{urgent.ID}); err != nil {
		t.Fatalf("UpsertNoteWithTags: %v", err)
	}
	got, err := db.NoteTagIDs(ctx, "u-alice", n.ID)
	if err != nil || !slices.Equal(got, []string{urgent.ID}) {
		t.Fatalf("links after UpsertNoteWithTags = %v, %v", got, err)
	}

	// A stale revision rolling back must also roll back the link replacement.
	stale := n
	stale.Revision = 1
	stale.Title = "stale write"
	err = db.UpsertNoteWithTags(ctx, stale, []string{work.ID})
	if !errors.Is(err, store.ErrStaleIndex) {
		t.Fatalf("stale UpsertNoteWithTags err = %v, want ErrStaleIndex", err)
	}
	got, err = db.NoteTagIDs(ctx, "u-alice", n.ID)
	if err != nil || !slices.Equal(got, []string{urgent.ID}) {
		t.Fatalf("links after stale upsert = %v, %v; want [urgent]", got, err)
	}
	row, err := db.NoteByID(ctx, n.ID)
	if err != nil || row.Title != "title v2" || row.Revision != 2 {
		t.Fatalf("row after stale upsert = %+v, %v", row, err)
	}

	// UpsertNote and UpsertNoteFromFile ignore Note.TagIDs and leave links
	// untouched, even when the note carries a tag set in the struct.
	plain := n
	plain.Revision = 3
	plain.Title = "title v3"
	plain.TagIDs = []string{work.ID}
	if err := db.UpsertNote(ctx, plain); err != nil {
		t.Fatalf("UpsertNote: %v", err)
	}
	got, err = db.NoteTagIDs(ctx, "u-alice", n.ID)
	if err != nil || !slices.Equal(got, []string{urgent.ID}) {
		t.Fatalf("links after UpsertNote = %v, %v; want [urgent]", got, err)
	}

	fromFile := n
	fromFile.Revision = 1
	fromFile.Title = "title from file"
	fromFile.TagIDs = []string{work.ID}
	if err := db.UpsertNoteFromFile(ctx, fromFile); err != nil {
		t.Fatalf("UpsertNoteFromFile: %v", err)
	}
	got, err = db.NoteTagIDs(ctx, "u-alice", n.ID)
	if err != nil || !slices.Equal(got, []string{urgent.ID}) {
		t.Fatalf("links after UpsertNoteFromFile = %v, %v; want [urgent]", got, err)
	}
	row, err = db.NoteByID(ctx, n.ID)
	if err != nil || row.Title != "title from file" || row.Revision != 1 {
		t.Fatalf("row after UpsertNoteFromFile = %+v, %v", row, err)
	}
}

func TestDeleteNoteRowHonorsLinksAndPurgeCAS(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	createTagTestUsers(t, db, "u-alice")
	work, err := db.CreateTag(ctx, "u-alice", "Work")
	if err != nil {
		t.Fatal(err)
	}

	n := taggedNoteFixture(t, db, "n1", "u-alice")
	if err := db.ReplaceNoteTags(ctx, "u-alice", n.ID, []string{work.ID}); err != nil {
		t.Fatal(err)
	}
	deleted, err := db.DeleteNoteRow(ctx, n.ID)
	if !errors.Is(err, store.ErrNoteHasTags) {
		t.Fatalf("DeleteNoteRow on tagged row err = %v, want ErrNoteHasTags", err)
	}
	if deleted {
		t.Fatal("DeleteNoteRow reported deleting a tagged row")
	}
	if _, err := db.NoteByID(ctx, n.ID); err != nil {
		t.Fatalf("tagged row was removed: %v", err)
	}
	got, err := db.NoteTagIDs(ctx, "u-alice", n.ID)
	if err != nil || !slices.Equal(got, []string{work.ID}) {
		t.Fatalf("links after refused delete = %v, %v; want [work]", got, err)
	}

	// Once the links are gone the row deletes normally and a repeat is a
	// no-op (idempotent reindex).
	if err := db.ReplaceNoteTags(ctx, "u-alice", n.ID, nil); err != nil {
		t.Fatal(err)
	}
	deleted, err = db.DeleteNoteRow(ctx, n.ID)
	if err != nil || !deleted {
		t.Fatalf("DeleteNoteRow after clearing links = %v, %v; want true", deleted, err)
	}
	deleted, err = db.DeleteNoteRow(ctx, n.ID)
	if err != nil || deleted {
		t.Fatalf("repeat DeleteNoteRow = %v, %v; want false", deleted, err)
	}

	// Purge: links and row are removed together only when deleted_at still
	// matches, so a lost CAS leaves both intact.
	trashAt := time.Date(2026, 12, 16, 11, 0, 0, 0, time.UTC)
	trashed := taggedNoteFixture(t, db, "n2", "u-alice")
	trashed.Revision = 2
	trashed.DeletedAt = &trashAt
	trashed.UpdatedAt = trashAt
	if err := db.UpsertNoteWithTags(ctx, trashed, []string{work.ID}); err != nil {
		t.Fatalf("UpsertNoteWithTags trashed: %v", err)
	}
	removed, err := db.DeleteNoteRowIfDeleted(ctx, trashed.ID, trashAt.Add(-time.Minute))
	if err != nil || removed {
		t.Fatalf("purge with wrong CAS = %v, %v; want false, nil", removed, err)
	}
	if _, err := db.NoteByID(ctx, trashed.ID); err != nil {
		t.Fatalf("row removed on lost CAS: %v", err)
	}
	if got, err := db.NoteTagIDs(ctx, "u-alice", trashed.ID); err != nil || !slices.Equal(got, []string{work.ID}) {
		t.Fatalf("links after lost CAS = %v, %v; want [work]", got, err)
	}
	removed, err = db.DeleteNoteRowIfDeleted(ctx, trashed.ID, trashAt)
	if err != nil || !removed {
		t.Fatalf("purge with matching CAS = %v, %v; want true", removed, err)
	}
	if _, err := db.NoteByID(ctx, trashed.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("purged row still present: %v", err)
	}
	if got, err := db.NoteTagIDs(ctx, "u-alice", trashed.ID); err != nil || len(got) != 0 {
		t.Fatalf("links after purge = %v, %v; want empty", got, err)
	}
}
