package httpapi_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"notebook/internal/store"
)

type tagShareCreateBody struct {
	ID        string     `json:"id"`
	URL       string     `json:"url"`
	Path      string     `json:"path"`
	CreatedAt time.Time  `json:"createdAt"`
	ExpiresAt *time.Time `json:"expiresAt"`
}

type tagShareItemBody struct {
	ID        string     `json:"id"`
	Lifetime  string     `json:"lifetime"`
	CreatedAt time.Time  `json:"createdAt"`
	ExpiresAt *time.Time `json:"expiresAt"`
}

type tagShareListBody struct {
	Items []tagShareItemBody `json:"items"`
}

func tagTokenHash(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func (e *testEnv) createTagShare(u store.User, tagID, lifetime string) tagShareCreateBody {
	e.T.Helper()
	rec := serveAs(e, u, http.MethodPost, "/api/tags/"+tagID+"/shares",
		jsonBody(e.T, map[string]any{"lifetime": lifetime}))
	if rec.Code != http.StatusCreated {
		e.T.Fatalf("create tag share %q: %d %s", lifetime, rec.Code, rec.Body.String())
	}
	return decodeJSON[tagShareCreateBody](e.T, rec)
}

func (e *testEnv) listTagShares(u store.User, tagID string) []tagShareItemBody {
	e.T.Helper()
	rec := serveAs(e, u, http.MethodGet, "/api/tags/"+tagID+"/shares")
	if rec.Code != http.StatusOK {
		e.T.Fatalf("list tag shares: %d %s", rec.Code, rec.Body.String())
	}
	return decodeJSON[tagShareListBody](e.T, rec).Items
}

func (e *testEnv) revokeTagShare(u store.User, tagID, shareID string) {
	e.T.Helper()
	rec := serveAs(e, u, http.MethodDelete, "/api/tags/"+tagID+"/shares/"+shareID)
	if rec.Code != http.StatusNoContent {
		e.T.Fatalf("revoke tag share: %d %s", rec.Code, rec.Body.String())
	}
}

func (e *testEnv) replaceTagShare(u store.User, tagID, shareID string) tagShareCreateBody {
	e.T.Helper()
	rec := serveAs(e, u, http.MethodPost, "/api/tags/"+tagID+"/shares/"+shareID+"/replace")
	if rec.Code != http.StatusCreated {
		e.T.Fatalf("replace tag share: %d %s", rec.Code, rec.Body.String())
	}
	return decodeJSON[tagShareCreateBody](e.T, rec)
}

func tagShareToken(t *testing.T, path string) string {
	t.Helper()
	const prefix, suffix = "/collections/", "/"
	if !strings.HasPrefix(path, prefix) || !strings.HasSuffix(path, suffix) {
		t.Fatalf("path = %q, want %s<token>/", path, prefix)
	}
	token := strings.TrimSuffix(strings.TrimPrefix(path, prefix), suffix)
	if token == "" {
		t.Fatalf("empty token in path %q", path)
	}
	return token
}

func serveAsWithHeader(e *testEnv, u store.User, method, target, header, value string, body ...string) *httptest.ResponseRecorder {
	e.T.Helper()
	req := newRequest(e, method, target, body...)
	req.AddCookie(sessionCookieFor(e, u))
	req.Header.Set(header, value)
	return serve(e, req)
}

func TestTagShareHTTPLifecycle(t *testing.T) {
	e := newTestServer(t)
	alice := e.newUser("alice", "pw-alice", store.RoleUser)
	bob := e.newUser("bob", "pw-bob", store.RoleUser)
	work := e.createTagAPI(alice, "Work")
	other := e.createTagAPI(alice, "Other")
	bobTag := e.createTagAPI(bob, "BobTag")

	// The collection API is account-only and every failure to prove ownership
	// is a plain 404, never a hint that the tag or link exists.
	checks := []struct {
		user   *store.User
		method string
		target string
		body   string
		want   int
	}{
		{nil, http.MethodGet, "/api/tags/" + work.ID + "/shares", "", http.StatusUnauthorized},
		{nil, http.MethodPost, "/api/tags/" + work.ID + "/shares", `{"lifetime":"30m"}`, http.StatusUnauthorized},
		{nil, http.MethodDelete, "/api/tags/" + work.ID + "/shares/ts-x", "", http.StatusUnauthorized},
		{nil, http.MethodPost, "/api/tags/" + work.ID + "/shares/ts-x/replace", "", http.StatusUnauthorized},
		{&bob, http.MethodGet, "/api/tags/" + work.ID + "/shares", "", http.StatusNotFound},
		{&bob, http.MethodPost, "/api/tags/" + work.ID + "/shares", `{"lifetime":"30m"}`, http.StatusNotFound},
		{&bob, http.MethodDelete, "/api/tags/" + work.ID + "/shares/ts-x", "", http.StatusNotFound},
		{&bob, http.MethodPost, "/api/tags/" + work.ID + "/shares/ts-x/replace", "", http.StatusNotFound},
		{&alice, http.MethodPost, "/api/tags/" + bobTag.ID + "/shares", `{"lifetime":"30m"}`, http.StatusNotFound},
		{&alice, http.MethodPost, "/api/tags/" + work.ID + "/shares", `{"lifetime":"1h"}`, http.StatusBadRequest},
		{&alice, http.MethodPost, "/api/tags/" + work.ID + "/shares", `{"lifetime":`, http.StatusBadRequest},
	}
	for _, c := range checks {
		var rec *httptest.ResponseRecorder
		if c.user == nil {
			rec = serve(e, newRequest(e, c.method, c.target, c.body))
		} else {
			rec = serveAs(e, *c.user, c.method, c.target, c.body)
		}
		if rec.Code != c.want {
			t.Fatalf("%s %s: %d %s, want %d", c.method, c.target, rec.Code, rec.Body.String(), c.want)
		}
	}

	before := time.Now().UTC()
	short := e.createTagShare(alice, work.ID, "30m")
	after := time.Now().UTC()
	shortToken := tagShareToken(t, short.Path)
	if !strings.HasPrefix(shortToken, "ct_") || len(shortToken) < 20 {
		t.Fatalf("collection token = %q, want ct_ prefix and sufficient entropy", shortToken)
	}
	if short.ID == "" {
		t.Fatal("created share has empty id")
	}
	if want := "http://example.com" + short.Path; short.URL != want {
		t.Fatalf("url = %q, want %q", short.URL, want)
	}
	if short.ExpiresAt == nil {
		t.Fatal("30m share expiresAt = nil")
	}
	lo, hi := before.Add(30*time.Minute-time.Second), after.Add(30*time.Minute+time.Second)
	if short.ExpiresAt.Before(lo) || short.ExpiresAt.After(hi) {
		t.Fatalf("expiresAt = %s, want ~%s", short.ExpiresAt, before.Add(30*time.Minute))
	}
	var stored string
	if err := e.DB.QueryRow("SELECT token_hash FROM tag_share_links WHERE id = $1", short.ID).Scan(&stored); err != nil {
		t.Fatalf("select tag share token_hash: %v", err)
	}
	if stored != tagTokenHash(shortToken) || stored == shortToken {
		t.Fatalf("stored token_hash = %q, want sha256 hex of raw token", stored)
	}

	// Long links serialize expiresAt as null.
	rec := serveAs(e, alice, http.MethodPost, "/api/tags/"+work.ID+"/shares",
		jsonBody(t, map[string]any{"lifetime": "long"}))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create long share: %d %s", rec.Code, rec.Body.String())
	}
	var rawCreate map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &rawCreate); err != nil {
		t.Fatalf("decode raw create: %v", err)
	}
	if string(rawCreate["expiresAt"]) != "null" {
		t.Fatalf("long expiresAt raw = %s, want null", rawCreate["expiresAt"])
	}
	if _, ok := rawCreate["token"]; ok {
		t.Fatalf("create response exposes a token field: %s", rec.Body.String())
	}
	long := decodeJSON[tagShareCreateBody](t, rec)
	longToken := tagShareToken(t, long.Path)
	if longToken == shortToken {
		t.Fatal("long share reused the short share token")
	}

	// List shows type and times, never the capability URL or token.
	listRec := serveAs(e, alice, http.MethodGet, "/api/tags/"+work.ID+"/shares")
	if listRec.Code != http.StatusOK {
		t.Fatalf("list: %d %s", listRec.Code, listRec.Body.String())
	}
	if strings.Contains(listRec.Body.String(), shortToken) || strings.Contains(listRec.Body.String(), longToken) {
		t.Fatalf("list leaked raw token: %s", listRec.Body.String())
	}
	var rawList struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &rawList); err != nil {
		t.Fatalf("decode raw list: %v", err)
	}
	if len(rawList.Items) != 2 {
		t.Fatalf("raw list items = %d, want 2", len(rawList.Items))
	}
	for _, item := range rawList.Items {
		for _, forbidden := range []string{"url", "path", "token", "tokenHash"} {
			if _, ok := item[forbidden]; ok {
				t.Fatalf("list item exposes %q: %v", forbidden, item)
			}
		}
	}
	items := decodeJSON[tagShareListBody](t, listRec).Items
	byID := map[string]tagShareItemBody{}
	for _, item := range items {
		byID[item.ID] = item
	}
	if it, ok := byID[short.ID]; !ok || it.Lifetime != "30m" || it.ExpiresAt == nil || !it.ExpiresAt.Equal(*short.ExpiresAt) {
		t.Fatalf("short list item = %+v, ok %v", it, ok)
	}
	if it, ok := byID[long.ID]; !ok || it.Lifetime != "long" || it.ExpiresAt != nil {
		t.Fatalf("long list item = %+v, ok %v", it, ok)
	}

	// Replacing a long link issues a new capability and invalidates only the
	// specified old link.
	otherLong := e.createTagShare(alice, work.ID, "long")
	replaced := e.replaceTagShare(alice, work.ID, long.ID)
	replacedToken := tagShareToken(t, replaced.Path)
	if replaced.ID == long.ID || replacedToken == longToken {
		t.Fatal("replace did not create a fresh link")
	}
	if replaced.ExpiresAt != nil {
		t.Fatalf("replacement expiresAt = %v, want nil", replaced.ExpiresAt)
	}
	remaining := e.listTagShares(alice, work.ID)
	remainingIDs := map[string]bool{}
	for _, it := range remaining {
		remainingIDs[it.ID] = true
	}
	if remainingIDs[long.ID] || !remainingIDs[replaced.ID] || !remainingIDs[short.ID] || !remainingIDs[otherLong.ID] {
		t.Fatalf("shares after replace = %+v", remaining)
	}

	// A short link cannot be replaced, and the failure keeps it alive.
	rec = serveAs(e, alice, http.MethodPost, "/api/tags/"+work.ID+"/shares/"+short.ID+"/replace")
	if rec.Code != http.StatusConflict {
		t.Fatalf("replace short: %d %s, want 409", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "tag_share_not_replaceable") {
		t.Fatalf("replace short body = %s", rec.Body.String())
	}
	foundShort := false
	for _, it := range e.listTagShares(alice, work.ID) {
		if it.ID == short.ID {
			foundShort = true
		}
	}
	if !foundShort {
		t.Fatal("failed replacement removed the short link")
	}

	// Revoke immediately removes the link from list, and a second revoke is 404.
	e.revokeTagShare(alice, work.ID, replaced.ID)
	for _, it := range e.listTagShares(alice, work.ID) {
		if it.ID == replaced.ID {
			t.Fatalf("revoked link still listed: %+v", it)
		}
	}
	if rec := serveAs(e, alice, http.MethodDelete, "/api/tags/"+work.ID+"/shares/"+replaced.ID); rec.Code != http.StatusNotFound {
		t.Fatalf("revoke twice: %d, want 404", rec.Code)
	}

	// Note detail exposes which saved tags currently have a live collection link.
	rec = serveAs(e, alice, http.MethodPost, "/api/notes", jsonBody(t, map[string]any{
		"title": "shared", "body": "body", "tagIds": []string{work.ID, other.ID},
	}))
	if rec.Code != http.StatusConflict {
		t.Fatalf("create note with shared tag: %d %s, want 409", rec.Code, rec.Body.String())
	}
	conflict := decodeJSON[exposureErrorBody](t, rec)
	req := newRequest(e, http.MethodPost, "/api/notes", jsonBody(t, map[string]any{
		"title": "shared", "body": "body", "tagIds": []string{work.ID, other.ID},
	}))
	req.AddCookie(sessionCookieFor(e, alice))
	req.Header.Set("X-Tag-Exposure-Confirmation", conflict.Confirmation)
	rec = serve(e, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("confirmed create note: %d %s", rec.Code, rec.Body.String())
	}
	created := decodeJSON[noteJSON](t, rec)
	if strings.Join(sortedIDs(created.TagIDs), ",") != strings.Join(sortedIDs([]string{work.ID, other.ID}), ",") {
		t.Fatalf("note tagIds = %v", created.TagIDs)
	}
	if strings.Join(sortedIDs(created.SharedTagIDs), ",") != work.ID {
		t.Fatalf("note sharedTagIds = %v, want only %s", created.SharedTagIDs, work.ID)
	}
	// Revoking every work link clears work from sharedTagIds.
	e.revokeTagShare(alice, work.ID, short.ID)
	e.revokeTagShare(alice, work.ID, otherLong.ID)
	rec = serveAs(e, alice, http.MethodGet, "/api/notes/"+created.ID)
	if rec.Code != http.StatusOK {
		t.Fatalf("get note: %d %s", rec.Code, rec.Body.String())
	}
	fetched := decodeJSON[noteJSON](t, rec)
	if len(fetched.SharedTagIDs) != 0 {
		t.Fatalf("sharedTagIds after revoking all work links = %v, want empty", fetched.SharedTagIDs)
	}
	// A new link on other makes only other appear.
	e.createTagShare(alice, other.ID, "long")
	rec = serveAs(e, alice, http.MethodGet, "/api/notes/"+created.ID)
	fetched = decodeJSON[noteJSON](t, rec)
	if strings.Join(sortedIDs(fetched.SharedTagIDs), ",") != other.ID {
		t.Fatalf("sharedTagIds after sharing other = %v, want %s", fetched.SharedTagIDs, other.ID)
	}
}
