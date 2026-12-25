package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"notebook/internal/config"
	"notebook/internal/note"
	"notebook/internal/store"
	"notebook/internal/testpg"
)

func newNoteResponseTestServer(t *testing.T) (*Server, *store.DB) {
	t.Helper()
	dir := t.TempDir()
	db := testpg.Open(t)
	return New(config.Config{DataDir: dir}, Deps{DB: db}), db
}

func decodeNotePayload(t *testing.T, rec *httptest.ResponseRecorder) notePayload {
	t.Helper()
	var payload notePayload
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode note payload from %q: %v", rec.Body.String(), err)
	}
	return payload
}

func TestNoteMutationResponseTagLookupFailure(t *testing.T) {
	t.Run("live tag lookup failure hides orphan ids", func(t *testing.T) {
		srv, db := newNoteResponseTestServer(t)
		if err := db.Close(); err != nil {
			t.Fatalf("close db: %v", err)
		}
		doc := note.Doc{
			Front: note.Front{
				ID:       "n1",
				Title:    "Note",
				Owner:    "u1",
				Revision: 2,
			},
			Body: "committed body",
		}

		rec := httptest.NewRecorder()
		srv.writeNoteMutationResponse(rec, httptest.NewRequest(http.MethodPost, "/api/notes", nil), http.StatusCreated, doc, nil)
		if rec.Code != http.StatusCreated {
			t.Fatalf("mutation response = %d %s, want 201", rec.Code, rec.Body.String())
		}
		payload := decodeNotePayload(t, rec)
		if payload.Body != doc.Body || payload.Revision != doc.Front.Revision {
			t.Fatalf("mutation payload = body %q revision %d, want committed document", payload.Body, payload.Revision)
		}
		if payload.TagIDs == nil || len(payload.TagIDs) != 0 {
			t.Fatalf("mutation tagIds = %#v, want empty non-nil slice", payload.TagIDs)
		}
		if payload.SharedTagIDs == nil || len(payload.SharedTagIDs) != 0 {
			t.Fatalf("mutation sharedTagIds = %#v, want empty non-nil slice", payload.SharedTagIDs)
		}

		rec = httptest.NewRecorder()
		srv.writeNoteResponse(rec, httptest.NewRequest(http.MethodGet, "/api/notes/n1", nil), http.StatusOK, doc)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("GET response = %d %s, want 500", rec.Code, rec.Body.String())
		}
	})

	t.Run("known tag ids survive lookup failure", func(t *testing.T) {
		srv, db := newNoteResponseTestServer(t)
		if err := db.Close(); err != nil {
			t.Fatalf("close db: %v", err)
		}
		doc := note.Doc{
			Front: note.Front{
				ID:       "n2",
				Title:    "Note",
				Owner:    "u1",
				Revision: 3,
			},
			Body: "committed body",
		}
		known := []string{"tag-a", "tag-b"}
		rec := httptest.NewRecorder()
		srv.writeNoteMutationResponse(rec, httptest.NewRequest(http.MethodPut, "/api/notes/"+doc.Front.ID, nil), http.StatusOK, doc, known)
		if rec.Code != http.StatusOK {
			t.Fatalf("mutation response = %d %s, want 200", rec.Code, rec.Body.String())
		}
		payload := decodeNotePayload(t, rec)
		if !slices.Equal(payload.TagIDs, known) {
			t.Fatalf("mutation tagIds = %#v, want known %#v", payload.TagIDs, known)
		}
		if payload.SharedTagIDs == nil || len(payload.SharedTagIDs) != 0 {
			t.Fatalf("mutation sharedTagIds = %#v, want empty non-nil slice", payload.SharedTagIDs)
		}
	})

	t.Run("shared tag lookup failure keeps only live tag ids", func(t *testing.T) {
		srv, db := newNoteResponseTestServer(t)
		u := store.User{ID: "u1", Username: "alice", Hash: "x"}
		if err := db.CreateUser(context.Background(), u); err != nil {
			t.Fatalf("CreateUser: %v", err)
		}
		tag, err := db.CreateTag(context.Background(), u.ID, "Work")
		if err != nil {
			t.Fatalf("CreateTag: %v", err)
		}
		doc := note.Doc{
			Front: note.Front{
				ID:       "n1",
				Title:    "Note",
				Owner:    u.ID,
				Revision: 1,
			},
			Body: "body",
		}
		if err := db.UpsertNoteWithTags(context.Background(), store.Note{
			ID: "n1", UserID: u.ID, Title: "Note", Revision: 1,
		}, []string{tag.ID}); err != nil {
			t.Fatalf("UpsertNoteWithTags: %v", err)
		}
		if _, err := db.Exec(context.Background(), "DROP TABLE tag_share_links"); err != nil {
			t.Fatalf("drop tag_share_links: %v", err)
		}

		rec := httptest.NewRecorder()
		srv.writeNoteMutationResponse(rec, httptest.NewRequest(http.MethodPut, "/api/notes/n1", nil), http.StatusOK, doc, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("mutation response = %d %s, want 200", rec.Code, rec.Body.String())
		}
		payload := decodeNotePayload(t, rec)
		if len(payload.TagIDs) != 1 || payload.TagIDs[0] != tag.ID {
			t.Fatalf("mutation tagIds = %#v, want live [%s]", payload.TagIDs, tag.ID)
		}
		if payload.SharedTagIDs == nil || len(payload.SharedTagIDs) != 0 {
			t.Fatalf("mutation sharedTagIds = %#v, want empty non-nil slice", payload.SharedTagIDs)
		}

		rec = httptest.NewRecorder()
		srv.writeNoteResponse(rec, httptest.NewRequest(http.MethodGet, "/api/notes/n1", nil), http.StatusOK, doc)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("GET response = %d %s, want 500", rec.Code, rec.Body.String())
		}
	})
}
