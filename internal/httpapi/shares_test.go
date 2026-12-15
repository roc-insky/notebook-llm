package httpapi_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"notebook/internal/auth"
	"notebook/internal/store"
)

// shareBody is the create response: the only place the raw token ever appears.
type shareBody struct {
	ID        string    `json:"id"`
	NoteID    string    `json:"noteId"`
	Token     string    `json:"token"`
	Path      string    `json:"path"`
	URL       string    `json:"url"`
	CreatedAt time.Time `json:"createdAt"`
	ExpiresAt time.Time `json:"expiresAt"`
}

type shareItemBody struct {
	ID        string    `json:"id"`
	NoteID    string    `json:"noteId"`
	CreatedAt time.Time `json:"createdAt"`
	ExpiresAt time.Time `json:"expiresAt"`
}

type shareListBody struct {
	Items []shareItemBody `json:"items"`
}

// shareNote mints one link through the API and decodes the response.
func (e *testEnv) shareNote(u store.User, noteID string) shareBody {
	e.T.Helper()
	rec := serveAs(e, u, http.MethodPost, "/api/notes/"+noteID+"/share")
	if rec.Code != http.StatusCreated {
		e.T.Fatalf("create share: %d %s", rec.Code, rec.Body.String())
	}
	return decodeJSON[shareBody](e.T, rec)
}

func TestShareCreateRequiresOwner(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw-alice", store.RoleUser)
	bob := e.newUser("bob", "pw-bob", store.RoleUser)
	n := e.createNote(alice, "diary", "secret")

	if rec := serve(e, newRequest(e, http.MethodPost, "/api/notes/"+n.ID+"/share")); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous create: %d, want 401", rec.Code)
	}
	if rec := serveAs(e, bob, http.MethodPost, "/api/notes/"+n.ID+"/share"); rec.Code != http.StatusNotFound {
		t.Fatalf("bob create: %d, want 404", rec.Code)
	}
	for _, id := range []string{strings.ToLower(n.ID), "not-a-ulid"} {
		if rec := serveAs(e, alice, http.MethodPost, "/api/notes/"+id+"/share"); rec.Code != http.StatusNotFound {
			t.Fatalf("create for id %q: %d, want 404", id, rec.Code)
		}
	}

	// A trashed note cannot be shared: the link would outlive the owner's
	// decision to delete it.
	if rec := serveAs(e, alice, http.MethodDelete, "/api/notes/"+n.ID); rec.Code != http.StatusNoContent {
		t.Fatalf("delete note: %d %s", rec.Code, rec.Body.String())
	}
	if rec := serveAs(e, alice, http.MethodPost, "/api/notes/"+n.ID+"/share"); rec.Code != http.StatusNotFound {
		t.Fatalf("create for trashed note: %d, want 404", rec.Code)
	}
}

func TestShareCreateReturnsCapabilityURL(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw-alice", store.RoleUser)
	n := e.createNote(alice, "diary", "secret")

	before := time.Now().UTC()
	sh := e.shareNote(alice, n.ID)
	after := time.Now().UTC()

	if !strings.HasPrefix(sh.Token, store.ShareTokenPrefix) || len(sh.Token) < 20 {
		t.Fatalf("token = %q", sh.Token)
	}
	if !strings.HasPrefix(sh.ID, "s-") {
		t.Fatalf("id = %q, want s- prefix", sh.ID)
	}
	if sh.NoteID != n.ID {
		t.Fatalf("noteId = %q, want %q", sh.NoteID, n.ID)
	}
	if want := "/s/" + sh.Token + "/"; sh.Path != want {
		t.Fatalf("path = %q, want %q", sh.Path, want)
	}
	if want := "http://example.com" + sh.Path; sh.URL != want {
		t.Fatalf("url = %q, want %q", sh.URL, want)
	}
	lo, hi := before.Add(30*time.Minute-time.Second), after.Add(30*time.Minute+time.Second)
	if sh.ExpiresAt.Before(lo) || sh.ExpiresAt.After(hi) {
		t.Fatalf("expiresAt = %s, want ~%s", sh.ExpiresAt, before.Add(30*time.Minute))
	}
}

func TestShareURLHonoursForwardedProto(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw-alice", store.RoleUser)
	n := e.createNote(alice, "diary", "secret")

	req := newRequest(e, http.MethodPost, "/api/notes/"+n.ID+"/share")
	req.AddCookie(sessionCookieFor(e, alice))
	req.Header.Set("X-Forwarded-Proto", "https")
	rec := serve(e, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create share: %d %s", rec.Code, rec.Body.String())
	}
	sh := decodeJSON[shareBody](t, rec)
	if !strings.HasPrefix(sh.URL, "https://example.com/s/") {
		t.Fatalf("url = %q, want https scheme", sh.URL)
	}
}

func TestShareListAndRevoke(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw-alice", store.RoleUser)
	bob := e.newUser("bob", "pw-bob", store.RoleUser)
	n := e.createNote(alice, "diary", "secret")

	one := e.shareNote(alice, n.ID)
	two := e.shareNote(alice, n.ID)

	rec := serveAs(e, alice, http.MethodGet, "/api/notes/"+n.ID+"/shares")
	if rec.Code != http.StatusOK {
		t.Fatalf("list: %d %s", rec.Code, rec.Body.String())
	}
	list := decodeJSON[shareListBody](t, rec)
	if len(list.Items) != 2 {
		t.Fatalf("items = %d, want 2", len(list.Items))
	}
	ids := map[string]bool{}
	for _, it := range list.Items {
		ids[it.ID] = true
	}
	if !ids[one.ID] || !ids[two.ID] {
		t.Fatalf("list ids = %+v, want %s and %s", list.Items, one.ID, two.ID)
	}
	// The raw token is not recoverable from the list: only the hash is stored.
	if strings.Contains(rec.Body.String(), one.Token) || strings.Contains(rec.Body.String(), two.Token) {
		t.Fatalf("list leaked a raw token: %s", rec.Body.String())
	}
	for _, it := range list.Items {
		if it.NoteID != n.ID {
			t.Fatalf("item noteId = %q, want %q", it.NoteID, n.ID)
		}
	}

	if rec := serveAs(e, bob, http.MethodGet, "/api/notes/"+n.ID+"/shares"); rec.Code != http.StatusNotFound {
		t.Fatalf("bob list: %d, want 404", rec.Code)
	}
	if rec := serveAs(e, bob, http.MethodDelete, "/api/notes/"+n.ID+"/shares/"+one.ID); rec.Code != http.StatusNotFound {
		t.Fatalf("bob revoke: %d, want 404", rec.Code)
	}

	if rec := serveAs(e, alice, http.MethodDelete, "/api/notes/"+n.ID+"/shares/"+one.ID); rec.Code != http.StatusNoContent {
		t.Fatalf("revoke: %d %s, want 204", rec.Code, rec.Body.String())
	}
	rec = serveAs(e, alice, http.MethodGet, "/api/notes/"+n.ID+"/shares")
	if list := decodeJSON[shareListBody](t, rec); len(list.Items) != 1 || list.Items[0].ID != two.ID {
		t.Fatalf("list after revoke = %+v", list.Items)
	}
	if rec := serveAs(e, alice, http.MethodDelete, "/api/notes/"+n.ID+"/shares/"+one.ID); rec.Code != http.StatusNotFound {
		t.Fatalf("revoke twice: %d, want 404", rec.Code)
	}
}

func TestShareListRejectsNonOwnerAndAnonymous(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw-alice", store.RoleUser)
	n := e.createNote(alice, "diary", "secret")

	if rec := serve(e, newRequest(e, http.MethodGet, "/api/notes/"+n.ID+"/shares")); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous list: %d, want 401", rec.Code)
	}
}

// TestShareTokenIsNotAnAPICredential pins Review Focus #1: the token authorises
// exactly one URL subtree, not the JSON API.
func TestShareTokenIsNotAnAPICredential(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw-alice", store.RoleUser)
	n := e.createNote(alice, "diary", "secret")
	sh := e.shareNote(alice, n.ID)

	req := newRequest(e, http.MethodGet, "/api/notes")
	req.Header.Set("Authorization", "Bearer "+sh.Token)
	if rec := serve(e, req); rec.Code != http.StatusUnauthorized {
		t.Fatalf("bearer share token: %d, want 401", rec.Code)
	}

	req = newRequest(e, http.MethodGet, "/api/notes")
	req.AddCookie(&http.Cookie{Name: auth.CookieName, Value: sh.Token})
	if rec := serve(e, req); rec.Code != http.StatusUnauthorized {
		t.Fatalf("sid share token: %d, want 401", rec.Code)
	}
}
