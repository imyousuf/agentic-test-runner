package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/imyousuf/agentic-test-runner/internal/extension"
)

// The person's own browser is answered for only to a caller with the token.
func TestThePersonsBrowserNeedsTheToken(t *testing.T) {
	hub := extension.NewHub(extension.NewStore(filepath.Join(t.TempDir(), "tokens.json")), extension.NewPairing())
	s := &Server{abilities: &abilities{hub: hub, mcpToken: "atrm_secret"}}

	get := func(path, auth string, h http.HandlerFunc) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		h(w, r)
		return w
	}
	note := func(w *httptest.ResponseRecorder) string {
		var body struct {
			Data struct{ Note string } `json:"data"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		return body.Data.Note
	}

	for _, auth := range []string{"", "Bearer wrong", "Basic atrm_secret"} {
		if w := get("/api/v1/watch/status", auth, s.handleWatchStatus); w.Code != http.StatusUnauthorized {
			t.Fatalf("watch status with %q: %d", auth, w.Code)
		}
		if n := note(get("/api/v1/tabs", auth, s.handleTabs)); !strings.Contains(n, "token") {
			t.Fatalf("tabs with %q did not say the token is needed: %q", auth, n)
		}
	}
	for _, auth := range []string{"Bearer atrm_secret", "bearer atrm_secret"} {
		if n := note(get("/api/v1/tabs", auth, s.handleTabs)); !strings.Contains(n, "no extension is connected") {
			t.Fatalf("tabs with %q: %q", auth, n)
		}
	}
}
