package api

import (
	"encoding/json"
	"io"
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

// A client sends the token only to a daemon that proves it holds it.
func TestTheTokenGoesOnlyToADaemonThatProvesIt(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if _, err := loadOrCreateMCPToken(); err != nil {
		t.Fatal(err)
	}
	token := ReadMCPToken()

	real := &Server{abilities: &abilities{mcpToken: token}}
	realSrv := httptest.NewServer(http.HandlerFunc(real.handleWhoAmI))
	defer realSrv.Close()
	real.endpoint = realSrv.URL
	if TokenFor(realSrv.URL) != token {
		t.Fatal("the real daemon was not trusted")
	}

	// A process on another port relays the real daemon's answer, or
	// redirects to it: the proof names the real daemon's port, not its own.
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("redirect") != "" {
			http.Redirect(w, r, realSrv.URL+r.URL.Path+"?"+r.URL.RawQuery, http.StatusFound)
			return
		}
		resp, err := http.Get(realSrv.URL + r.URL.Path + "?" + r.URL.RawQuery)
		if err != nil {
			t.Error(err)
			return
		}
		defer resp.Body.Close()
		_, _ = io.Copy(w, resp.Body)
	}))
	defer relay.Close()
	if TokenFor(relay.URL) != "" {
		t.Fatal("a relayed proof was accepted")
	}

	// It asks every time: the daemon going away is noticed at once.
	realSrv.Close()
	if TokenFor(realSrv.URL) != "" {
		t.Fatal("a daemon that has gone was still trusted")
	}

	// Something else on a port: it answers, but cannot prove the token.
	var got []string
	impostor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("Authorization"))
		writeSuccess(w, map[string]string{"proof": strings.Repeat("0", 64)})
	}))
	defer impostor.Close()
	if TokenFor(impostor.URL) != "" {
		t.Fatal("an impostor was given the token")
	}
	for _, a := range got {
		if a != "" {
			t.Fatalf("the token reached the impostor: %q", a)
		}
	}
}
