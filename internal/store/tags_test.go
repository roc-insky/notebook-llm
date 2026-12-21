package store_test

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"notebook/internal/store"
)

func createTagTestUsers(t *testing.T, db *store.DB, ids ...string) {
	t.Helper()
	ctx := context.Background()
	for _, id := range ids {
		if err := db.CreateUser(ctx, store.User{ID: id, Username: id, Hash: "x", Role: store.RoleUser}); err != nil {
			t.Fatalf("CreateUser %q: %v", id, err)
		}
	}
}

func TestTagCatalog(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()
	createTagTestUsers(t, db, "u-alice", "u-bob")

	// Names are trimmed and stored as entered; duplicates compare folded keys.
	work, err := db.CreateTag(ctx, "u-alice", "  Work  ")
	if err != nil {
		t.Fatalf("CreateTag Work: %v", err)
	}
	if work.ID == "" || work.UserID != "u-alice" || work.Name != "Work" {
		t.Fatalf("created tag = %+v", work)
	}
	for _, name := range []string{"work", "WORK", "  Work  "} {
		if _, err := db.CreateTag(ctx, "u-alice", name); !errors.Is(err, store.ErrDuplicate) {
			t.Fatalf("duplicate %q: err = %v, want ErrDuplicate", name, err)
		}
	}
	ubung, err := db.CreateTag(ctx, "u-alice", "Übung")
	if err != nil {
		t.Fatalf("CreateTag Übung: %v", err)
	}
	if _, err := db.CreateTag(ctx, "u-alice", "übung"); !errors.Is(err, store.ErrDuplicate) {
		t.Fatalf("Unicode case duplicate: err = %v, want ErrDuplicate", err)
	}

	// ListTags filters case-insensitively while showing the stored case.
	listed, err := db.ListTags(ctx, "u-alice", "WORK")
	if err != nil {
		t.Fatalf("ListTags WORK: %v", err)
	}
	if len(listed) != 1 || listed[0].ID != work.ID || listed[0].Name != "Work" {
		t.Fatalf("ListTags WORK = %+v", listed)
	}
	listed, err = db.ListTags(ctx, "u-alice", "üBUNG")
	if err != nil {
		t.Fatalf("ListTags üBUNG: %v", err)
	}
	if len(listed) != 1 || listed[0].ID != ubung.ID || listed[0].Name != "Übung" {
		t.Fatalf("ListTags üBUNG = %+v", listed)
	}
	all, err := db.ListTags(ctx, "u-alice", "")
	if err != nil {
		t.Fatalf("ListTags all: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("ListTags all = %+v, want 2", all)
	}

	// Another account cannot see, rename or delete the tag by ID.
	if _, err := db.GetTag(ctx, "u-bob", work.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("bob GetTag alice ID: err = %v, want ErrNotFound", err)
	}
	if _, err := db.RenameTag(ctx, "u-bob", work.ID, "Stolen"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("bob RenameTag alice ID: err = %v, want ErrNotFound", err)
	}
	if err := db.DeleteTag(ctx, "u-bob", work.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("bob DeleteTag alice ID: err = %v, want ErrNotFound", err)
	}
	bobTags, err := db.ListTags(ctx, "u-bob", "")
	if err != nil {
		t.Fatalf("ListTags bob: %v", err)
	}
	if len(bobTags) != 0 {
		t.Fatalf("bob tags = %+v, want none", bobTags)
	}
	bobWork, err := db.CreateTag(ctx, "u-bob", "Work")
	if err != nil {
		t.Fatalf("bob CreateTag Work: %v", err)
	}
	if bobWork.ID == work.ID {
		t.Fatal("different accounts reused a tag ID")
	}
	got, err := db.GetTag(ctx, "u-alice", work.ID)
	if err != nil || got.Name != "Work" {
		t.Fatalf("alice GetTag after bob attempt = %+v, %v", got, err)
	}

	// Rename trims, keeps the ID and rejects a folded duplicate.
	renamed, err := db.RenameTag(ctx, "u-alice", work.ID, "  Job  ")
	if err != nil {
		t.Fatalf("RenameTag: %v", err)
	}
	if renamed.ID != work.ID || renamed.UserID != "u-alice" || renamed.Name != "Job" {
		t.Fatalf("renamed tag = %+v", renamed)
	}
	if _, err := db.RenameTag(ctx, "u-alice", work.ID, "übung"); !errors.Is(err, store.ErrDuplicate) {
		t.Fatalf("RenameTag duplicate: err = %v, want ErrDuplicate", err)
	}
	got, err = db.GetTag(ctx, "u-alice", work.ID)
	if err != nil || got.Name != "Job" {
		t.Fatalf("GetTag after failed rename = %+v, %v", got, err)
	}

	// Names must be 1-80 runes (not bytes) of valid UTF-8.
	badNames := []string{"", "   ", "\t\n", "a\xffb", strings.Repeat("a", 81), strings.Repeat("界", 81)}
	for _, name := range badNames {
		if _, err := db.CreateTag(ctx, "u-alice", name); !errors.Is(err, store.ErrInvalidTagName) {
			t.Fatalf("CreateTag(%q): err = %v, want ErrInvalidTagName", name, err)
		}
		if _, err := db.RenameTag(ctx, "u-alice", ubung.ID, name); !errors.Is(err, store.ErrInvalidTagName) {
			t.Fatalf("RenameTag(%q): err = %v, want ErrInvalidTagName", name, err)
		}
	}
	if _, err := db.CreateTag(ctx, "u-alice", "x"); err != nil {
		t.Fatalf("CreateTag 1 rune: %v", err)
	}
	if _, err := db.CreateTag(ctx, "u-alice", strings.Repeat("界", 80)); err != nil {
		t.Fatalf("CreateTag 80 runes: %v", err)
	}

	// Deleting frees the name but never reuses the old ID.
	if err := db.DeleteTag(ctx, "u-alice", work.ID); err != nil {
		t.Fatalf("DeleteTag: %v", err)
	}
	if _, err := db.GetTag(ctx, "u-alice", work.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("GetTag after delete: err = %v, want ErrNotFound", err)
	}
	if err := db.DeleteTag(ctx, "u-alice", work.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("second DeleteTag: err = %v, want ErrNotFound", err)
	}
	recreated, err := db.CreateTag(ctx, "u-alice", "Job")
	if err != nil {
		t.Fatalf("recreate Job: %v", err)
	}
	if recreated.ID == work.ID || recreated.ID == "" {
		t.Fatalf("recreated ID = %q, old ID = %q", recreated.ID, work.ID)
	}
	got, err = db.GetTag(ctx, "u-alice", recreated.ID)
	if err != nil || got.Name != "Job" {
		t.Fatalf("GetTag recreated = %+v, %v", got, err)
	}
	if _, err := db.GetTag(ctx, "u-alice", work.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("old ID visible after recreate: err = %v", err)
	}
}

func sameTagIDs(got, want []string) bool {
	a := append([]string(nil), got...)
	b := append([]string(nil), want...)
	sort.Strings(a)
	sort.Strings(b)
	return slices.Equal(a, b)
}

func TestTaggedQuery(t *testing.T) {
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
	trashOnly, err := db.CreateTag(ctx, "u-alice", "Trash")
	if err != nil {
		t.Fatal(err)
	}
	bobWork, err := db.CreateTag(ctx, "u-bob", "Work")
	if err != nil {
		t.Fatal(err)
	}

	base := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	deleted := base.Add(4 * time.Minute)
	notes := []store.Note{
		// n1 carries a dangling ID and another account's tag ID: only work may
		// be indexed, and the note row itself must still be saved.
		{ID: "n1", UserID: "u-alice", Title: "Alpha", BodyText: "alpha keyword", Revision: 1,
			CreatedAt: base, UpdatedAt: base.Add(time.Minute), SizeBytes: 13,
			TagIDs: []string{work.ID, "01JUNK", bobWork.ID}},
		{ID: "n2", UserID: "u-alice", Title: "Beta", BodyText: "beta keyword", Revision: 1,
			CreatedAt: base, UpdatedAt: base.Add(2 * time.Minute), SizeBytes: 12,
			TagIDs: []string{urgent.ID, work.ID}},
		{ID: "n3", UserID: "u-alice", Title: "Gamma", BodyText: "gamma keyword", Revision: 1,
			CreatedAt: base, UpdatedAt: base.Add(3 * time.Minute), SizeBytes: 13,
			TagIDs: []string{urgent.ID}},
		{ID: "n4", UserID: "u-alice", Title: "Delta", BodyText: "delta keyword", Revision: 1,
			CreatedAt: base, UpdatedAt: base.Add(4 * time.Minute), SizeBytes: 13,
			DeletedAt: &deleted, TagIDs: []string{work.ID, trashOnly.ID}},
		{ID: "n5", UserID: "u-alice", Title: "Epsilon", BodyText: "epsilon", Revision: 1,
			CreatedAt: base, UpdatedAt: base.Add(5 * time.Minute), SizeBytes: 7,
			TagIDs: []string{work.ID}},
		{ID: "n6", UserID: "u-alice", Title: "Zeta", BodyText: "zeta keyword", Revision: 1,
			CreatedAt: base, UpdatedAt: base.Add(6 * time.Minute), SizeBytes: 12,
			TagIDs: []string{urgent.ID}},
		{ID: "b1", UserID: "u-bob", Title: "Bob", BodyText: "bob keyword", Revision: 1,
			CreatedAt: base, UpdatedAt: base.Add(time.Minute), SizeBytes: 11,
			TagIDs: []string{bobWork.ID, work.ID}},
	}
	for _, n := range notes {
		if err := db.UpsertNote(ctx, n); err != nil {
			t.Fatalf("UpsertNote %q: %v", n.ID, err)
		}
	}

	n1, err := db.NoteByID(ctx, "n1")
	if err != nil {
		t.Fatalf("NoteByID n1: %v", err)
	}
	if !sameTagIDs(n1.TagIDs, []string{work.ID}) {
		t.Fatalf("n1 TagIDs = %v, want only owner's work tag", n1.TagIDs)
	}
	n2, err := db.NoteByID(ctx, "n2")
	if err != nil {
		t.Fatal(err)
	}
	if !sameTagIDs(n2.TagIDs, []string{work.ID, urgent.ID}) {
		t.Fatalf("n2 TagIDs = %v, want work and urgent", n2.TagIDs)
	}

	counts := []struct {
		name   string
		query  string
		tagID  string
		userID string
		want   int
	}{
		{name: "tag only", userID: "u-alice", query: "", tagID: work.ID, want: 3},
		{name: "keyword intersection", userID: "u-alice", query: "keyword", tagID: work.ID, want: 2},
		{name: "urgent intersection", userID: "u-alice", query: "keyword", tagID: urgent.ID, want: 3},
		{name: "deleted note excluded", userID: "u-alice", query: "", tagID: trashOnly.ID, want: 0},
		{name: "empty tag is unfiltered", userID: "u-alice", query: "", tagID: "", want: 5},
		{name: "empty tag keyword", userID: "u-alice", query: "keyword", tagID: "", want: 4},
		{name: "literal percent", userID: "u-alice", query: "%", tagID: work.ID, want: 0},
		{name: "other account tag", userID: "u-bob", query: "", tagID: bobWork.ID, want: 1},
	}
	for _, tc := range counts {
		got, err := db.CountTaggedNotes(ctx, tc.userID, tc.query, tc.tagID)
		if err != nil {
			t.Fatalf("CountTaggedNotes(%s): %v", tc.name, err)
		}
		if got != tc.want {
			t.Errorf("CountTaggedNotes(%s) = %d, want %d", tc.name, got, tc.want)
		}
	}
	if _, err := db.CountTaggedNotes(ctx, "u-alice", "", bobWork.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("CountTaggedNotes with another user's tag: err = %v, want ErrNotFound", err)
	}
	if _, err := db.CountTaggedNotes(ctx, "u-alice", "", "01NOPE"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("CountTaggedNotes with unknown tag: err = %v, want ErrNotFound", err)
	}

	page, err := db.ListTaggedNotesPage(ctx, "u-alice", "keyword", work.ID, 1, 0)
	if err != nil {
		t.Fatalf("ListTaggedNotesPage page 1: %v", err)
	}
	if len(page) != 1 || page[0].ID != "n2" {
		t.Fatalf("page 1 = %+v, want n2", page)
	}
	if !sameTagIDs(page[0].TagIDs, []string{work.ID, urgent.ID}) {
		t.Fatalf("page note TagIDs = %v", page[0].TagIDs)
	}
	if page[0].BodyText != "" {
		t.Fatalf("page note loaded BodyText = %q", page[0].BodyText)
	}
	page, err = db.ListTaggedNotesPage(ctx, "u-alice", "keyword", work.ID, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 1 || page[0].ID != "n1" {
		t.Fatalf("page 2 = %+v, want n1", page)
	}
	page, err = db.ListTaggedNotesPage(ctx, "u-alice", "keyword", work.ID, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 0 {
		t.Fatalf("page beyond total = %+v, want empty", page)
	}

	// The tag-only condition paginates the same way: n5, n2, then n1.
	page, err = db.ListTaggedNotesPage(ctx, "u-alice", "", work.ID, 2, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 2 || page[0].ID != "n5" || page[1].ID != "n2" {
		t.Fatalf("tag-only page 1 = %+v", page)
	}
	page, err = db.ListTaggedNotesPage(ctx, "u-alice", "", work.ID, 2, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 1 || page[0].ID != "n1" {
		t.Fatalf("tag-only page 2 = %+v", page)
	}
	page, err = db.ListTaggedNotesPage(ctx, "u-alice", "", trashOnly.ID, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 0 {
		t.Fatalf("trashed tagged note leaked into list: %+v", page)
	}

	bobPage, err := db.ListTaggedNotesPage(ctx, "u-bob", "keyword", bobWork.ID, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(bobPage) != 1 || bobPage[0].ID != "b1" || !sameTagIDs(bobPage[0].TagIDs, []string{bobWork.ID}) {
		t.Fatalf("bob page = %+v", bobPage)
	}
	if _, err := db.ListTaggedNotesPage(ctx, "u-bob", "", work.ID, 10, 0); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("bob filtering by alice tag: err = %v, want ErrNotFound", err)
	}

	// ListNotesPage populates TagIDs too.
	all, err := db.ListNotesPage(ctx, "u-alice", "", 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, n := range all {
		if n.ID == "n2" {
			found = true
			if !sameTagIDs(n.TagIDs, []string{work.ID, urgent.ID}) {
				t.Fatalf("ListNotesPage n2 TagIDs = %v", n.TagIDs)
			}
		}
	}
	if !found {
		t.Fatal("ListNotesPage did not return n2")
	}

	// Renaming keeps the ID and every association.
	if _, err := db.RenameTag(ctx, "u-alice", work.ID, "Job"); err != nil {
		t.Fatalf("RenameTag: %v", err)
	}
	if got, err := db.CountTaggedNotes(ctx, "u-alice", "", work.ID); err != nil || got != 3 {
		t.Fatalf("count after rename = %d, %v", got, err)
	}
	page, err = db.ListTaggedNotesPage(ctx, "u-alice", "", work.ID, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 3 {
		t.Fatalf("list after rename returned %d notes, want 3", len(page))
	}

	// Deleting a tag clears only the derived relations, never the note row.
	before, err := db.NoteByID(ctx, "n1")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteTag(ctx, "u-alice", work.ID); err != nil {
		t.Fatalf("DeleteTag: %v", err)
	}
	after, err := db.NoteByID(ctx, "n1")
	if err != nil {
		t.Fatalf("NoteByID after DeleteTag: %v", err)
	}
	if len(after.TagIDs) != 0 {
		t.Fatalf("n1 TagIDs after DeleteTag = %v, want empty", after.TagIDs)
	}
	if after.Title != before.Title || after.BodyText != before.BodyText || after.Revision != before.Revision ||
		after.SizeBytes != before.SizeBytes || !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("DeleteTag rewrote note row: before=%+v after=%+v", before, after)
	}
	if _, err := db.CountTaggedNotes(ctx, "u-alice", "", work.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("count deleted tag: err = %v, want ErrNotFound", err)
	}

	// Recreating the same name gets a new ID and does not restore old links.
	recreated, err := db.CreateTag(ctx, "u-alice", "Job")
	if err != nil {
		t.Fatal(err)
	}
	if recreated.ID == work.ID {
		t.Fatal("recreated tag reused the deleted ID")
	}
	if got, err := db.CountTaggedNotes(ctx, "u-alice", "", recreated.ID); err != nil || got != 0 {
		t.Fatalf("recreated tag count = %d, %v; want 0", got, err)
	}
	n2After, err := db.NoteByID(ctx, "n2")
	if err != nil {
		t.Fatal(err)
	}
	if !sameTagIDs(n2After.TagIDs, []string{urgent.ID}) {
		t.Fatalf("n2 TagIDs after delete+recreate = %v, want urgent only", n2After.TagIDs)
	}
}
