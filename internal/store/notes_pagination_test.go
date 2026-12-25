package store_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"notebook/internal/store"
)

// TestCountAndPageNotes pins the store contract the list page relies on: the
// count and the page slice must agree on the same WHERE clause, and consecutive
// pages must not overlap.
func TestCountAndPageNotes(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	for _, u := range []store.User{
		{ID: "01JALICE", Username: "alice", Hash: "x", Role: "user"},
		{ID: "01JBOB", Username: "bob", Hash: "x", Role: "user"},
	} {
		if err := db.CreateUser(ctx, u); err != nil {
			t.Fatalf("CreateUser %q: %v", u.Username, err)
		}
	}

	base := time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)
	for i := 1; i <= 35; i++ {
		n := store.Note{
			ID:        fmt.Sprintf("01JALICE%02d", i),
			UserID:    "01JALICE",
			Title:     fmt.Sprintf("n%02d", i),
			BodyText:  "hello world",
			Revision:  1,
			CreatedAt: base,
			UpdatedAt: base.Add(time.Duration(i) * time.Minute),
		}
		if err := db.UpsertNote(ctx, n); err != nil {
			t.Fatalf("UpsertNote %q: %v", n.ID, err)
		}
	}
	for i := 1; i <= 3; i++ {
		n := store.Note{
			ID:        fmt.Sprintf("01JBOB%02d", i),
			UserID:    "01JBOB",
			Title:     fmt.Sprintf("b%02d", i),
			BodyText:  "other user body",
			Revision:  1,
			CreatedAt: base,
			UpdatedAt: base.Add(time.Duration(i) * time.Minute),
		}
		if err := db.UpsertNote(ctx, n); err != nil {
			t.Fatalf("UpsertNote %q: %v", n.ID, err)
		}
	}

	counts := []struct {
		name   string
		userID string
		q      string
		want   int
	}{
		{name: "all", userID: "01JALICE", q: "", want: 35},
		{name: "search hit", userID: "01JALICE", q: "hello", want: 35},
		{name: "search mixed case", userID: "01JALICE", q: "HELLO", want: 35},
		{name: "search miss", userID: "01JALICE", q: "zzz", want: 0},
		{name: "literal percent", userID: "01JALICE", q: "%", want: 0},
		{name: "other user", userID: "01JBOB", q: "", want: 3},
	}
	for _, tc := range counts {
		got, err := db.CountNotes(ctx, tc.userID, tc.q)
		if err != nil {
			t.Fatalf("CountNotes(%s): %v", tc.name, err)
		}
		if got != tc.want {
			t.Errorf("CountNotes(%s) = %d, want %d", tc.name, got, tc.want)
		}
	}

	first, err := db.ListNotesPage(ctx, "01JALICE", "", 30, 0)
	if err != nil {
		t.Fatalf("ListNotesPage(offset 0): %v", err)
	}
	if len(first) != 30 {
		t.Fatalf("ListNotesPage(limit 30, offset 0) returned %d notes, want 30", len(first))
	}

	second, err := db.ListNotesPage(ctx, "01JALICE", "", 30, 30)
	if err != nil {
		t.Fatalf("ListNotesPage(offset 30): %v", err)
	}
	if len(second) != 5 {
		t.Fatalf("ListNotesPage(limit 30, offset 30) returned %d notes, want 5", len(second))
	}

	mixed, err := db.ListNotesPage(ctx, "01JALICE", "HeLLo", 5, 0)
	if err != nil {
		t.Fatalf("ListNotesPage(mixed case): %v", err)
	}
	if len(mixed) != 5 {
		t.Fatalf("ListNotesPage(mixed case) returned %d notes, want 5", len(mixed))
	}

	seen := make(map[string]bool, len(first))
	for _, n := range first {
		seen[n.ID] = true
	}
	for _, n := range second {
		if seen[n.ID] {
			t.Errorf("note %q appears on both pages", n.ID)
		}
	}
}
