package httpapi_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"notebook/internal/store"
)

// sharePath is the canonical share URL for a token.
func sharePath(token string) string { return "/s/" + token + "/" }

func TestSharePageServesAnonymousPageAndAssets(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw-alice", store.RoleUser)
	n := e.createNote(alice, "diary", "secret")
	writePageFile(e, alice, n.ID, `<html><body><img src="assets/pic.png"></body></html>`)
	writeAssetFile(e, alice, n.ID, "pic.png", pngMagic)
	writeAssetFile(e, alice, n.ID, "notes.txt", []byte("hello"))
	sh := e.shareNote(alice, n.ID)

	// No cookie, no bearer token: the URL alone is the credential.
	rec := serve(e, newRequest(e, http.MethodGet, sharePath(sh.Token)))
	if rec.Code != http.StatusOK {
		t.Fatalf("page: %d %s", rec.Code, rec.Body.String())
	}
	if got, want := rec.Body.String(), `<html><body><img src="assets/pic.png"></body></html>`; got != want {
		t.Fatalf("page body = %q, want %q", got, want)
	}
	assertArtifactHeaders(t, rec)
	if got := rec.Header().Get("Referrer-Policy"); got != "no-referrer" {
		t.Fatalf("Referrer-Policy = %q, want no-referrer", got)
	}

	rec = serve(e, newRequest(e, http.MethodGet, sharePath(sh.Token)+"assets/pic.png"))
	if rec.Code != http.StatusOK {
		t.Fatalf("image: %d %s", rec.Code, rec.Body.String())
	}
	if got := rec.Body.Bytes(); string(got) != string(pngMagic) {
		t.Fatalf("image bytes = %q, want %q", got, pngMagic)
	}
	if got := rec.Header().Get("Content-Type"); got != "image/png" {
		t.Fatalf("image Content-Type = %q", got)
	}
	if got := rec.Header().Get("Content-Disposition"); got != "inline" {
		t.Fatalf("image Content-Disposition = %q, want inline", got)
	}

	rec = serve(e, newRequest(e, http.MethodGet, sharePath(sh.Token)+"assets/notes.txt"))
	if rec.Code != http.StatusOK {
		t.Fatalf("attachment: %d %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Disposition"); got != "attachment" {
		t.Fatalf("attachment Content-Disposition = %q, want attachment", got)
	}

	// A re-render is visible through the link immediately.
	writePageFile(e, alice, n.ID, `<html>v2</html>`)
	rec = serve(e, newRequest(e, http.MethodGet, sharePath(sh.Token)))
	if got := rec.Body.String(); got != `<html>v2</html>` {
		t.Fatalf("page after re-render = %q", got)
	}
}

func TestShareRedirectKeepsQuery(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw-alice", store.RoleUser)
	n := e.createNote(alice, "diary", "secret")
	sh := e.shareNote(alice, n.ID)

	rec := serve(e, newRequest(e, http.MethodGet, "/s/"+sh.Token))
	if rec.Code != http.StatusMovedPermanently {
		t.Fatalf("redirect: %d, want 301", rec.Code)
	}
	if got, want := rec.Header().Get("Location"), sharePath(sh.Token); got != want {
		t.Fatalf("Location = %q, want %q", got, want)
	}

	rec = serve(e, newRequest(e, http.MethodGet, "/s/"+sh.Token+"?print=1"))
	if got, want := rec.Header().Get("Location"), sharePath(sh.Token)+"?print=1"; got != want {
		t.Fatalf("Location = %q, want %q", got, want)
	}

	// A dead token 404s instead of redirecting to a dead page.
	if rec := serve(e, newRequest(e, http.MethodGet, "/s/sh_nope")); rec.Code != http.StatusNotFound {
		t.Fatalf("dead token redirect: %d, want 404", rec.Code)
	}

	rec = serve(e, newRequest(e, http.MethodPost, sharePath(sh.Token)))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST page: %d, want 405", rec.Code)
	}
	if got := rec.Header().Get("Allow"); got != "GET, HEAD" {
		t.Fatalf("Allow = %q, want %q", got, "GET, HEAD")
	}
}

func TestShareSubtreeDoesNotLeak(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw-alice", store.RoleUser)
	n := e.createNote(alice, "diary", "the-secret-body")
	writeAssetFile(e, alice, n.ID, "index.html", []byte("<html>asset index</html>"))
	sh := e.shareNote(alice, n.ID)
	base := sharePath(sh.Token)

	for _, target := range []string{base + "note.md", base + "assets"} {
		// The mux may clean the path first (e.g. /assets -> /assets/); the end
		// of the chain is what must be a 404.
		rec := serve(e, newRequest(e, http.MethodGet, target))
		switch rec.Code {
		case http.StatusMovedPermanently, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
			rec = serve(e, newRequest(e, http.MethodGet, rec.Header().Get("Location")))
		}
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s: %d, want 404", target, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "the-secret-body") {
			t.Fatalf("GET %s leaked the note body", target)
		}
	}

	// A dot-dot path is cleaned by the mux with a 301; follow it, and the end
	// of the chain must still be a 404 rather than the note source.
	rec := serve(e, newRequest(e, http.MethodGet, base+"assets/../note.md"))
	switch rec.Code {
	case http.StatusMovedPermanently, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		rec = serve(e, newRequest(e, http.MethodGet, rec.Header().Get("Location")))
	}
	if rec.Code != http.StatusNotFound {
		t.Fatalf("assets/../note.md: %d, want 404", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "the-secret-body") {
		t.Fatal("assets/../note.md leaked the note body")
	}

	// index.html under assets is a plain asset, not a directory index: it is
	// served by name and as an attachment.
	rec = serve(e, newRequest(e, http.MethodGet, base+"assets/index.html"))
	if rec.Code != http.StatusOK {
		t.Fatalf("assets/index.html: %d %s", rec.Code, rec.Body.String())
	}
	if got := rec.Body.String(); got != "<html>asset index</html>" {
		t.Fatalf("assets/index.html body = %q", got)
	}
	if got := rec.Header().Get("Content-Disposition"); got != "attachment" {
		t.Fatalf("assets/index.html Content-Disposition = %q, want attachment", got)
	}
}

func TestShareDeadLinksAre404(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw-alice", store.RoleUser)
	n := e.createNote(alice, "diary", "secret")
	writeAssetFile(e, alice, n.ID, "pic.png", pngMagic)

	t.Run("expired", func(t *testing.T) {
		raw, _, err := e.DB.CreateShareLink(context.Background(), alice.ID, n.ID, -time.Minute)
		if err != nil {
			t.Fatalf("CreateShareLink: %v", err)
		}
		if rec := serve(e, newRequest(e, http.MethodGet, sharePath(raw))); rec.Code != http.StatusNotFound {
			t.Fatalf("expired page: %d, want 404", rec.Code)
		}
		if rec := serve(e, newRequest(e, http.MethodGet, sharePath(raw)+"assets/pic.png")); rec.Code != http.StatusNotFound {
			t.Fatalf("expired asset: %d, want 404", rec.Code)
		}
	})

	t.Run("revoked", func(t *testing.T) {
		sh := e.shareNote(alice, n.ID)
		if rec := serveAs(e, alice, http.MethodDelete, "/api/notes/"+n.ID+"/shares/"+sh.ID); rec.Code != http.StatusNoContent {
			t.Fatalf("revoke: %d %s", rec.Code, rec.Body.String())
		}
		if rec := serve(e, newRequest(e, http.MethodGet, sharePath(sh.Token))); rec.Code != http.StatusNotFound {
			t.Fatalf("revoked page: %d, want 404", rec.Code)
		}
		if rec := serve(e, newRequest(e, http.MethodGet, sharePath(sh.Token)+"assets/pic.png")); rec.Code != http.StatusNotFound {
			t.Fatalf("revoked asset: %d, want 404", rec.Code)
		}
	})

	t.Run("trashed", func(t *testing.T) {
		sh := e.shareNote(alice, n.ID)
		if rec := serveAs(e, alice, http.MethodDelete, "/api/notes/"+n.ID); rec.Code != http.StatusNoContent {
			t.Fatalf("delete note: %d %s", rec.Code, rec.Body.String())
		}
		if rec := serve(e, newRequest(e, http.MethodGet, sharePath(sh.Token))); rec.Code != http.StatusNotFound {
			t.Fatalf("trashed page: %d, want 404", rec.Code)
		}
		if rec := serveAs(e, alice, http.MethodPost, "/api/notes/"+n.ID+"/share"); rec.Code != http.StatusNotFound {
			t.Fatalf("share a trashed note: %d, want 404", rec.Code)
		}
	})
}

// TestShareRouteFailsClosedOnBadBearer keeps the anonymous route from becoming
// a way to bypass bearer-token validation: withSession rejects a bad token
// before the mux is reached.
func TestShareRouteFailsClosedOnBadBearer(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw-alice", store.RoleUser)
	n := e.createNote(alice, "diary", "secret")
	sh := e.shareNote(alice, n.ID)

	req := newRequest(e, http.MethodGet, sharePath(sh.Token))
	req.Header.Set("Authorization", "Bearer nb_not-a-real-token")
	if rec := serve(e, req); rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad bearer on share page: %d, want 401", rec.Code)
	}
}
