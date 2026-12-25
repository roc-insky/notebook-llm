package httpapi_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"notebook/internal/note"
	"notebook/internal/render"
	"notebook/internal/store"
)

func collectionPath(token string) string { return "/collections/" + token + "/" }

func collectionNotePath(token, id string) string {
	return collectionPath(token) + "notes/" + id + "/"
}

func collectionAssetPath(token, id, name string) string {
	return collectionNotePath(token, id) + "assets/" + name
}

// writeMarkedPage writes a current, marked artifact for the note's live doc.
func writeMarkedPage(e *testEnv, u store.User, id, html string) {
	e.T.Helper()
	doc := readNoteDoc(e, u, id)
	writePageFile(e, u, id, string(render.MarkArtifact([]byte(html), doc)))
}

func assertSensitiveHeaders(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	if got := rec.Header().Get("Referrer-Policy"); got != "no-referrer" {
		t.Errorf("Referrer-Policy = %q, want no-referrer", got)
	}
}

func TestPublicTagCollection(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw-alice", store.RoleUser)
	bob := e.newUser("bob", "pw-bob", store.RoleUser)

	work := e.createTagAPI(alice, "Work")
	other := e.createTagAPI(alice, "Other")
	bobTag := e.createTagAPI(bob, "Bob tag")

	first := e.createNoteWithTags(alice, "First note", "body one", []string{work.ID})
	second := e.createNoteWithTags(alice, "Second note", "body two", []string{work.ID, other.ID})
	otherOnly := e.createNoteWithTags(alice, "Other only", "other body", []string{other.ID})
	foreign := e.createNoteWithTags(bob, "Bob secret", "bob body", []string{bobTag.ID})

	writeMarkedPage(e, alice, first.ID, `<html><body>one <img src="assets/pic.png"><img src="assets/pic%20space.png"></body></html>`)
	writeAssetFile(e, alice, first.ID, "pic.png", pngMagic)
	spaceAsset := append(append([]byte{}, pngMagic...), []byte(" range payload")...)
	writeAssetFile(e, alice, first.ID, "pic space.png", spaceAsset)
	writeMarkedPage(e, alice, second.ID, `<html><body>two</body></html>`)
	writeMarkedPage(e, alice, otherOnly.ID, `<html><body>other</body></html>`)
	writeMarkedPage(e, bob, foreign.ID, `<html><body>bob-secret-body</body></html>`)
	writeAssetFile(e, bob, foreign.ID, "pic.png", pngMagic)

	sh := e.createTagShare(alice, work.ID, "long")
	token := tagShareToken(t, sh.Path)
	if got, want := sh.Path, collectionPath(token); got != want {
		t.Fatalf("share path = %q, want %q", got, want)
	}

	// The collection is anonymous: no cookie and no bearer token.
	rec := serve(e, newRequest(e, http.MethodGet, collectionPath(token)))
	if rec.Code != http.StatusOK {
		t.Fatalf("collection: %d %s", rec.Code, rec.Body.String())
	}
	assertSensitiveHeaders(t, rec)
	body := rec.Body.String()
	for _, want := range []string{"Work", "First note", "Second note"} {
		if !strings.Contains(body, want) {
			t.Fatalf("collection body missing %q:\n%s", want, body)
		}
	}
	for _, unwanted := range []string{"Other only", "Bob secret", "bob-secret-body"} {
		if strings.Contains(body, unwanted) {
			t.Fatalf("collection body leaked %q:\n%s", unwanted, body)
		}
	}
	if strings.Contains(body, "<script") {
		t.Fatalf("collection page contains a script element:\n%s", body)
	}
	if strings.Contains(body, "http://") || strings.Contains(body, "https://") {
		t.Fatalf("collection page contains an external resource:\n%s", body)
	}

	// HEAD is allowed and writes no body.
	rec = serve(e, newRequest(e, http.MethodHead, collectionPath(token)))
	if rec.Code != http.StatusOK {
		t.Fatalf("HEAD collection: %d", rec.Code)
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("HEAD collection body = %q, want empty", rec.Body.String())
	}
	assertSensitiveHeaders(t, rec)

	// Only GET and HEAD are allowed.
	rec = serve(e, newRequest(e, http.MethodPost, collectionPath(token)))
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET, HEAD" {
		t.Fatalf("POST collection: %d Allow=%q, want 405 GET, HEAD", rec.Code, rec.Header().Get("Allow"))
	}
	assertSensitiveHeaders(t, rec)

	// A live member can be opened, and only the artifact asset it references is served.
	rec = serve(e, newRequest(e, http.MethodGet, collectionNotePath(token, first.ID)))
	if rec.Code != http.StatusOK {
		t.Fatalf("detail: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "one") {
		t.Fatalf("detail body missing page content: %s", rec.Body.String())
	}
	assertSensitiveHeaders(t, rec)
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
		t.Fatalf("detail Content-Type = %q", got)
	}
	if got := rec.Header().Get("Content-Security-Policy"); !strings.Contains(got, "default-src 'none'") {
		t.Fatalf("detail CSP = %q", got)
	}

	rec = serve(e, newRequest(e, http.MethodGet, collectionAssetPath(token, first.ID, "pic.png")))
	if rec.Code != http.StatusOK {
		t.Fatalf("asset: %d %s", rec.Code, rec.Body.String())
	}
	if got := rec.Body.Bytes(); string(got) != string(pngMagic) {
		t.Fatalf("asset bytes = %q, want %q", got, pngMagic)
	}
	if got := rec.Header().Get("Content-Type"); got != "image/png" {
		t.Fatalf("asset Content-Type = %q", got)
	}
	if got := rec.Header().Get("Content-Disposition"); got != "inline" {
		t.Fatalf("asset Content-Disposition = %q, want inline", got)
	}
	assertSensitiveHeaders(t, rec)

	// A percent-encoded space is an ordinary valid asset path and keeps Range support.
	spaceReq := newRequest(e, http.MethodGet, collectionAssetPath(token, first.ID, "pic%20space.png"))
	spaceReq.Header.Set("Range", "bytes=0-9")
	rec = serve(e, spaceReq)
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("encoded asset range: %d %s, want 206", rec.Code, rec.Body.String())
	}
	if got, want := rec.Header().Get("Content-Range"), fmt.Sprintf("bytes 0-9/%d", len(spaceAsset)); got != want {
		t.Fatalf("encoded asset Content-Range = %q, want %q", got, want)
	}
	if !bytes.Equal(rec.Body.Bytes(), spaceAsset[:10]) {
		t.Fatalf("encoded asset range body = %q, want %q", rec.Body.Bytes(), spaceAsset[:10])
	}
	assertSensitiveHeaders(t, rec)

	// Notes outside the tag and foreign IDs stay invisible to this token.
	for _, target := range []string{
		collectionNotePath(token, otherOnly.ID),
		collectionAssetPath(token, otherOnly.ID, "pic.png"),
		collectionNotePath(token, foreign.ID),
		collectionAssetPath(token, foreign.ID, "pic.png"),
		collectionNotePath(token, "not-a-note-id"),
	} {
		rec = serve(e, newRequest(e, http.MethodGet, target))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("unauthorized target %s: %d, want 404", target, rec.Code)
		}
		assertSensitiveHeaders(t, rec)
	}

	// Invalid links never resolve.
	for _, target := range []string{
		"/collections/ct_not_a_real_token/",
		"/collections/ct_not_a_real_token/notes/" + first.ID + "/",
		"/collections/ct_not_a_real_token/notes/" + first.ID + "/assets/pic.png",
	} {
		rec = serve(e, newRequest(e, http.MethodGet, target))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("invalid link %s: %d, want 404", target, rec.Code)
		}
		assertSensitiveHeaders(t, rec)
	}

	// The collection token is not a bearer credential or a session.
	req := newRequest(e, http.MethodGet, "/api/notes")
	req.Header.Set("Authorization", "Bearer "+token)
	if rec = serve(e, req); rec.Code != http.StatusUnauthorized {
		t.Fatalf("collection token as bearer: %d, want 401", rec.Code)
	}
	req = newRequest(e, http.MethodGet, "/n/"+first.ID+"/")
	req.Header.Set("Authorization", "Bearer "+token)
	if rec = serve(e, req); rec.Code != http.StatusUnauthorized {
		t.Fatalf("collection token on note route: %d, want 401", rec.Code)
	}

	// A note added later appears automatically.
	third := e.createNoteWithTags(alice, "Third note", "body three", []string{work.ID})
	writeMarkedPage(e, alice, third.ID, `<html><body>three</body></html>`)
	rec = serve(e, newRequest(e, http.MethodGet, collectionPath(token)))
	if !strings.Contains(rec.Body.String(), "Third note") {
		t.Fatalf("later-added note missing from collection:\n%s", rec.Body.String())
	}

	// The list uses the live file title, not the stale index title.
	doc := readNoteDoc(e, alice, second.ID)
	doc.Front.Title = "Current file title"
	if _, err := note.WriteAtomic(notePathOf(e, alice, second.ID), doc); err != nil {
		t.Fatalf("rewrite title: %v", err)
	}
	rec = serve(e, newRequest(e, http.MethodGet, collectionPath(token)))
	body = rec.Body.String()
	if !strings.Contains(body, "Current file title") || strings.Contains(body, "Second note") {
		t.Fatalf("collection did not use current file title:\n%s", body)
	}

	// Membership comes from note_tags: removing the link revokes listing,
	// detail, and asset access even while the live note file still exists.
	stale := e.createNoteWithTags(alice, "Stale membership", "stale body", []string{work.ID})
	writeMarkedPage(e, alice, stale.ID, `<html><body>stale</body></html>`)
	writeAssetFile(e, alice, stale.ID, "pic.png", pngMagic)
	if err := e.DB.ReplaceNoteTags(context.Background(), alice.ID, stale.ID, nil); err != nil {
		t.Fatalf("remove stale membership: %v", err)
	}
	rec = serve(e, newRequest(e, http.MethodGet, collectionPath(token)))
	if strings.Contains(rec.Body.String(), "Stale membership") {
		t.Fatalf("stale index row was listed:\n%s", rec.Body.String())
	}
	if rec = serve(e, newRequest(e, http.MethodGet, collectionNotePath(token, stale.ID))); rec.Code != http.StatusNotFound {
		t.Fatalf("stale index detail: %d, want 404", rec.Code)
	}
	assertSensitiveHeaders(t, rec)
	if rec = serve(e, newRequest(e, http.MethodGet, collectionAssetPath(token, stale.ID, "pic.png"))); rec.Code != http.StatusNotFound {
		t.Fatalf("stale index asset: %d, want 404", rec.Code)
	}
	assertSensitiveHeaders(t, rec)

	// Removing the tag revokes list, detail, and asset access; re-adding restores it.
	life := e.createNoteWithTags(alice, "Life note", "life body", []string{work.ID})
	writeMarkedPage(e, alice, life.ID, `<html><body>life <img src="assets/life.png"></body></html>`)
	writeAssetFile(e, alice, life.ID, "life.png", pngMagic)
	if rec = serve(e, newRequest(e, http.MethodGet, collectionNotePath(token, life.ID))); rec.Code != http.StatusOK {
		t.Fatalf("life detail before removal: %d %s", rec.Code, rec.Body.String())
	}
	if rec = serve(e, newRequest(e, http.MethodGet, collectionAssetPath(token, life.ID, "life.png"))); rec.Code != http.StatusOK {
		t.Fatalf("life asset before removal: %d %s", rec.Code, rec.Body.String())
	}
	updated := e.updateNoteWithTags(alice, life.ID, life.Revision, "life body", []string{})
	rec = serve(e, newRequest(e, http.MethodGet, collectionPath(token)))
	if strings.Contains(rec.Body.String(), "Life note") {
		t.Fatalf("removed tag note still listed:\n%s", rec.Body.String())
	}
	if rec = serve(e, newRequest(e, http.MethodGet, collectionNotePath(token, life.ID))); rec.Code != http.StatusNotFound {
		t.Fatalf("removed tag detail: %d, want 404", rec.Code)
	}
	if rec = serve(e, newRequest(e, http.MethodGet, collectionAssetPath(token, life.ID, "life.png"))); rec.Code != http.StatusNotFound {
		t.Fatalf("removed tag asset: %d, want 404", rec.Code)
	}

	updated = e.updateNoteWithTags(alice, life.ID, updated.Revision, "life body", []string{work.ID})
	rec = serve(e, newRequest(e, http.MethodGet, collectionPath(token)))
	if !strings.Contains(rec.Body.String(), "Life note") {
		t.Fatalf("re-added tag note missing:\n%s", rec.Body.String())
	}
	if rec = serve(e, newRequest(e, http.MethodGet, collectionNotePath(token, life.ID))); rec.Code != http.StatusOK {
		t.Fatalf("re-added detail: %d %s", rec.Code, rec.Body.String())
	}
	if rec = serve(e, newRequest(e, http.MethodGet, collectionAssetPath(token, life.ID, "life.png"))); rec.Code != http.StatusOK {
		t.Fatalf("re-added asset: %d %s", rec.Code, rec.Body.String())
	}

	// Trashing hides the note; restoring its live file brings access back.
	if rec = serveAs(e, alice, http.MethodDelete, "/api/notes/"+life.ID); rec.Code != http.StatusNoContent {
		t.Fatalf("trash: %d %s", rec.Code, rec.Body.String())
	}
	rec = serve(e, newRequest(e, http.MethodGet, collectionPath(token)))
	if strings.Contains(rec.Body.String(), "Life note") {
		t.Fatalf("trashed note still listed:\n%s", rec.Body.String())
	}
	for _, target := range []string{
		collectionNotePath(token, life.ID),
		collectionAssetPath(token, life.ID, "life.png"),
	} {
		rec = serve(e, newRequest(e, http.MethodGet, target))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("trashed target %s: %d, want 404", target, rec.Code)
		}
		assertSensitiveHeaders(t, rec)
	}
	rec = serveAs(e, alice, http.MethodPost, "/api/notes/"+life.ID+"/restore")
	if rec.Code == http.StatusConflict {
		conflict := requireExposure(t, rec)
		rec = serveAsWithHeader(e, alice, http.MethodPost, "/api/notes/"+life.ID+"/restore",
			"X-Tag-Exposure-Confirmation", conflict.Confirmation)
	}
	if rec.Code != http.StatusCreated {
		t.Fatalf("restore: %d %s", rec.Code, rec.Body.String())
	}
	rec = serve(e, newRequest(e, http.MethodGet, collectionPath(token)))
	if !strings.Contains(rec.Body.String(), "Life note") {
		t.Fatalf("restored note missing:\n%s", rec.Body.String())
	}
	if rec = serve(e, newRequest(e, http.MethodGet, collectionNotePath(token, life.ID))); rec.Code != http.StatusOK {
		t.Fatalf("restored detail: %d %s", rec.Code, rec.Body.String())
	}
	if rec = serve(e, newRequest(e, http.MethodGet, collectionAssetPath(token, life.ID, "life.png"))); rec.Code != http.StatusOK {
		t.Fatalf("restored asset: %d %s", rec.Code, rec.Body.String())
	}

	// Explicit trailing-slash redirects authorize the token and note before redirecting.
	rec = serve(e, newRequest(e, http.MethodGet, "/collections/"+token+"?print=1"))
	if rec.Code != http.StatusMovedPermanently {
		t.Fatalf("collection redirect: %d, want 301", rec.Code)
	}
	if got, want := rec.Header().Get("Location"), collectionPath(token)+"?print=1"; got != want {
		t.Fatalf("collection redirect Location = %q, want %q", got, want)
	}
	assertSensitiveHeaders(t, rec)

	rec = serve(e, newRequest(e, http.MethodGet, "/collections/"+token+"/notes/"+first.ID+"?print=1"))
	if rec.Code != http.StatusMovedPermanently {
		t.Fatalf("note redirect: %d, want 301", rec.Code)
	}
	if got, want := rec.Header().Get("Location"), collectionNotePath(token, first.ID)+"?print=1"; got != want {
		t.Fatalf("note redirect Location = %q, want %q", got, want)
	}
	assertSensitiveHeaders(t, rec)

	rec = serve(e, newRequest(e, http.MethodGet, "/collections/ct_not_a_real_token"))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("invalid collection redirect: %d, want 404", rec.Code)
	}
	assertSensitiveHeaders(t, rec)

	rec = serve(e, newRequest(e, http.MethodGet, "/collections/"+token+"/notes/"+otherOnly.ID))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unauthorized note redirect: %d, want 404", rec.Code)
	}
	assertSensitiveHeaders(t, rec)

	// Noncanonical paths in the collection namespace are rejected before any
	// implicit ServeMux path-clean redirect or authorization.
	for _, target := range []string{
		"/collections//ct_not_a_real_token/",
		"//collections/ct_not_a_real_token/",
		"/collections/ct_not_a_real_token/notes/01AAAAAAAAAAAAAAAAAAAAAAAA/assets/../pic.png",
		"/collections/" + token + "//",
		"/collections/./" + token + "/",
		"/collections/" + token + "/notes/" + first.ID + "/assets/./pic.png",
	} {
		rec = serve(e, newRequest(e, http.MethodGet, target))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("noncanonical collection path %s: %d, want 404", target, rec.Code)
		}
		if loc := rec.Header().Get("Location"); loc != "" {
			t.Fatalf("noncanonical collection path %s redirected to %q", target, loc)
		}
		assertSensitiveHeaders(t, rec)
	}
}

func TestPublicTagCollectionPagination(t *testing.T) {
	t.Run("pages through live notes", func(t *testing.T) {
		e := newTestServer(t)
		alice := e.newUser("alice", "pw-alice", store.RoleUser)
		tag := e.createTagAPI(alice, "Pagination")
		sh := e.createTagShare(alice, tag.ID, "long")
		token := tagShareToken(t, sh.Path)

		titles := make([]string, 0, 35)
		for i := 0; i < 35; i++ {
			title := fmt.Sprintf("Paged note %02d", i)
			n := e.createNoteWithTags(alice, title, "body", []string{tag.ID})
			writeMarkedPage(e, alice, n.ID, "<html><body>"+title+"</body></html>")
			titles = append(titles, title)
		}

		rec := serve(e, newRequest(e, http.MethodGet, collectionPath(token)))
		if rec.Code != http.StatusOK {
			t.Fatalf("page 1: %d %s", rec.Code, rec.Body.String())
		}
		assertSensitiveHeaders(t, rec)
		body1 := rec.Body.String()
		if got := strings.Count(body1, `href="notes/`); got != 30 {
			t.Fatalf("page 1 has %d note links, want 30", got)
		}
		nextRe := regexp.MustCompile(`<a[^>]*href="([^"]+)"[^>]*rel="next"`)
		match := nextRe.FindStringSubmatch(body1)
		if match == nil {
			t.Fatalf("page 1 has no next link:\n%s", body1)
		}
		next := match[1]
		if strings.HasPrefix(next, "?") {
			next = collectionPath(token) + next
		} else if !strings.HasPrefix(next, "/") {
			next = collectionPath(token) + next
		}
		rec = serve(e, newRequest(e, http.MethodGet, next))
		if rec.Code != http.StatusOK {
			t.Fatalf("page 2: %d %s", rec.Code, rec.Body.String())
		}
		body2 := rec.Body.String()
		if got := strings.Count(body2, `href="notes/`); got != 5 {
			t.Fatalf("page 2 has %d note links, want 5", got)
		}
		if strings.Contains(body2, `rel="next"`) {
			t.Fatalf("page 2 should not have a next link:\n%s", body2)
		}
		seen := 0
		for _, title := range titles {
			in1 := strings.Contains(body1, title)
			in2 := strings.Contains(body2, title)
			if in1 && in2 {
				t.Fatalf("title %q appears on both pages", title)
			}
			if in1 || in2 {
				seen++
			}
		}
		if seen != len(titles) {
			t.Fatalf("saw %d of %d titles across pages", seen, len(titles))
		}
	})

	t.Run("skips a stale newest candidate and retains the next page", func(t *testing.T) {
		e := newTestServer(t)
		alice := e.newUser("alice", "pw-alice", store.RoleUser)
		tag := e.createTagAPI(alice, "Pagination stale")
		sh := e.createTagShare(alice, tag.ID, "long")
		token := tagShareToken(t, sh.Path)

		titles := make([]string, 0, 35)
		for i := 0; i < 35; i++ {
			title := fmt.Sprintf("Valid note %02d", i)
			n := e.createNoteWithTags(alice, title, "body", []string{tag.ID})
			writeMarkedPage(e, alice, n.ID, "<html><body>"+title+"</body></html>")
			titles = append(titles, title)
		}
		// Stale newest index row: the note is still linked, but its live file
		// vanished, so the collection page must skip it and keep paging.
		stale := e.createNoteWithTags(alice, "Stale newest", "body", []string{tag.ID})
		writeMarkedPage(e, alice, stale.ID, `<html><body>stale newest</body></html>`)
		if err := os.RemoveAll(noteDirOf(e, alice, stale.ID)); err != nil {
			t.Fatalf("remove stale note dir: %v", err)
		}

		rec := serve(e, newRequest(e, http.MethodGet, collectionPath(token)))
		body1 := rec.Body.String()
		if strings.Contains(body1, "Stale newest") {
			t.Fatalf("page 1 listed the stale candidate:\n%s", body1)
		}
		if got := strings.Count(body1, `href="notes/`); got != 30 {
			t.Fatalf("page 1 has %d note links, want 30", got)
		}
		nextRe := regexp.MustCompile(`<a[^>]*href="([^"]+)"[^>]*rel="next"`)
		match := nextRe.FindStringSubmatch(body1)
		if match == nil {
			t.Fatalf("page 1 has no next link:\n%s", body1)
		}
		next := match[1]
		if strings.HasPrefix(next, "?") {
			next = collectionPath(token) + next
		} else if !strings.HasPrefix(next, "/") {
			next = collectionPath(token) + next
		}
		rec = serve(e, newRequest(e, http.MethodGet, next))
		body2 := rec.Body.String()
		if strings.Contains(body2, "Stale newest") {
			t.Fatalf("page 2 listed the stale candidate:\n%s", body2)
		}
		if got := strings.Count(body2, `href="notes/`); got != 5 {
			t.Fatalf("page 2 has %d note links, want 5", got)
		}
		if strings.Contains(body2, `rel="next"`) {
			t.Fatalf("page 2 should not have a next link:\n%s", body2)
		}
		seen := 0
		for _, title := range titles {
			if strings.Contains(body1, title) || strings.Contains(body2, title) {
				seen++
			}
		}
		if seen != len(titles) {
			t.Fatalf("saw %d of %d valid titles across pages", seen, len(titles))
		}
	})
}

func TestPublicTagArtifact(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw-alice", store.RoleUser)
	tag := e.createTagAPI(alice, "Artifacts")
	note := e.createNoteWithTags(alice, "Art note", "body v1", []string{tag.ID})
	writeMarkedPage(e, alice, note.ID, `<html><body>v1 <img src="assets/pic.png"></body></html>`)
	writeAssetFile(e, alice, note.ID, "pic.png", pngMagic)
	writeAssetFile(e, alice, note.ID, "unreferenced.png", pngMagic)
	sh := e.createTagShare(alice, tag.ID, "long")
	token := tagShareToken(t, sh.Path)

	// Valid current artifact and its referenced asset.
	rec := serve(e, newRequest(e, http.MethodGet, collectionNotePath(token, note.ID)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "v1") {
		t.Fatalf("valid detail: %d %s", rec.Code, rec.Body.String())
	}
	assertSensitiveHeaders(t, rec)
	if got := rec.Header().Get("Content-Security-Policy"); !strings.Contains(got, "default-src 'none'") {
		t.Fatalf("valid detail CSP = %q", got)
	}
	rec = serve(e, newRequest(e, http.MethodGet, collectionAssetPath(token, note.ID, "pic.png")))
	if rec.Code != http.StatusOK || string(rec.Body.Bytes()) != string(pngMagic) {
		t.Fatalf("valid asset: %d %s", rec.Code, rec.Body.String())
	}
	assertSensitiveHeaders(t, rec)

	// An existing asset that the artifact does not reference is not exposed.
	rec = serve(e, newRequest(e, http.MethodGet, collectionAssetPath(token, note.ID, "unreferenced.png")))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unreferenced asset: %d, want 404", rec.Code)
	}
	assertSensitiveHeaders(t, rec)

	// A newer note body stales the old artifact: no old fallback and a render
	// failure must not leak its internal error.
	updated := e.updateNoteWithTags(alice, note.ID, note.Revision, "body v2", []string{tag.ID})
	if _, err := e.DB.DB.Exec(
		"UPDATE notes SET render_status = 'failed', render_error = $1 WHERE id = $2",
		"SECRET_RENDER_ERROR", note.ID,
	); err != nil {
		t.Fatalf("set render failure: %v", err)
	}
	for _, tc := range []struct {
		name   string
		method string
		target string
		page   bool
	}{
		{"page GET", http.MethodGet, collectionNotePath(token, note.ID), true},
		{"page HEAD", http.MethodHead, collectionNotePath(token, note.ID), true},
		{"page Range", http.MethodGet, collectionNotePath(token, note.ID), true},
		{"asset GET", http.MethodGet, collectionAssetPath(token, note.ID, "pic.png"), false},
		{"asset HEAD", http.MethodHead, collectionAssetPath(token, note.ID, "pic.png"), false},
		{"asset Range", http.MethodGet, collectionAssetPath(token, note.ID, "pic.png"), false},
	} {
		t.Run("stale "+tc.name, func(t *testing.T) {
			req := newRequest(e, tc.method, tc.target)
			if strings.Contains(tc.name, "Range") {
				req.Header.Set("Range", "bytes=0-9")
			}
			rec := serve(e, req)
			assertSensitiveHeaders(t, rec)
			if tc.page {
				if rec.Code != http.StatusServiceUnavailable {
					t.Fatalf("page status = %d, want 503 (%s)", rec.Code, rec.Body.String())
				}
				body := rec.Body.String()
				if tc.method == http.MethodHead {
					if body != "" {
						t.Fatalf("HEAD stale page body = %q, want empty", body)
					}
					return
				}
				if !strings.Contains(body, "暂不可读") {
					t.Fatalf("stale page body missing generic message: %q", body)
				}
				if strings.Contains(body, "SECRET_RENDER_ERROR") || strings.Contains(body, "v1") || strings.Contains(body, "body v2") {
					t.Fatalf("stale page leaked internal or old content: %q", body)
				}
			} else {
				if rec.Code != http.StatusNotFound {
					t.Fatalf("asset status = %d, want 404 (%s)", rec.Code, rec.Body.String())
				}
				if tc.method == http.MethodHead && rec.Body.Len() != 0 {
					t.Fatalf("HEAD stale asset body = %q, want empty", rec.Body.String())
				}
				if strings.Contains(rec.Body.String(), "SECRET_RENDER_ERROR") {
					t.Fatalf("stale asset leaked internal error: %q", rec.Body.String())
				}
			}
		})
	}

	// Re-render the current body, then change only tags: the artifact stays live.
	writeMarkedPage(e, alice, note.ID, `<html><body>v2 <img src="assets/pic.png"></body></html>`)
	rec = serve(e, newRequest(e, http.MethodGet, collectionNotePath(token, note.ID)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "v2") {
		t.Fatalf("current detail after re-render: %d %s", rec.Code, rec.Body.String())
	}
	otherTag := e.createTagAPI(alice, "Tag only")
	if _, err := e.DB.DB.Exec(
		"UPDATE notes SET render_status = 'ready', render_error = NULL, rendered_revision = revision WHERE id = $1",
		note.ID,
	); err != nil {
		t.Fatalf("mark render ready: %v", err)
	}
	e.updateNoteWithTags(alice, note.ID, updated.Revision, "body v2", []string{tag.ID, otherTag.ID})
	rec = serve(e, newRequest(e, http.MethodGet, collectionNotePath(token, note.ID)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "v2") {
		t.Fatalf("tag-only change took page offline: %d %s", rec.Code, rec.Body.String())
	}
	rec = serve(e, newRequest(e, http.MethodGet, collectionAssetPath(token, note.ID, "pic.png")))
	if rec.Code != http.StatusOK {
		t.Fatalf("tag-only change took asset offline: %d %s", rec.Code, rec.Body.String())
	}

	// Titles are escaped in the collection page.
	evilTitle := `<script>alert("x")</script>`
	evil := e.createNoteWithTags(alice, evilTitle, "evil body", []string{tag.ID})
	writeMarkedPage(e, alice, evil.ID, `<html><body>safe</body></html>`)
	rec = serve(e, newRequest(e, http.MethodGet, collectionPath(token)))
	body := rec.Body.String()
	if strings.Contains(body, `<script>alert`) {
		t.Fatalf("collection page contains raw title markup:\n%s", body)
	}
	if !strings.Contains(body, `&lt;script&gt;`) {
		t.Fatalf("collection page missing escaped title:\n%s", body)
	}
	assertSensitiveHeaders(t, rec)

	// An expired short link is dead for list, detail, and asset.
	short := e.createTagShare(alice, tag.ID, "30m")
	shortToken := tagShareToken(t, short.Path)
	rec = serve(e, newRequest(e, http.MethodGet, collectionPath(shortToken)))
	if rec.Code != http.StatusOK {
		t.Fatalf("short link before expiry: %d %s", rec.Code, rec.Body.String())
	}
	rec = serve(e, newRequest(e, http.MethodGet, collectionNotePath(shortToken, note.ID)))
	if rec.Code != http.StatusOK {
		t.Fatalf("short detail before expiry: %d %s", rec.Code, rec.Body.String())
	}
	rec = serve(e, newRequest(e, http.MethodGet, collectionAssetPath(shortToken, note.ID, "pic.png")))
	if rec.Code != http.StatusOK {
		t.Fatalf("short asset before expiry: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := e.DB.DB.Exec(
		"UPDATE tag_share_links SET expires_at = $1 WHERE id = $2",
		time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), short.ID,
	); err != nil {
		t.Fatalf("expire link: %v", err)
	}
	for _, target := range []string{
		collectionPath(shortToken),
		collectionNotePath(shortToken, note.ID),
		collectionAssetPath(shortToken, note.ID, "pic.png"),
	} {
		rec = serve(e, newRequest(e, http.MethodGet, target))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("expired target %s: %d, want 404", target, rec.Code)
		}
		assertSensitiveHeaders(t, rec)
	}

	// Revoking the long link is also immediate for every response.
	e.revokeTagShare(alice, tag.ID, sh.ID)
	for _, target := range []string{
		collectionPath(token),
		collectionNotePath(token, note.ID),
		collectionAssetPath(token, note.ID, "pic.png"),
	} {
		rec = serve(e, newRequest(e, http.MethodGet, target))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("revoked target %s: %d, want 404", target, rec.Code)
		}
		assertSensitiveHeaders(t, rec)
	}

	// Legacy single-note shares still serve unmarked raw pages with the legacy cache policy.
	legacy := e.createNote(alice, "Legacy", "legacy body")
	writePageFile(e, alice, legacy.ID, `<html><body>legacy raw</body></html>`)
	writeAssetFile(e, alice, legacy.ID, "legacy.png", pngMagic)
	legacyShare := e.shareNote(alice, legacy.ID)
	rec = serve(e, newRequest(e, http.MethodGet, sharePath(legacyShare.Token)))
	if rec.Code != http.StatusOK || rec.Body.String() != `<html><body>legacy raw</body></html>` {
		t.Fatalf("legacy page: %d %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("legacy page Cache-Control = %q, want no-cache", got)
	}
	if got := rec.Header().Get("Referrer-Policy"); got != "no-referrer" {
		t.Fatalf("legacy page Referrer-Policy = %q, want no-referrer", got)
	}
	rec = serve(e, newRequest(e, http.MethodGet, sharePath(legacyShare.Token)+"assets/legacy.png"))
	if rec.Code != http.StatusOK || string(rec.Body.Bytes()) != string(pngMagic) {
		t.Fatalf("legacy asset: %d %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
		t.Fatalf("legacy asset Cache-Control = %q, want no-cache", got)
	}
}
