package httpapi_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"notebook/internal/httpapi"
	"notebook/internal/store"
)

type exposureTagBody struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Lifetimes []string `json:"lifetimes"`
}

type exposureErrorBody struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	Confirmation string            `json:"confirmation"`
	Tags         []exposureTagBody `json:"tags"`
}

func requireExposure(t *testing.T, rec *httptest.ResponseRecorder) exposureErrorBody {
	t.Helper()
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d %s, want 409 exposure confirmation", rec.Code, rec.Body.String())
	}
	body := decodeJSON[exposureErrorBody](t, rec)
	if body.Error.Code != "tag_exposure_confirmation_required" {
		t.Fatalf("error code = %q, want tag_exposure_confirmation_required", body.Error.Code)
	}
	if body.Confirmation == "" {
		t.Fatal("exposure conflict has empty confirmation")
	}
	return body
}

func exposureTagByID(t *testing.T, body exposureErrorBody) map[string]exposureTagBody {
	t.Helper()
	out := make(map[string]exposureTagBody, len(body.Tags))
	for _, tag := range body.Tags {
		if _, dup := out[tag.ID]; dup {
			t.Fatalf("duplicate exposure tag %q", tag.ID)
		}
		out[tag.ID] = tag
	}
	return out
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// noteTagIDsOf reads the authoritative tag links for one note from the store.
func noteTagIDsOf(t *testing.T, e *testEnv, u store.User, noteID string) []string {
	t.Helper()
	ids, err := e.DB.NoteTagIDs(context.Background(), u.ID, noteID)
	if err != nil {
		t.Fatalf("note tag ids for %s: %v", noteID, err)
	}
	return ids
}

func (e *testEnv) postNote(u store.User, payload map[string]any, confirmation string) *httptest.ResponseRecorder {
	e.T.Helper()
	if confirmation == "" {
		return serveAs(e, u, http.MethodPost, "/api/notes", jsonBody(e.T, payload))
	}
	return serveAsWithHeader(e, u, http.MethodPost, "/api/notes", "X-Tag-Exposure-Confirmation", confirmation, jsonBody(e.T, payload))
}

func (e *testEnv) putNote(u store.User, noteID string, payload map[string]any, confirmation string) *httptest.ResponseRecorder {
	e.T.Helper()
	if confirmation == "" {
		return serveAs(e, u, http.MethodPut, "/api/notes/"+noteID, jsonBody(e.T, payload))
	}
	return serveAsWithHeader(e, u, http.MethodPut, "/api/notes/"+noteID, "X-Tag-Exposure-Confirmation", confirmation, jsonBody(e.T, payload))
}

func (e *testEnv) createNoteWithTags(u store.User, title, body string, tagIDs []string) noteJSON {
	e.T.Helper()
	payload := map[string]any{"title": title, "body": body, "tagIds": tagIDs}
	rec := e.postNote(u, payload, "")
	if rec.Code == http.StatusConflict {
		conflict := requireExposure(e.T, rec)
		rec = e.postNote(u, payload, conflict.Confirmation)
	}
	if rec.Code != http.StatusCreated {
		e.T.Fatalf("create note with tags: %d %s", rec.Code, rec.Body.String())
	}
	return decodeJSON[noteJSON](e.T, rec)
}

func (e *testEnv) updateNoteWithTags(u store.User, noteID string, rev int, body string, tagIDs []string) noteJSON {
	e.T.Helper()
	payload := map[string]any{"revision": rev, "body": body, "tagIds": tagIDs}
	rec := e.putNote(u, noteID, payload, "")
	if rec.Code == http.StatusConflict {
		conflict := requireExposure(e.T, rec)
		rec = e.putNote(u, noteID, payload, conflict.Confirmation)
	}
	if rec.Code != http.StatusOK {
		e.T.Fatalf("update note with tags: %d %s", rec.Code, rec.Body.String())
	}
	return decodeJSON[noteJSON](e.T, rec)
}

func TestTagExposureConfirmation(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw-alice", store.RoleUser)
	bob := e.newUser("bob", "pw-bob", store.RoleUser)
	alpha := e.createTagAPI(alice, "Alpha")
	beta := e.createTagAPI(alice, "Beta")
	plain := e.createTagAPI(alice, "Plain")
	bobTag := e.createTagAPI(bob, "BobTag")

	e.createTagShare(alice, alpha.ID, "30m")
	e.createTagShare(alice, beta.ID, "long")
	e.createTagShare(bob, bobTag.ID, "30m")

	t.Run("create", func(t *testing.T) {
		payload := map[string]any{"title": "New", "body": "content", "tagIds": []string{alpha.ID, beta.ID}}
		rec := e.postNote(alice, payload, "")
		conflict := requireExposure(t, rec)
		tags := exposureTagByID(t, conflict)
		if len(tags) != 2 {
			t.Fatalf("exposure tags = %+v, want alpha and beta", conflict.Tags)
		}
		if got := tags[alpha.ID]; got.Name != "Alpha" || !sameStrings(got.Lifetimes, []string{"30m"}) {
			t.Fatalf("alpha exposure = %+v", got)
		}
		if got := tags[beta.ID]; got.Name != "Beta" || !sameStrings(got.Lifetimes, []string{"long"}) {
			t.Fatalf("beta exposure = %+v", got)
		}
		// A rejected create must not write a note file or index row.
		if notes := e.listNotesAPI(alice, "/api/notes"); len(notes) != 0 {
			t.Fatalf("notes after rejected create = %+v", notes)
		}

		// Retrying with different content rejects the old challenge and binds
		// the confirmation to what was actually submitted.
		changed := map[string]any{"title": "New", "body": "changed", "tagIds": []string{alpha.ID, beta.ID}}
		rec = e.postNote(alice, changed, conflict.Confirmation)
		conflict2 := requireExposure(t, rec)
		if conflict2.Confirmation == conflict.Confirmation {
			t.Fatal("confirmation token was reused across challenges")
		}
		if notes := e.listNotesAPI(alice, "/api/notes"); len(notes) != 0 {
			t.Fatalf("notes after mismatched create = %+v", notes)
		}
		rec = e.postNote(alice, changed, conflict2.Confirmation)
		if rec.Code != http.StatusCreated {
			t.Fatalf("confirmed create: %d %s", rec.Code, rec.Body.String())
		}
		created := decodeJSON[noteJSON](t, rec)
		if created.Title != "New" || created.Body != "changed" {
			t.Fatalf("created note = %+v", created)
		}
		if !sameStrings(sortedIDs(created.TagIDs), sortedIDs([]string{alpha.ID, beta.ID})) {
			t.Fatalf("created tagIds = %v", created.TagIDs)
		}
		if !sameStrings(sortedIDs(created.SharedTagIDs), sortedIDs([]string{alpha.ID, beta.ID})) {
			t.Fatalf("created sharedTagIds = %v", created.SharedTagIDs)
		}

		// The challenge is one-shot: reusing a consumed confirmation prompts again.
		rec = e.postNote(alice, changed, conflict2.Confirmation)
		again := requireExposure(t, rec)
		if again.Confirmation == conflict2.Confirmation {
			t.Fatal("consumed confirmation was accepted again")
		}
		if notes := e.listNotesAPI(alice, "/api/notes"); len(notes) != 1 {
			t.Fatalf("notes after consumed confirmation = %+v", notes)
		}
	})

	t.Run("confirmation binds the new tag set", func(t *testing.T) {
		payload := map[string]any{"title": "Bound", "body": "content", "tagIds": []string{alpha.ID}}
		conflict := requireExposure(t, e.postNote(alice, payload, ""))
		// Same title, body, and operation, but a different tag set: the old
		// confirmation bound the previous set and must not authorize this one.
		wider := map[string]any{"title": "Bound", "body": "content", "tagIds": []string{alpha.ID, beta.ID}}
		rec := e.postNote(alice, wider, conflict.Confirmation)
		next := requireExposure(t, rec)
		if next.Confirmation == conflict.Confirmation {
			t.Fatal("confirmation for the old tag set authorized a different tag set")
		}
		rec = e.postNote(alice, wider, next.Confirmation)
		if rec.Code != http.StatusCreated {
			t.Fatalf("confirmed wider create: %d %s", rec.Code, rec.Body.String())
		}
		created := decodeJSON[noteJSON](t, rec)
		if !sameStrings(sortedIDs(created.TagIDs), sortedIDs([]string{alpha.ID, beta.ID})) {
			t.Fatalf("created tagIds = %v", created.TagIDs)
		}
	})

	t.Run("update", func(t *testing.T) {
		note := e.createNote(alice, "Update", "v1")
		payload := map[string]any{"revision": 1, "body": "v2", "tagIds": []string{alpha.ID}}
		rec := e.putNote(alice, note.ID, payload, "")
		conflict := requireExposure(t, rec)
		tags := exposureTagByID(t, conflict)
		if got := tags[alpha.ID]; got.Name != "Alpha" || !sameStrings(got.Lifetimes, []string{"30m"}) {
			t.Fatalf("alpha exposure = %+v", got)
		}
		if doc := readNoteDoc(e, alice, note.ID); doc.Body != "v1" || doc.Front.Revision != 1 || len(noteTagIDsOf(t, e, alice, note.ID)) != 0 {
			t.Fatalf("rejected update changed file: %+v", doc)
		}

		// Body mismatch rejects the confirmation.
		mismatch := map[string]any{"revision": 1, "body": "v3", "tagIds": []string{alpha.ID}}
		requireExposure(t, e.putNote(alice, note.ID, mismatch, conflict.Confirmation))

		// Unknown confirmation header re-prompts.
		unknown := requireExposure(t, e.putNote(alice, note.ID, payload, "bogus-confirmation"))
		if unknown.Confirmation == "bogus-confirmation" {
			t.Fatal("server echoed the bogus confirmation")
		}

		// Operation mismatch: a create challenge cannot authorize an update.
		createPayload := map[string]any{"title": "CrossOp", "body": "x", "tagIds": []string{beta.ID}}
		createConflict := requireExposure(t, e.postNote(alice, createPayload, ""))
		requireExposure(t, e.putNote(alice, note.ID, map[string]any{
			"revision": 1, "body": "v2", "tagIds": []string{beta.ID},
		}, createConflict.Confirmation))

		// Target mismatch: a confirmation for note one cannot update note two,
		// even when both notes have the same revision and submitted content.
		note2 := e.createNote(alice, "Update", "v1")
		targetConflict := requireExposure(t, e.putNote(alice, note.ID, payload, ""))
		requireExposure(t, e.putNote(alice, note2.ID, payload, targetConflict.Confirmation))
		if doc := readNoteDoc(e, alice, note2.ID); doc.Body != "v1" || len(noteTagIDsOf(t, e, alice, note2.ID)) != 0 {
			t.Fatalf("target mismatch changed note two: %+v", doc)
		}

		// Actor mismatch: Alice's confirmation cannot authorize Bob's request.
		bobNote := e.createNote(bob, "Bob", "b1")
		bobPayload := map[string]any{"revision": 1, "body": "b2", "tagIds": []string{bobTag.ID}}
		bobConflict := requireExposure(t, e.putNote(bob, bobNote.ID, bobPayload, ""))
		requireExposure(t, e.putNote(bob, bobNote.ID, bobPayload, targetConflict.Confirmation))
		if doc := readNoteDoc(e, bob, bobNote.ID); doc.Body != "b1" || len(noteTagIDsOf(t, e, bob, bobNote.ID)) != 0 {
			t.Fatalf("actor mismatch changed bob's note: %+v", doc)
		}
		rec = e.putNote(bob, bobNote.ID, bobPayload, bobConflict.Confirmation)
		if rec.Code != http.StatusOK {
			t.Fatalf("bob confirmed update: %d %s", rec.Code, rec.Body.String())
		}

		// Revision mismatch: a body-only save moves the base revision.
		note3 := e.createNote(alice, "Rev", "v1")
		revConflict := requireExposure(t, e.putNote(alice, note3.ID, map[string]any{
			"revision": 1, "body": "v2", "tagIds": []string{alpha.ID},
		}, ""))
		rec = e.putNote(alice, note3.ID, map[string]any{"revision": 1, "body": "v1.5"}, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("body-only save: %d %s", rec.Code, rec.Body.String())
		}
		requireExposure(t, e.putNote(alice, note3.ID, map[string]any{
			"revision": 2, "body": "v2", "tagIds": []string{alpha.ID},
		}, revConflict.Confirmation))
		if doc := readNoteDoc(e, alice, note3.ID); doc.Body != "v1.5" || len(noteTagIDsOf(t, e, alice, note3.ID)) != 0 {
			t.Fatalf("revision mismatch changed note: %+v", doc)
		}

		// The original confirmation still works for the original target, and
		// after success the tag is saved and reported as shared.
		rec = e.putNote(alice, note.ID, payload, targetConflict.Confirmation)
		if rec.Code != http.StatusOK {
			t.Fatalf("confirmed update: %d %s", rec.Code, rec.Body.String())
		}
		updated := decodeJSON[noteJSON](t, rec)
		if updated.Revision != 2 || updated.Body != "v2" || !sameStrings(updated.TagIDs, []string{alpha.ID}) {
			t.Fatalf("updated note = %+v", updated)
		}
		if !sameStrings(updated.SharedTagIDs, []string{alpha.ID}) {
			t.Fatalf("updated sharedTagIds = %v", updated.SharedTagIDs)
		}

		// Normal saves of existing members never prompt: omitted tagIds,
		// identical explicit tagIds, adding an unshared tag, and removing.
		rec = e.putNote(alice, note.ID, map[string]any{"revision": 2, "body": "v3"}, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("body-only save of shared note: %d %s", rec.Code, rec.Body.String())
		}
		bodyOnly := decodeJSON[noteJSON](t, rec)
		if !sameStrings(bodyOnly.TagIDs, []string{alpha.ID}) || !sameStrings(bodyOnly.SharedTagIDs, []string{alpha.ID}) {
			t.Fatalf("body-only save lost tags: %+v", bodyOnly)
		}
		rec = e.putNote(alice, note.ID, map[string]any{"revision": 3, "body": "v4", "tagIds": []string{alpha.ID}}, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("same-tags save: %d %s", rec.Code, rec.Body.String())
		}
		rec = e.putNote(alice, note.ID, map[string]any{"revision": 4, "body": "v5", "tagIds": []string{alpha.ID, plain.ID}}, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("add unshared tag: %d %s", rec.Code, rec.Body.String())
		}
		withPlain := decodeJSON[noteJSON](t, rec)
		if !sameStrings(sortedIDs(withPlain.TagIDs), sortedIDs([]string{alpha.ID, plain.ID})) {
			t.Fatalf("tags after adding plain = %v", withPlain.TagIDs)
		}
		rec = e.putNote(alice, note.ID, map[string]any{"revision": 5, "body": "v6", "tagIds": []string{plain.ID}}, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("remove shared tag: %d %s", rec.Code, rec.Body.String())
		}
		removed := decodeJSON[noteJSON](t, rec)
		if !sameStrings(removed.TagIDs, []string{plain.ID}) || len(removed.SharedTagIDs) != 0 {
			t.Fatalf("note after removing shared tag = %+v", removed)
		}

		// A forced overwrite that needs exposure confirmation must reject
		// before writing the conflict backup copy.
		forceTag := e.createTagAPI(alice, "ForceShared")
		e.createTagShare(alice, forceTag.ID, "long")
		forceNote := e.createNote(alice, "Force", "f1")
		rec = serveAs(e, alice, http.MethodPut, "/api/notes/"+forceNote.ID+"?force=1",
			jsonBody(e.T, map[string]any{
				"revision": 99, "body": "f2", "tagIds": []string{forceTag.ID},
			}))
		requireExposure(t, rec)
		copies, err := filepath.Glob(filepath.Join(noteDirOf(e, alice, forceNote.ID), "note.conflict-*.md"))
		if err != nil {
			t.Fatalf("glob conflict copies: %v", err)
		}
		if len(copies) != 0 {
			t.Fatalf("rejected forced overwrite wrote conflict copies: %v", copies)
		}
		if doc := readNoteDoc(e, alice, forceNote.ID); doc.Body != "f1" || len(noteTagIDsOf(t, e, alice, forceNote.ID)) != 0 {
			t.Fatalf("rejected forced overwrite changed note: %+v", doc)
		}
	})

	t.Run("multi-tag and newly exposed only", func(t *testing.T) {
		note := e.createNote(alice, "Multi", "m1")
		payload := map[string]any{"revision": 1, "body": "m2", "tagIds": []string{alpha.ID, beta.ID}}
		rec := e.putNote(alice, note.ID, payload, "")
		conflict := requireExposure(t, rec)
		if len(conflict.Tags) != 2 {
			t.Fatalf("multi-tag exposure = %+v, want two tags", conflict.Tags)
		}
		rec = e.putNote(alice, note.ID, payload, conflict.Confirmation)
		if rec.Code != http.StatusOK {
			t.Fatalf("multi-tag confirmed update: %d %s", rec.Code, rec.Body.String())
		}

		// Once both shared tags are saved members, a later save adds only the
		// newly exposed tag to the prompt.
		gamma := e.createTagAPI(alice, "Gamma")
		e.createTagShare(alice, gamma.ID, "30m")
		rec = e.putNote(alice, note.ID, map[string]any{
			"revision": 2, "body": "m3", "tagIds": []string{alpha.ID, beta.ID, gamma.ID},
		}, "")
		conflict = requireExposure(t, rec)
		if len(conflict.Tags) != 1 || conflict.Tags[0].ID != gamma.ID || conflict.Tags[0].Name != "Gamma" {
			t.Fatalf("newly exposed exposure = %+v, want only gamma", conflict.Tags)
		}
		// Adding a new shared link on an already-saved member does not prompt
		// a tag change, because the note's own save does not newly expose it.
		e.createTagShare(alice, plain.ID, "long")
		rec = e.putNote(alice, note.ID, map[string]any{
			"revision": 2, "body": "m3", "tagIds": []string{alpha.ID, beta.ID, plain.ID},
		}, "")
		conflict = requireExposure(t, rec)
		if len(conflict.Tags) != 1 || conflict.Tags[0].ID != plain.ID {
			t.Fatalf("adding plain exposure = %+v, want only plain", conflict.Tags)
		}
	})

	t.Run("new long link re-prompts", func(t *testing.T) {
		tag := e.createTagAPI(alice, "Grow")
		e.createTagShare(alice, tag.ID, "30m")
		note := e.createNote(alice, "Grow", "g1")
		payload := map[string]any{"revision": 1, "body": "g2", "tagIds": []string{tag.ID}}
		conflict := requireExposure(t, e.putNote(alice, note.ID, payload, ""))
		if got := exposureTagByID(t, conflict)[tag.ID]; !sameStrings(got.Lifetimes, []string{"30m"}) {
			t.Fatalf("grow exposure = %+v", got)
		}
		e.createTagShare(alice, tag.ID, "long")
		// The old confirmation bound the old link set; the new long link
		// changes the scope and must re-prompt.
		next := requireExposure(t, e.putNote(alice, note.ID, payload, conflict.Confirmation))
		if next.Confirmation == conflict.Confirmation {
			t.Fatal("new long link reused the old confirmation")
		}
		if got := exposureTagByID(t, next)[tag.ID]; !sameStrings(got.Lifetimes, []string{"30m", "long"}) {
			t.Fatalf("grow re-prompt exposure = %+v, want 30m and long", got)
		}
		if doc := readNoteDoc(e, alice, note.ID); doc.Body != "g1" || len(noteTagIDsOf(t, e, alice, note.ID)) != 0 {
			t.Fatalf("re-prompted update changed file: %+v", doc)
		}
		rec := e.putNote(alice, note.ID, payload, next.Confirmation)
		if rec.Code != http.StatusOK {
			t.Fatalf("confirmed grow update: %d %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("expiry and revoke allow continuation", func(t *testing.T) {
		// Revoking the only link shrinks scope to nothing; the old confirmation
		// still matches because every remaining active link was in its set.
		tag := e.createTagAPI(alice, "Shrink")
		link := e.createTagShare(alice, tag.ID, "30m")
		note := e.createNote(alice, "Shrink", "s1")
		payload := map[string]any{"revision": 1, "body": "s2", "tagIds": []string{tag.ID}}
		conflict := requireExposure(t, e.putNote(alice, note.ID, payload, ""))
		e.revokeTagShare(alice, tag.ID, link.ID)
		rec := e.putNote(alice, note.ID, payload, conflict.Confirmation)
		if rec.Code != http.StatusOK {
			t.Fatalf("update after revoke: %d %s", rec.Code, rec.Body.String())
		}

		// Revoking one of two links also allows continuation.
		tag2 := e.createTagAPI(alice, "Shrink2")
		l1 := e.createTagShare(alice, tag2.ID, "30m")
		e.createTagShare(alice, tag2.ID, "30m")
		note2 := e.createNote(alice, "Shrink2", "t1")
		payload2 := map[string]any{"revision": 1, "body": "t2", "tagIds": []string{tag2.ID}}
		conflict2 := requireExposure(t, e.putNote(alice, note2.ID, payload2, ""))
		e.revokeTagShare(alice, tag2.ID, l1.ID)
		rec = e.putNote(alice, note2.ID, payload2, conflict2.Confirmation)
		if rec.Code != http.StatusOK {
			t.Fatalf("update after partial revoke: %d %s", rec.Code, rec.Body.String())
		}

		// Expiry shrinks scope the same way.
		tag3 := e.createTagAPI(alice, "Expire")
		e.createTagShare(alice, tag3.ID, "30m")
		note3 := e.createNote(alice, "Expire", "e1")
		payload3 := map[string]any{"revision": 1, "body": "e2", "tagIds": []string{tag3.ID}}
		conflict3 := requireExposure(t, e.putNote(alice, note3.ID, payload3, ""))
		if _, err := e.DB.DB.Exec("UPDATE tag_share_links SET expires_at = $1 WHERE tag_id = $2",
			time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), tag3.ID); err != nil {
			t.Fatalf("expire link: %v", err)
		}
		rec = e.putNote(alice, note3.ID, payload3, conflict3.Confirmation)
		if rec.Code != http.StatusOK {
			t.Fatalf("update after expiry: %d %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("restore", func(t *testing.T) {
		// A note that becomes public again on restore requires confirmation,
		// checked before the trash directory moves.
		note := e.createNoteWithTags(alice, "Restore", "r1", []string{alpha.ID})
		if rec := serveAs(e, alice, http.MethodDelete, "/api/notes/"+note.ID); rec.Code != http.StatusNoContent {
			t.Fatalf("delete note: %d %s", rec.Code, rec.Body.String())
		}
		trashDir := trashDirOf(e, alice, note.ID)
		liveDir := noteDirOf(e, alice, note.ID)
		if _, err := os.Stat(trashDir); err != nil {
			t.Fatalf("trash dir missing after delete: %v", err)
		}
		rec := serveAs(e, alice, http.MethodPost, "/api/notes/"+note.ID+"/restore")
		conflict := requireExposure(t, rec)
		tags := exposureTagByID(t, conflict)
		if got := tags[alpha.ID]; got.Name != "Alpha" || !sameStrings(got.Lifetimes, []string{"30m"}) {
			t.Fatalf("restore exposure = %+v", got)
		}
		if _, err := os.Stat(trashDir); err != nil {
			t.Fatalf("rejected restore moved trash dir: %v", err)
		}
		if _, err := os.Stat(liveDir); !os.IsNotExist(err) {
			t.Fatalf("rejected restore created live dir: %v", err)
		}
		if rec := serveAs(e, alice, http.MethodGet, "/api/notes/"+note.ID); rec.Code != http.StatusNotFound {
			t.Fatalf("rejected restore made note readable: %d", rec.Code)
		}
		rec = serveAsWithHeader(e, alice, http.MethodPost, "/api/notes/"+note.ID+"/restore",
			"X-Tag-Exposure-Confirmation", conflict.Confirmation)
		if rec.Code != http.StatusCreated {
			t.Fatalf("confirmed restore: %d %s", rec.Code, rec.Body.String())
		}
		restored := decodeJSON[noteJSON](t, rec)
		if restored.DeletedAt != nil || !sameStrings(restored.TagIDs, []string{alpha.ID}) ||
			!sameStrings(restored.SharedTagIDs, []string{alpha.ID}) {
			t.Fatalf("restored note = %+v", restored)
		}
		if _, err := os.Stat(liveDir); err != nil {
			t.Fatalf("confirmed restore missing live dir: %v", err)
		}

		// Restoring a note whose saved tags have no active link needs no prompt.
		unshared := e.createTagAPI(alice, "Unshared")
		plainNote := e.createNoteWithTags(alice, "PlainRestore", "p1", []string{unshared.ID})
		if rec := serveAs(e, alice, http.MethodDelete, "/api/notes/"+plainNote.ID); rec.Code != http.StatusNoContent {
			t.Fatalf("delete plain note: %d %s", rec.Code, rec.Body.String())
		}
		rec = serveAs(e, alice, http.MethodPost, "/api/notes/"+plainNote.ID+"/restore")
		if rec.Code != http.StatusCreated {
			t.Fatalf("restore plain note: %d %s", rec.Code, rec.Body.String())
		}

		// A link created while the note sits in trash also triggers restore
		// confirmation for that tag.
		trashed := e.createNoteWithTags(alice, "Trashed", "q1", []string{unshared.ID})
		if rec := serveAs(e, alice, http.MethodDelete, "/api/notes/"+trashed.ID); rec.Code != http.StatusNoContent {
			t.Fatalf("delete trashed note: %d %s", rec.Code, rec.Body.String())
		}
		e.createTagShare(alice, unshared.ID, "30m")
		conflict = requireExposure(t, serveAs(e, alice, http.MethodPost, "/api/notes/"+trashed.ID+"/restore"))
		if got := exposureTagByID(t, conflict)[unshared.ID]; got.Name != "Unshared" || !sameStrings(got.Lifetimes, []string{"30m"}) {
			t.Fatalf("trashed restore exposure = %+v", got)
		}
		if rec := serveAsWithHeader(e, alice, http.MethodPost, "/api/notes/"+trashed.ID+"/restore",
			"X-Tag-Exposure-Confirmation", conflict.Confirmation); rec.Code != http.StatusCreated {
			t.Fatalf("confirmed trashed restore: %d %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("deterministic competing operations", func(t *testing.T) {
		// Link creation holds the account lock while its database work blocks,
		// so a note tag add must wait and then see the new link and prompt.
		linkFirstTag := e.createTagAPI(alice, "LinkFirst")
		linkFirstNote := e.createNote(alice, "LinkFirst", "v1")
		cookie := sessionCookieFor(e, alice)
		linkReq := newRequest(e, http.MethodPost, "/api/tags/"+linkFirstTag.ID+"/shares",
			jsonBody(e.T, map[string]any{"lifetime": "long"}))
		linkReq.AddCookie(cookie)
		addReq := newRequest(e, http.MethodPut, "/api/notes/"+linkFirstNote.ID,
			jsonBody(e.T, map[string]any{"revision": 1, "body": "v2", "tagIds": []string{linkFirstTag.ID}}))
		addReq.AddCookie(cookie)

		// A second connection holds an exclusive table lock on tag_share_links.
		// Session reads still succeed, so the link request reaches the account
		// lock and then blocks on its insert; the add request waits on the
		// account lock.
		ctx := context.Background()
		conn, err := e.DB.Conn(ctx)
		if err != nil {
			t.Fatalf("acquire writer lock connection: %v", err)
		}
		defer conn.Close()
		if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
			t.Fatalf("begin: %v", err)
		}
		if _, err := conn.ExecContext(ctx, "LOCK TABLE tag_share_links IN ACCESS EXCLUSIVE MODE"); err != nil {
			t.Fatalf("lock tag_share_links: %v", err)
		}
		defer conn.ExecContext(ctx, "ROLLBACK")

		linkRec := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			rec := httptest.NewRecorder()
			e.S.ServeHTTP(rec, linkReq)
			linkRec <- rec
		}()
		waitAccountLockHeld(t, httpapi.AccountMutexForTest(e.S, alice.ID))

		addRec := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			rec := httptest.NewRecorder()
			e.S.ServeHTTP(rec, addReq)
			addRec <- rec
		}()
		if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
			t.Fatalf("release writer lock: %v", err)
		}
		if got := <-linkRec; got.Code != http.StatusCreated {
			t.Fatalf("link creation while note add waits: %d %s", got.Code, got.Body.String())
		}
		requireExposure(t, <-addRec)
		if doc := readNoteDoc(e, alice, linkFirstNote.ID); doc.Body != "v1" || len(noteTagIDsOf(t, e, alice, linkFirstNote.ID)) != 0 {
			t.Fatalf("prompted note add changed file: %+v", doc)
		}

		// A note tag add that gets the account lock first blocks on the note
		// lock; link creation must wait, and the add completes without a prompt
		// because no link exists yet when its exposure check runs.
		noteFirstTag := e.createTagAPI(alice, "NoteFirst")
		noteFirstNote := e.createNote(alice, "NoteFirst", "v1")
		cookie = sessionCookieFor(e, alice)
		updateReq := newRequest(e, http.MethodPut, "/api/notes/"+noteFirstNote.ID,
			jsonBody(e.T, map[string]any{"revision": 1, "body": "v2", "tagIds": []string{noteFirstTag.ID}}))
		updateReq.AddCookie(cookie)
		createReq := newRequest(e, http.MethodPost, "/api/tags/"+noteFirstTag.ID+"/shares",
			jsonBody(e.T, map[string]any{"lifetime": "long"}))
		createReq.AddCookie(cookie)

		unlockNote := httpapi.NoteLockForTest(e.S, noteFirstNote.ID)
		unlocked := false
		defer func() {
			if !unlocked {
				unlockNote()
			}
		}()
		updateRec := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			rec := httptest.NewRecorder()
			e.S.ServeHTTP(rec, updateReq)
			updateRec <- rec
		}()
		waitAccountLockHeld(t, httpapi.AccountMutexForTest(e.S, alice.ID))

		createRec := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			rec := httptest.NewRecorder()
			e.S.ServeHTTP(rec, createReq)
			createRec <- rec
		}()
		unlockNote()
		unlocked = true
		if got := <-updateRec; got.Code != http.StatusOK {
			t.Fatalf("note add while link waits: %d %s", got.Code, got.Body.String())
		}
		if got := <-createRec; got.Code != http.StatusCreated {
			t.Fatalf("link creation after note add: %d %s", got.Code, got.Body.String())
		}
		doc := readNoteDoc(e, alice, noteFirstNote.ID)
		if doc.Body != "v2" || !sameStrings(noteTagIDsOf(t, e, alice, noteFirstNote.ID), []string{noteFirstTag.ID}) {
			t.Fatalf("note after ordered add: %+v", doc)
		}
		if shares := e.listTagShares(alice, noteFirstTag.ID); len(shares) != 1 {
			t.Fatalf("shares after ordered add = %+v, want one", shares)
		}
	})
}

func TestTagWriteFailureReturnsServerError(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw-alice", store.RoleUser)
	tag := e.createTagAPI(alice, "WriteFail")
	other := e.createTagAPI(alice, "WriteOther")
	ctx := context.Background()

	// Seed one tagged note before the failure trigger exists, so a failed tag
	// change can prove the existing links roll back.
	rec := e.postNote(alice, map[string]any{
		"title": "Existing", "body": "v1", "tagIds": []string{tag.ID},
	}, "")
	if rec.Code != http.StatusCreated {
		t.Fatalf("seed tagged note = %d %s", rec.Code, rec.Body.String())
	}
	seeded := decodeJSON[noteJSON](t, rec)
	if ids := noteTagIDsOf(t, e, alice, seeded.ID); len(ids) != 1 || ids[0] != tag.ID {
		t.Fatalf("seeded links = %v, want [%s]", ids, tag.ID)
	}

	if _, err := e.DB.DB.ExecContext(ctx, `
		CREATE FUNCTION fail_note_tags_write() RETURNS trigger AS $$
		BEGIN RAISE EXCEPTION 'injected note_tags write failure'; END;
		$$ LANGUAGE plpgsql`); err != nil {
		t.Fatalf("create failure function: %v", err)
	}
	if _, err := e.DB.DB.ExecContext(ctx, `
		CREATE TRIGGER fail_note_tags_write
		BEFORE INSERT ON note_tags
		FOR EACH ROW EXECUTE FUNCTION fail_note_tags_write()`); err != nil {
		t.Fatalf("create failure trigger: %v", err)
	}

	t.Run("create", func(t *testing.T) {
		rec := e.postNote(alice, map[string]any{
			"title": "Fail create", "body": "body", "tagIds": []string{tag.ID},
		}, "")
		if rec.Code/100 != 5 {
			t.Fatalf("tag-bearing create with failed link write = %d %s, want 5xx", rec.Code, rec.Body.String())
		}
		if names := readDirNames(t, filepath.Join(e.Dir, "notes", alice.ID)); len(names) != 1 {
			t.Fatalf("failed create left note dirs: %v, want only the seeded note", names)
		}
		var count int
		if err := e.DB.DB.QueryRowContext(ctx, "SELECT count(*) FROM notes WHERE user_id = $1", alice.ID).Scan(&count); err != nil {
			t.Fatalf("count notes: %v", err)
		}
		if count != 1 {
			t.Fatalf("failed create left %d note rows, want only the seeded one", count)
		}
	})

	t.Run("update", func(t *testing.T) {
		rec := e.putNote(alice, seeded.ID, map[string]any{
			"revision": 1, "body": "v2", "tagIds": []string{other.ID},
		}, "")
		if rec.Code/100 != 5 {
			t.Fatalf("tag-bearing update with failed link write = %d %s, want 5xx", rec.Code, rec.Body.String())
		}
		doc := readNoteDoc(e, alice, seeded.ID)
		if doc.Body != "v2" || doc.Front.Revision != 2 {
			t.Fatalf("failed update file = %+v, want saved v2", doc)
		}
		if ids := noteTagIDsOf(t, e, alice, seeded.ID); len(ids) != 1 || ids[0] != tag.ID {
			t.Fatalf("failed update links = %v, want the original [%s]", ids, tag.ID)
		}
		var revision int
		if err := e.DB.DB.QueryRowContext(ctx, "SELECT revision FROM notes WHERE id = $1", seeded.ID).Scan(&revision); err != nil {
			t.Fatalf("read note revision: %v", err)
		}
		if revision != 1 {
			t.Fatalf("failed update note row revision = %d, want 1 (rolled back)", revision)
		}
	})
}

func waitAccountLockHeld(t *testing.T, mu *sync.Mutex) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !mu.TryLock() {
			return
		}
		mu.Unlock()
		runtime.Gosched()
	}
	t.Fatal("timed out waiting for the account lock to be held")
}
