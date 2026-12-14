package httpapi_test

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"notebook/internal/config"
	"notebook/internal/httpapi"
)

func TestHealthz(t *testing.T) {
	h := httpapi.New(config.Config{DataDir: t.TempDir()}, httpapi.Deps{})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/healthz", nil))
	if w.Code != 200 {
		t.Fatalf("code %d", w.Code)
	}
	var body struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q: %v", w.Body.String(), err)
	}
	if !body.OK {
		t.Fatalf("body %q: want {\"ok\":true}", w.Body.String())
	}
}
