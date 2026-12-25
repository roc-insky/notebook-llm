package httpapi_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"slices"
	"sort"
	"strings"
	"testing"

	"notebook/internal/httpapi"
	"notebook/internal/note"
	"notebook/internal/store"
)

type tagJSON struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type tagListJSON struct {
	Items []tagJSON `json:"items"`
}

func (e *testEnv) createTagAPI(u store.User, name string) tagJSON {
	e.T.Helper()
	rec := serveAs(e, u, http.MethodPost, "/api/tags", jsonBody(e.T, map[string]any{"name": name}))
	if rec.Code != http.StatusCreated {
		e.T.Fatalf("create tag %q: %d %s", name, rec.Code, rec.Body.String())
	}
	return decodeJSON[tagJSON](e.T, rec)
}

func (e *testEnv) listTagsAPI(u store.User, query string) []tagJSON {
	e.T.Helper()
	target := "/api/tags"
	if query != "" {
		target += "?q=" + query
	}
	rec := serveAs(e, u, http.MethodGet, target)
	if rec.Code != http.StatusOK {
		e.T.Fatalf("list tags %q: %d %s", query, rec.Code, rec.Body.String())
	}
	return decodeJSON[tagListJSON](e.T, rec).Items
}

func (e *testEnv) listNotesAPI(u store.User, target string) []noteListItem {
	e.T.Helper()
	rec := serveAs(e, u, http.MethodGet, target)
	if rec.Code != http.StatusOK {
		e.T.Fatalf("list notes %s: %d %s", target, rec.Code, rec.Body.String())
	}
	return decodeJSON[noteListJSON](e.T, rec).Items
}

func sortedIDs(ids []string) []string {
	out := append([]string(nil), ids...)
	sort.Strings(out)
	if out == nil {
		out = []string{}
	}
	return out
}

func listIDs(items []noteListItem) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, item.ID)
	}
	sort.Strings(out)
	return out
}

func TestTagAPI(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	bob := e.newUser("bob", "pw", "")

	for _, tc := range []struct {
		method string
		target string
	}{
		{http.MethodGet, "/api/tags"},
		{http.MethodPost, "/api/tags"},
		{http.MethodGet, "/api/tags/01J2K3M4N5P6Q7R8S9T0V1W2X3"},
		{http.MethodPatch, "/api/tags/01J2K3M4N5P6Q7R8S9T0V1W2X3"},
		{http.MethodDelete, "/api/tags/01J2K3M4N5P6Q7R8S9T0V1W2X3"},
	} {
		rec := serve(e, newRequest(e, tc.method, tc.target))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("anonymous %s %s = %d, want 401", tc.method, tc.target, rec.Code)
		}
		if code, _ := decodeErrorBody(t, rec); code != "unauthorized" {
			t.Fatalf("anonymous %s %s code = %q, want unauthorized", tc.method, tc.target, code)
		}
	}

	work := e.createTagAPI(alice, "  Work  ")
	if work.ID == "" || work.Name != "Work" {
		t.Fatalf("created tag = %+v, want trimmed Work with id", work)
	}
	if got := e.listTagsAPI(alice, ""); len(got) != 1 || got[0] != work {
		t.Fatalf("list tags = %+v, want %+v", got, work)
	}
	if got := e.listTagsAPI(alice, "work"); len(got) != 1 || got[0] != work {
		t.Fatalf("list tags q=work = %+v, want %+v", got, work)
	}
	if got := e.listTagsAPI(alice, "WOR"); len(got) != 1 || got[0] != work {
		t.Fatalf("list tags q=WOR = %+v, want %+v", got, work)
	}
	if got := e.listTagsAPI(alice, "zzz"); len(got) != 0 {
		t.Fatalf("list tags q=zzz = %+v, want empty", got)
	}

	rec := serveAs(e, alice, http.MethodPost, "/api/tags", jsonBody(t, map[string]any{"name": " work "}))
	if rec.Code != http.StatusConflict {
		t.Fatalf("duplicate tag = %d %s, want 409", rec.Code, rec.Body.String())
	}
	if code, _ := decodeErrorBody(t, rec); code != "tag_exists" {
		t.Fatalf("duplicate tag code = %q, want tag_exists", code)
	}

	for _, name := range []string{"", "   ", strings.Repeat("x", 81)} {
		rec = serveAs(e, alice, http.MethodPost, "/api/tags", jsonBody(t, map[string]any{"name": name}))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid tag name %q = %d %s, want 400", name, rec.Code, rec.Body.String())
		}
		if code, _ := decodeErrorBody(t, rec); code != "invalid_name" {
			t.Fatalf("invalid tag name %q code = %q, want invalid_name", name, code)
		}
	}

	rec = serveAs(e, alice, http.MethodGet, "/api/tags/"+work.ID)
	if rec.Code != http.StatusOK || decodeJSON[tagJSON](t, rec) != work {
		t.Fatalf("get own tag = %d %s, want %+v", rec.Code, rec.Body.String(), work)
	}
	for _, tc := range []struct {
		method string
		body   string
	}{
		{http.MethodGet, ""},
		{http.MethodPatch, jsonBody(t, map[string]any{"name": "Hijacked"})},
		{http.MethodDelete, ""},
	} {
		rec = serveAs(e, bob, tc.method, "/api/tags/"+work.ID, tc.body)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("other's tag %s = %d %s, want 404", tc.method, rec.Code, rec.Body.String())
		}
		if code, _ := decodeErrorBody(t, rec); code != "not_found" {
			t.Fatalf("other's tag %s code = %q, want not_found", tc.method, code)
		}
	}

	home := e.createTagAPI(alice, "Home")
	rec = serveAs(e, alice, http.MethodPatch, "/api/tags/"+work.ID, jsonBody(t, map[string]any{"name": " Personal "}))
	if rec.Code != http.StatusOK {
		t.Fatalf("rename tag = %d %s, want 200", rec.Code, rec.Body.String())
	}
	renamed := decodeJSON[tagJSON](t, rec)
	if renamed.ID != work.ID || renamed.Name != "Personal" {
		t.Fatalf("renamed tag = %+v, want id %s name Personal", renamed, work.ID)
	}
	rec = serveAs(e, alice, http.MethodPatch, "/api/tags/"+work.ID, jsonBody(t, map[string]any{"name": "HOME"}))
	if rec.Code != http.StatusConflict {
		t.Fatalf("rename duplicate = %d %s, want 409", rec.Code, rec.Body.String())
	}
	rec = serveAs(e, alice, http.MethodPatch, "/api/tags/"+work.ID, jsonBody(t, map[string]any{"name": ""}))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("rename invalid = %d %s, want 400", rec.Code, rec.Body.String())
	}

	rec = serveAs(e, alice, http.MethodDelete, "/api/tags/"+work.ID)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete tag = %d %s, want 204", rec.Code, rec.Body.String())
	}
	rec = serveAs(e, alice, http.MethodGet, "/api/tags/"+work.ID)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("get deleted tag = %d %s, want 404", rec.Code, rec.Body.String())
	}
	rec = serveAs(e, alice, http.MethodDelete, "/api/tags/"+work.ID)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("delete missing tag = %d %s, want 404", rec.Code, rec.Body.String())
	}
	if got := e.listTagsAPI(alice, ""); len(got) != 1 || got[0] != home {
		t.Fatalf("list after delete = %+v, want only %+v", got, home)
	}

	rec = serveAs(e, alice, http.MethodPut, "/api/tags")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("PUT /api/tags = %d, want 405", rec.Code)
	}
	rec = serveAs(e, alice, http.MethodPut, "/api/tags/"+home.ID)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("PUT /api/tags/{id} = %d, want 405", rec.Code)
	}
}

func tagFixture(t *testing.T) (*testEnv, store.User, store.User, tagJSON, tagJSON, tagJSON) {
	t.Helper()
	e := newTestServer(t)
	alice := e.newUser("alice", "pw", "")
	bob := e.newUser("bob", "pw", "")
	work := e.createTagAPI(alice, "Work")
	home := e.createTagAPI(alice, "Home")
	bobTag := e.createTagAPI(bob, "Secret")
	return e, alice, bob, work, home, bobTag
}

func TestNoteTagAPI(t *testing.T) {
	t.Run("create and filter", func(t *testing.T) {
		e, alice, bob, work, home, bobTag := tagFixture(t)

		rec := serveAs(e, alice, http.MethodPost, "/api/notes", jsonBody(t, map[string]any{
			"title":  "tagged",
			"body":   "alpha",
			"tagIds": []string{work.ID, home.ID, work.ID},
		}))
		if rec.Code != http.StatusCreated {
			t.Fatalf("create tagged note = %d %s, want 201", rec.Code, rec.Body.String())
		}
		created := decodeJSON[noteJSON](t, rec)
		wantTags := sortedIDs([]string{work.ID, home.ID})
		if !slices.Equal(sortedIDs(created.TagIDs), wantTags) {
			t.Fatalf("created tagIds = %v, want %v", created.TagIDs, wantTags)
		}
		if stored := noteTagIDsOf(t, e, alice, created.ID); !slices.Equal(sortedIDs(stored), wantTags) {
			t.Fatalf("stored tagIds = %v, want %v", stored, wantTags)
		}
		raw, err := os.ReadFile(notePathOf(e, alice, created.ID))
		if err != nil {
			t.Fatalf("read created note: %v", err)
		}
		if bytes.Contains(raw, []byte("tagIds")) {
			t.Fatalf("created note file still carries tagIds:\n%s", raw)
		}

		rec = serveAs(e, alice, http.MethodGet, "/api/notes/"+created.ID)
		got := decodeJSON[noteJSON](t, rec)
		if rec.Code != http.StatusOK || !slices.Equal(sortedIDs(got.TagIDs), wantTags) {
			t.Fatalf("get tagged note = %d tagIds %v, want %v", rec.Code, got.TagIDs, wantTags)
		}

		items := e.listNotesAPI(alice, "/api/notes?tag="+work.ID)
		if !slices.Equal(listIDs(items), []string{created.ID}) {
			t.Fatalf("filter by work = %v, want [%s]", listIDs(items), created.ID)
		}
		if len(items) != 1 || !slices.Equal(sortedIDs(items[0].TagIDs), wantTags) {
			t.Fatalf("list item tagIds = %+v, want %v", items, wantTags)
		}

		other := e.createNote(alice, "untagged", "alpha")
		beta := serveAs(e, alice, http.MethodPost, "/api/notes", jsonBody(t, map[string]any{
			"title": "beta", "body": "beta", "tagIds": []string{work.ID},
		}))
		if beta.Code != http.StatusCreated {
			t.Fatalf("create beta note = %d %s", beta.Code, beta.Body.String())
		}
		betaNote := decodeJSON[noteJSON](t, beta)
		alphaHome := serveAs(e, alice, http.MethodPost, "/api/notes", jsonBody(t, map[string]any{
			"title": "alpha-home", "body": "alpha", "tagIds": []string{home.ID},
		}))
		if alphaHome.Code != http.StatusCreated {
			t.Fatalf("create alpha-home note = %d %s", alphaHome.Code, alphaHome.Body.String())
		}
		homeNote := decodeJSON[noteJSON](t, alphaHome)

		if got := listIDs(e.listNotesAPI(alice, "/api/notes?tag="+work.ID)); !slices.Equal(got, sortedIDs([]string{created.ID, betaNote.ID})) {
			t.Fatalf("filter tag=work = %v", got)
		}
		if got := listIDs(e.listNotesAPI(alice, "/api/notes?tag="+work.ID+"&q=alpha")); !slices.Equal(got, []string{created.ID}) {
			t.Fatalf("filter tag=work&q=alpha = %v, want [%s]", got, created.ID)
		}
		if got := listIDs(e.listNotesAPI(alice, "/api/notes?tag="+home.ID+"&q=alpha")); !slices.Equal(got, sortedIDs([]string{created.ID, homeNote.ID})) {
			t.Fatalf("filter tag=home&q=alpha = %v", got)
		}
		if got := listIDs(e.listNotesAPI(alice, "/api/notes?q=alpha")); !slices.Equal(got, sortedIDs([]string{created.ID, other.ID, homeNote.ID})) {
			t.Fatalf("filter q=alpha = %v", got)
		}

		for _, target := range []string{"/api/notes?tag=" + bobTag.ID, "/api/notes?tag=" + note.NewID()} {
			rec = serveAs(e, alice, http.MethodGet, target)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("filter %s = %d %s, want 404", target, rec.Code, rec.Body.String())
			}
			if code, _ := decodeErrorBody(t, rec); code != "not_found" {
				t.Fatalf("filter %s code = %q, want not_found", target, code)
			}
		}
		rec = serveAs(e, bob, http.MethodGet, "/api/notes?tag="+work.ID)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("other user's tag filter = %d %s, want 404", rec.Code, rec.Body.String())
		}

		for _, tagIDs := range []any{
			[]string{note.NewID()},
			[]string{bobTag.ID},
			nil,
			"not-an-array",
			[]any{"ok", 123},
			[]any{"ok", nil},
		} {
			rec = serveAs(e, alice, http.MethodPost, "/api/notes", jsonBody(t, map[string]any{
				"title": "rejected", "body": "body", "tagIds": tagIDs,
			}))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("create with tagIds %#v = %d %s, want 400", tagIDs, rec.Code, rec.Body.String())
			}
		}
		if got := e.listNotesAPI(alice, "/api/notes"); len(got) != 4 {
			t.Fatalf("rejected creates changed note count: %d, want 4", len(got))
		}
	})

	t.Run("preserve clear and orphan cleanup", func(t *testing.T) {
		e, alice, _, work, home, bobTag := tagFixture(t)

		rec := serveAs(e, alice, http.MethodPost, "/api/notes", jsonBody(t, map[string]any{
			"title": "tagged", "body": "alpha", "tagIds": []string{work.ID, home.ID},
		}))
		if rec.Code != http.StatusCreated {
			t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
		}
		created := decodeJSON[noteJSON](t, rec)
		wantTags := sortedIDs([]string{work.ID, home.ID})

		// Omitted tagIds keeps both the file tags and the derived membership.
		rec = serveAs(e, alice, http.MethodPut, "/api/notes/"+created.ID, jsonBody(t, map[string]any{
			"revision": created.Revision, "body": "alpha2",
		}))
		if rec.Code != http.StatusOK {
			t.Fatalf("omitted update = %d %s, want 200", rec.Code, rec.Body.String())
		}
		updated := decodeJSON[noteJSON](t, rec)
		if !slices.Equal(sortedIDs(updated.TagIDs), wantTags) || updated.Body != "alpha2" {
			t.Fatalf("omitted update = tagIds %v body %q", updated.TagIDs, updated.Body)
		}
		doc := readNoteDoc(e, alice, created.ID)
		stored := noteTagIDsOf(t, e, alice, created.ID)
		if !slices.Equal(sortedIDs(stored), wantTags) || doc.Body != "alpha2" {
			t.Fatalf("after omitted update = tagIds %v body %q", stored, doc.Body)
		}
		if got := listIDs(e.listNotesAPI(alice, "/api/notes?tag="+work.ID)); !slices.Equal(got, []string{created.ID}) {
			t.Fatalf("filter after omitted update = %v, want [%s]", got, created.ID)
		}
		if updated.Revision != created.Revision+1 {
			t.Fatalf("body save revision = %d, want %d", updated.Revision, created.Revision+1)
		}

		// A title-only save keeps the stored links and bumps the revision.
		rec = serveAs(e, alice, http.MethodPut, "/api/notes/"+created.ID, jsonBody(t, map[string]any{
			"revision": updated.Revision, "title": "retitled",
		}))
		if rec.Code != http.StatusOK {
			t.Fatalf("title update = %d %s, want 200", rec.Code, rec.Body.String())
		}
		retitled := decodeJSON[noteJSON](t, rec)
		if retitled.Title != "retitled" || retitled.Revision != updated.Revision+1 ||
			!slices.Equal(sortedIDs(retitled.TagIDs), wantTags) {
			t.Fatalf("title update = title %q revision %d tagIds %v", retitled.Title, retitled.Revision, retitled.TagIDs)
		}
		if stored := noteTagIDsOf(t, e, alice, created.ID); !slices.Equal(sortedIDs(stored), wantTags) {
			t.Fatalf("stored tagIds after title update = %v, want %v", stored, wantTags)
		}
		doc = readNoteDoc(e, alice, created.ID)
		if doc.Front.Title != "retitled" {
			t.Fatalf("title update file title = %q", doc.Front.Title)
		}
		updated = retitled

		// Legacy file without tagIds stays untagged through an omitted update.
		legacy := e.createNote(alice, "legacy", "old")
		rec = serveAs(e, alice, http.MethodPut, "/api/notes/"+legacy.ID, jsonBody(t, map[string]any{
			"revision": legacy.Revision, "body": "new",
		}))
		if rec.Code != http.StatusOK {
			t.Fatalf("legacy update = %d %s", rec.Code, rec.Body.String())
		}
		if got := decodeJSON[noteJSON](t, rec); len(got.TagIDs) != 0 {
			t.Fatalf("legacy tagIds = %v, want empty", got.TagIDs)
		}
		raw, err := os.ReadFile(notePathOf(e, alice, legacy.ID))
		if err != nil {
			t.Fatalf("read legacy note: %v", err)
		}
		if bytes.Contains(raw, []byte("tagIds")) {
			t.Fatalf("legacy update gained tagIds:\n%s", raw)
		}

		// A legacy note.md that still carries tagIds parses, ignores the key,
		// and drops it on the next save while keeping only stored links.
		legacyPath := notePathOf(e, alice, legacy.ID)
		raw, err = os.ReadFile(legacyPath)
		if err != nil {
			t.Fatalf("read legacy note: %v", err)
		}
		delim := bytes.Index(raw, []byte("\n---\n"))
		if delim < 0 {
			t.Fatalf("legacy note has no front matter delimiter:\n%s", raw)
		}
		withLegacy := append([]byte{}, raw[:delim]...)
		withLegacy = append(withLegacy, []byte("\ntagIds:\n  - "+work.ID+"\n")...)
		withLegacy = append(withLegacy, raw[delim:]...)
		if err := os.WriteFile(legacyPath, withLegacy, 0o600); err != nil {
			t.Fatalf("write legacy note: %v", err)
		}
		if ids, present, err := note.LegacyTagIDs(withLegacy); err != nil || !present || !slices.Equal(ids, []string{work.ID}) {
			t.Fatalf("LegacyTagIDs = %v, %v, %v; want [%s] present", ids, present, err, work.ID)
		}
		rec = serveAs(e, alice, http.MethodGet, "/api/notes/"+legacy.ID)
		if rec.Code != http.StatusOK {
			t.Fatalf("read legacy tagged note = %d %s", rec.Code, rec.Body.String())
		}
		legacyRead := decodeJSON[noteJSON](t, rec)
		if len(legacyRead.TagIDs) != 0 {
			t.Fatalf("legacy file tagIds leaked into API = %v, want empty", legacyRead.TagIDs)
		}
		rec = serveAs(e, alice, http.MethodPut, "/api/notes/"+legacy.ID, jsonBody(t, map[string]any{
			"revision": legacyRead.Revision, "body": "newer",
		}))
		if rec.Code != http.StatusOK {
			t.Fatalf("save legacy tagged note = %d %s", rec.Code, rec.Body.String())
		}
		raw, err = os.ReadFile(legacyPath)
		if err != nil {
			t.Fatalf("read legacy note after save: %v", err)
		}
		if bytes.Contains(raw, []byte("tagIds")) {
			t.Fatalf("legacy tagged note kept tagIds after save:\n%s", raw)
		}

		// Invalid, other-account and null tagIds are rejected without touching the file.
		before, err := os.ReadFile(notePathOf(e, alice, created.ID))
		if err != nil {
			t.Fatalf("read note: %v", err)
		}
		for _, tagIDs := range []any{[]string{note.NewID()}, []string{bobTag.ID}, nil, "bad"} {
			rec = serveAs(e, alice, http.MethodPut, "/api/notes/"+created.ID, jsonBody(t, map[string]any{
				"revision": updated.Revision, "tagIds": tagIDs,
			}))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("update with tagIds %#v = %d %s, want 400", tagIDs, rec.Code, rec.Body.String())
			}
		}
		after, err := os.ReadFile(notePathOf(e, alice, created.ID))
		if err != nil {
			t.Fatalf("read note: %v", err)
		}
		if !bytes.Equal(before, after) {
			t.Fatalf("rejected update changed file:\nbefore=%s\nafter=%s", before, after)
		}

		// Explicit empty array clears the tags from file and index.
		rec = serveAs(e, alice, http.MethodPut, "/api/notes/"+created.ID, jsonBody(t, map[string]any{
			"revision": updated.Revision, "tagIds": []string{},
		}))
		if rec.Code != http.StatusOK {
			t.Fatalf("clear tags = %d %s, want 200", rec.Code, rec.Body.String())
		}
		cleared := decodeJSON[noteJSON](t, rec)
		if len(cleared.TagIDs) != 0 {
			t.Fatalf("cleared tagIds = %v, want empty", cleared.TagIDs)
		}
		if cleared.Revision != updated.Revision+1 {
			t.Fatalf("clear revision = %d, want %d", cleared.Revision, updated.Revision+1)
		}
		if stored := noteTagIDsOf(t, e, alice, created.ID); len(stored) != 0 {
			t.Fatalf("stored tagIds after clear = %v, want empty", stored)
		}
		if got := e.listNotesAPI(alice, "/api/notes?tag="+work.ID); len(got) != 0 {
			t.Fatalf("filter after clear = %+v, want empty", got)
		}

		// A tag deleted from the catalog leaves an orphan ID in old files; reads
		// hide it, explicit reuse is rejected, and a later body save cleans it.
		rec = serveAs(e, alice, http.MethodPut, "/api/notes/"+created.ID, jsonBody(t, map[string]any{
			"revision": cleared.Revision, "tagIds": []string{work.ID, home.ID},
		}))
		if rec.Code != http.StatusOK {
			t.Fatalf("re-add tags = %d %s", rec.Code, rec.Body.String())
		}
		readded := decodeJSON[noteJSON](t, rec)
		if readded.Revision != cleared.Revision+1 {
			t.Fatalf("tag change revision = %d, want %d", readded.Revision, cleared.Revision+1)
		}
		if stored := noteTagIDsOf(t, e, alice, created.ID); !slices.Equal(sortedIDs(stored), wantTags) {
			t.Fatalf("stored tagIds after re-add = %v, want %v", stored, wantTags)
		}
		onlyWorkRec := serveAs(e, alice, http.MethodPost, "/api/notes", jsonBody(t, map[string]any{
			"title": "only-work", "body": "body", "tagIds": []string{work.ID},
		}))
		if onlyWorkRec.Code != http.StatusCreated {
			t.Fatalf("create only-work note = %d %s", onlyWorkRec.Code, onlyWorkRec.Body.String())
		}
		onlyWork := decodeJSON[noteJSON](t, onlyWorkRec)
		share := e.createTagShare(alice, work.ID, "long")
		rec = serveAs(e, alice, http.MethodDelete, "/api/tags/"+work.ID)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("delete tag = %d %s", rec.Code, rec.Body.String())
		}
		rec = serveAs(e, alice, http.MethodGet, "/api/notes/"+created.ID)
		got := decodeJSON[noteJSON](t, rec)
		if !slices.Equal(sortedIDs(got.TagIDs), []string{home.ID}) {
			t.Fatalf("read after tag delete = %v, want only home", got.TagIDs)
		}
		if stored := noteTagIDsOf(t, e, alice, created.ID); !slices.Equal(sortedIDs(stored), []string{home.ID}) {
			t.Fatalf("stored links after tag delete = %v, want only home", stored)
		}
		rec = serveAs(e, alice, http.MethodGet, "/api/notes/"+onlyWork.ID)
		if rec.Code != http.StatusOK {
			t.Fatalf("read only-work note = %d %s", rec.Code, rec.Body.String())
		}
		if got := decodeJSON[noteJSON](t, rec); len(got.TagIDs) != 0 {
			t.Fatalf("only-work tagIds after tag delete = %v, want empty", got.TagIDs)
		}
		raw, err = os.ReadFile(notePathOf(e, alice, created.ID))
		if err != nil {
			t.Fatalf("read note after tag delete: %v", err)
		}
		if strings.Contains(string(raw), "tagIds") {
			t.Fatalf("note file still carries legacy tagIds:\n%s", raw)
		}
		rec = serveAs(e, alice, http.MethodGet, "/api/notes?tag="+work.ID)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("filter deleted tag = %d %s, want 404", rec.Code, rec.Body.String())
		}
		rec = serve(e, newRequest(e, http.MethodGet, share.Path))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("collection after tag delete = %d %s, want 404", rec.Code, rec.Body.String())
		}
		rec = serveAs(e, alice, http.MethodPost, "/api/notes", jsonBody(t, map[string]any{
			"title": "reuse-deleted", "body": "body", "tagIds": []string{work.ID},
		}))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("create with deleted tag = %d %s, want 400", rec.Code, rec.Body.String())
		}
		before, err = os.ReadFile(notePathOf(e, alice, created.ID))
		if err != nil {
			t.Fatalf("read note: %v", err)
		}
		rec = serveAs(e, alice, http.MethodPut, "/api/notes/"+created.ID, jsonBody(t, map[string]any{
			"revision": readded.Revision, "tagIds": []string{work.ID},
		}))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("update with deleted tag = %d %s, want 400", rec.Code, rec.Body.String())
		}
		after, err = os.ReadFile(notePathOf(e, alice, created.ID))
		if err != nil {
			t.Fatalf("read note: %v", err)
		}
		if !bytes.Equal(before, after) {
			t.Fatalf("deleted tag update changed file")
		}
		rec = serveAs(e, alice, http.MethodPut, "/api/notes/"+created.ID, jsonBody(t, map[string]any{
			"revision": readded.Revision, "body": "alpha3",
		}))
		if rec.Code != http.StatusOK {
			t.Fatalf("orphan body save = %d %s, want 200", rec.Code, rec.Body.String())
		}
		saved := decodeJSON[noteJSON](t, rec)
		if !slices.Equal(sortedIDs(saved.TagIDs), []string{home.ID}) || saved.Body != "alpha3" {
			t.Fatalf("orphan save = tagIds %v body %q, want only home", saved.TagIDs, saved.Body)
		}
		if stored := noteTagIDsOf(t, e, alice, created.ID); !slices.Equal(sortedIDs(stored), []string{home.ID}) {
			t.Fatalf("stored links after orphan save = %v, want only home", stored)
		}
		if got := listIDs(e.listNotesAPI(alice, "/api/notes?tag="+home.ID)); !slices.Equal(got, []string{created.ID}) {
			t.Fatalf("filter home after orphan save = %v", got)
		}
	})

	t.Run("rename keeps links", func(t *testing.T) {
		e, alice, _, work, _, _ := tagFixture(t)
		rec := serveAs(e, alice, http.MethodPost, "/api/notes", jsonBody(t, map[string]any{
			"title": "tagged", "body": "alpha", "tagIds": []string{work.ID},
		}))
		if rec.Code != http.StatusCreated {
			t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
		}
		created := decodeJSON[noteJSON](t, rec)
		rec = serveAs(e, alice, http.MethodPatch, "/api/tags/"+work.ID, jsonBody(t, map[string]any{"name": "Job"}))
		if rec.Code != http.StatusOK {
			t.Fatalf("rename tag = %d %s", rec.Code, rec.Body.String())
		}
		rec = serveAs(e, alice, http.MethodGet, "/api/notes/"+created.ID)
		if rec.Code != http.StatusOK {
			t.Fatalf("read tagged note = %d %s", rec.Code, rec.Body.String())
		}
		if got := decodeJSON[noteJSON](t, rec); !slices.Equal(got.TagIDs, []string{work.ID}) {
			t.Fatalf("rename dropped links: %v", got.TagIDs)
		}
		if stored := noteTagIDsOf(t, e, alice, created.ID); !slices.Equal(stored, []string{work.ID}) {
			t.Fatalf("stored links after rename = %v", stored)
		}
		if got := listIDs(e.listNotesAPI(alice, "/api/notes?tag="+work.ID)); !slices.Equal(got, []string{created.ID}) {
			t.Fatalf("filter after rename = %v", got)
		}
	})

	t.Run("revision conflict", func(t *testing.T) {
		e, alice, _, work, home, _ := tagFixture(t)

		rec := serveAs(e, alice, http.MethodPost, "/api/notes", jsonBody(t, map[string]any{
			"title": "tagged", "body": "alpha", "tagIds": []string{work.ID},
		}))
		if rec.Code != http.StatusCreated {
			t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
		}
		created := decodeJSON[noteJSON](t, rec)
		rec = serveAs(e, alice, http.MethodPut, "/api/notes/"+created.ID, jsonBody(t, map[string]any{
			"revision": created.Revision, "body": "alpha2",
		}))
		if rec.Code != http.StatusOK {
			t.Fatalf("update = %d %s", rec.Code, rec.Body.String())
		}
		current := decodeJSON[noteJSON](t, rec)
		before, err := os.ReadFile(notePathOf(e, alice, created.ID))
		if err != nil {
			t.Fatalf("read note: %v", err)
		}

		rec = serveAs(e, alice, http.MethodPut, "/api/notes/"+created.ID, jsonBody(t, map[string]any{
			"revision": created.Revision, "body": "stale", "tagIds": []string{home.ID},
		}))
		if rec.Code != http.StatusPreconditionFailed {
			t.Fatalf("stale update = %d %s, want 412", rec.Code, rec.Body.String())
		}
		conflict := decodeJSON[conflictBody](t, rec)
		if conflict.CurrentRevision != current.Revision || conflict.Error != "revision conflict" {
			t.Fatalf("conflict body = %+v, want revision %d", conflict, current.Revision)
		}
		rec = serveAs(e, alice, http.MethodPut, "/api/notes/"+created.ID, jsonBody(t, map[string]any{
			"revision": created.Revision, "tagIds": []string{note.NewID()},
		}))
		if rec.Code != http.StatusPreconditionFailed {
			t.Fatalf("stale invalid tag update = %d %s, want 412", rec.Code, rec.Body.String())
		}
		after, err := os.ReadFile(notePathOf(e, alice, created.ID))
		if err != nil {
			t.Fatalf("read note: %v", err)
		}
		if !bytes.Equal(before, after) {
			t.Fatalf("stale update changed file:\nbefore=%s\nafter=%s", before, after)
		}
		if got := listIDs(e.listNotesAPI(alice, "/api/notes?tag="+work.ID)); !slices.Equal(got, []string{created.ID}) {
			t.Fatalf("filter work after conflict = %v", got)
		}
		if got := e.listNotesAPI(alice, "/api/notes?tag="+home.ID); len(got) != 0 {
			t.Fatalf("filter home after conflict = %+v, want empty", got)
		}
	})

	t.Run("fork and restore", func(t *testing.T) {
		e, alice, _, work, home, _ := tagFixture(t)

		rec := serveAs(e, alice, http.MethodPost, "/api/notes", jsonBody(t, map[string]any{
			"title": "tagged", "body": "alpha", "tagIds": []string{work.ID, home.ID},
		}))
		if rec.Code != http.StatusCreated {
			t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
		}
		source := decodeJSON[noteJSON](t, rec)

		rec = serveAs(e, alice, http.MethodPost, "/api/notes/"+source.ID+"/fork")
		if rec.Code != http.StatusCreated {
			t.Fatalf("fork = %d %s, want 201", rec.Code, rec.Body.String())
		}
		fork := decodeJSON[noteJSON](t, rec)
		if len(fork.TagIDs) != 0 {
			t.Fatalf("fork tagIds = %v, want empty", fork.TagIDs)
		}
		if stored := noteTagIDsOf(t, e, alice, fork.ID); len(stored) != 0 {
			t.Fatalf("fork stored tagIds = %v, want empty", stored)
		}
		if got := listIDs(e.listNotesAPI(alice, "/api/notes?tag="+work.ID)); !slices.Equal(got, []string{source.ID}) {
			t.Fatalf("filter work with fork = %v, want only source", got)
		}

		rec = serveAs(e, alice, http.MethodDelete, "/api/notes/"+source.ID)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("delete note = %d %s, want 204", rec.Code, rec.Body.String())
		}
		if got := e.listNotesAPI(alice, "/api/notes?tag="+work.ID); len(got) != 0 {
			t.Fatalf("filter work after delete = %+v, want empty", got)
		}
		if stored := noteTagIDsOf(t, e, alice, source.ID); !slices.Equal(sortedIDs(stored), sortedIDs([]string{work.ID, home.ID})) {
			t.Fatalf("trash dropped links = %v, want work+home", stored)
		}
		rec = serveAs(e, alice, http.MethodPost, "/api/notes/"+source.ID+"/restore")
		if rec.Code != http.StatusCreated {
			t.Fatalf("restore = %d %s, want 201", rec.Code, rec.Body.String())
		}
		restored := decodeJSON[noteJSON](t, rec)
		if !slices.Equal(sortedIDs(restored.TagIDs), sortedIDs([]string{work.ID, home.ID})) {
			t.Fatalf("restored tagIds = %v, want work+home", restored.TagIDs)
		}
		if got := listIDs(e.listNotesAPI(alice, "/api/notes?tag="+work.ID)); !slices.Equal(got, []string{source.ID}) {
			t.Fatalf("filter work after restore = %v, want source", got)
		}
	})
}

func TestNoteTagSameNameRecreationDoesNotResurrectLinks(t *testing.T) {
	e, alice, _, work, home, _ := tagFixture(t)

	rec := serveAs(e, alice, http.MethodPost, "/api/notes", jsonBody(t, map[string]any{
		"title": "both", "body": "alpha", "tagIds": []string{work.ID, home.ID},
	}))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create tagged note = %d %s", rec.Code, rec.Body.String())
	}
	tagged := decodeJSON[noteJSON](t, rec)
	rec = serveAs(e, alice, http.MethodPost, "/api/notes", jsonBody(t, map[string]any{
		"title": "only-work", "body": "beta", "tagIds": []string{work.ID},
	}))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create only-work note = %d %s", rec.Code, rec.Body.String())
	}
	onlyWork := decodeJSON[noteJSON](t, rec)

	rec = serveAs(e, alice, http.MethodDelete, "/api/tags/"+work.ID)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete tag = %d %s", rec.Code, rec.Body.String())
	}
	recreated := e.createTagAPI(alice, "Work")
	if recreated.ID == work.ID {
		t.Fatalf("recreated tag reused deleted id %q", work.ID)
	}

	// Links to the deleted ID stay gone: the new tag with the same name is a
	// different row and must not adopt the old notes.
	for _, tc := range []struct {
		note noteJSON
		want []string
	}{
		{tagged, []string{home.ID}},
		{onlyWork, []string{}},
	} {
		rec = serveAs(e, alice, http.MethodGet, "/api/notes/"+tc.note.ID)
		if rec.Code != http.StatusOK {
			t.Fatalf("read note %s = %d %s", tc.note.ID, rec.Code, rec.Body.String())
		}
		got := decodeJSON[noteJSON](t, rec)
		if !slices.Equal(sortedIDs(got.TagIDs), sortedIDs(tc.want)) {
			t.Fatalf("read note %s tagIds = %v, want %v", tc.note.ID, got.TagIDs, tc.want)
		}
		if stored := noteTagIDsOf(t, e, alice, tc.note.ID); !slices.Equal(sortedIDs(stored), sortedIDs(tc.want)) {
			t.Fatalf("stored note %s tagIds = %v, want %v", tc.note.ID, stored, tc.want)
		}
	}
	rec = serveAs(e, alice, http.MethodGet, "/api/notes?tag="+work.ID)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("filter deleted tag = %d %s, want 404", rec.Code, rec.Body.String())
	}
	rec = serveAs(e, alice, http.MethodGet, "/api/notes?tag="+recreated.ID)
	if rec.Code != http.StatusOK {
		t.Fatalf("filter recreated tag = %d %s, want 200", rec.Code, rec.Body.String())
	}
	if got := listIDs(decodeJSON[noteListJSON](t, rec).Items); len(got) != 0 {
		t.Fatalf("recreated tag resurrected notes = %v, want none", got)
	}
}

func TestNoteTagWriteResponseFallsBackToKnownIDsOnLookupFailure(t *testing.T) {
	e, alice, _, work, home, _ := tagFixture(t)
	restore := httpapi.SetNoteTagIDsAfterWriteForTest(func(ctx context.Context, db *store.DB, userID, noteID string) ([]string, error) {
		return nil, errors.New("injected post-write lookup failure")
	})
	defer restore()

	rec := serveAs(e, alice, http.MethodPost, "/api/notes", jsonBody(t, map[string]any{
		"title": "tagged", "body": "alpha", "tagIds": []string{work.ID, home.ID},
	}))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create tagged note = %d %s", rec.Code, rec.Body.String())
	}
	created := decodeJSON[noteJSON](t, rec)
	want := sortedIDs([]string{work.ID, home.ID})
	if !slices.Equal(sortedIDs(created.TagIDs), want) {
		t.Fatalf("create response tagIds = %v, want committed %v", created.TagIDs, want)
	}
	if stored := noteTagIDsOf(t, e, alice, created.ID); !slices.Equal(sortedIDs(stored), want) {
		t.Fatalf("stored create tagIds = %v, want %v", stored, want)
	}

	rec = serveAs(e, alice, http.MethodPut, "/api/notes/"+created.ID, jsonBody(t, map[string]any{
		"revision": created.Revision, "tagIds": []string{home.ID},
	}))
	if rec.Code != http.StatusOK {
		t.Fatalf("update tagged note = %d %s", rec.Code, rec.Body.String())
	}
	updated := decodeJSON[noteJSON](t, rec)
	if !slices.Equal(updated.TagIDs, []string{home.ID}) {
		t.Fatalf("update response tagIds = %v, want committed [%s]", updated.TagIDs, home.ID)
	}
	if stored := noteTagIDsOf(t, e, alice, created.ID); !slices.Equal(stored, []string{home.ID}) {
		t.Fatalf("stored update tagIds = %v, want [%s]", stored, home.ID)
	}
}
