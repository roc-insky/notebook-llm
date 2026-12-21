package httpapi_test

import (
	"net/http"
	"testing"

	"notebook/internal/store"
)

func TestNoteMutationSurvivesTagShareLookupFailure(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw-alice", store.RoleUser)
	work := e.createTagAPI(alice, "Work")

	created := e.createNoteWithTags(alice, "Note", "v1", []string{work.ID})
	if !sameStrings(created.TagIDs, []string{work.ID}) {
		t.Fatalf("created tagIds = %v, want [%s]", created.TagIDs, work.ID)
	}
	if len(created.SharedTagIDs) != 0 {
		t.Fatalf("created sharedTagIds = %v, want empty", created.SharedTagIDs)
	}

	// A link created after the note is already tagged must not make a later
	// body-only save require a new tag-exposure challenge.
	e.createTagShare(alice, work.ID, "long")
	rec := e.putNote(alice, created.ID, map[string]any{"revision": created.Revision, "body": "v2"}, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("body-only save after link creation: %d %s", rec.Code, rec.Body.String())
	}
	updated := decodeJSON[noteJSON](t, rec)
	if updated.Body != "v2" {
		t.Fatalf("updated body = %q, want v2", updated.Body)
	}
	if !sameStrings(updated.TagIDs, []string{work.ID}) || !sameStrings(updated.SharedTagIDs, []string{work.ID}) {
		t.Fatalf("updated tags = %v shared = %v, want both [%s]", updated.TagIDs, updated.SharedTagIDs, work.ID)
	}

	// Simulate an informational shared-tag lookup failure after the atomic write.
	if _, err := e.DB.DB.Exec("DROP TABLE tag_share_links"); err != nil {
		t.Fatalf("drop tag_share_links: %v", err)
	}

	rec = e.putNote(alice, created.ID, map[string]any{"revision": updated.Revision, "body": "v3"}, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("body-only save with tag share lookup failure: %d %s, want 200", rec.Code, rec.Body.String())
	}
	fallback := decodeJSON[noteJSON](t, rec)
	if fallback.Body != "v3" || fallback.Revision != updated.Revision+1 {
		t.Fatalf("fallback response = body %q revision %d, want v3 revision %d", fallback.Body, fallback.Revision, updated.Revision+1)
	}
	if !sameStrings(fallback.TagIDs, []string{work.ID}) {
		t.Fatalf("fallback tagIds = %v, want live [%s]", fallback.TagIDs, work.ID)
	}
	if fallback.SharedTagIDs == nil || len(fallback.SharedTagIDs) != 0 {
		t.Fatalf("fallback sharedTagIds = %#v, want empty non-nil slice", fallback.SharedTagIDs)
	}
	if doc := readNoteDoc(e, alice, created.ID); doc.Body != "v3" {
		t.Fatalf("committed note body = %q, want v3", doc.Body)
	}

	// Reads stay fail-closed on tag information lookup errors.
	rec = serveAs(e, alice, http.MethodGet, "/api/notes/"+created.ID)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("GET note with tag share lookup failure: %d %s, want 500", rec.Code, rec.Body.String())
	}
}
