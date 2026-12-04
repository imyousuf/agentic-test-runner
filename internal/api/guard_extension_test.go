package api

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/imyousuf/agentic-test-runner/internal/extension"
)

// The guard's one exception: the extension's WebSocket, from the exact
// extension origin. Everything else an extension origin sends is refused as
// before, and the exception itself still needs the paired token.

const extOrigin = "chrome-extension://" + extension.DefaultExtensionID

func newGuardedDaemon(t *testing.T) (*httptest.Server, *extension.Hub) {
	t.Helper()
	hub := extension.NewHub(extension.NewStore(filepath.Join(t.TempDir(), "tokens.json")), extension.NewPairing())
	s := &Server{mux: http.NewServeMux(), abilities: &abilities{hub: hub}}
	s.mux.HandleFunc(extension.WSPath, hub.ServeWS)
	ok := func(w http.ResponseWriter, r *http.Request) { writeSuccess(w, "ok") }
	s.mux.HandleFunc("/api/v1/health", ok)
	s.mux.HandleFunc("/api/v1/eval", ok)
	s.mux.HandleFunc("/api/v1/extension/pair", ok)
	s.mux.HandleFunc("/api/v1/tabs", ok)
	s.mux.HandleFunc(MCPPath, ok)
	srv := httptest.NewServer(guardWith("", s.mux, s.extensionCrossOK))
	t.Cleanup(func() { hub.Close(); srv.Close() })
	return srv, hub
}

// browserHeaders are what Chrome sends for a request from an extension's
// service worker: its origin, and (for a WebSocket or fetch to another
// origin) Sec-Fetch-Site: cross-site.
func browserHeaders(origin string) http.Header {
	h := http.Header{}
	h.Set("Origin", origin)
	h.Set("Sec-Fetch-Site", "cross-site")
	return h
}

func dialWS(srv *httptest.Server, h http.Header) (*websocket.Conn, *http.Response, error) {
	u := "ws" + strings.TrimPrefix(srv.URL, "http") + extension.WSPath
	return websocket.DefaultDialer.Dial(u, h)
}

func TestGuardRefusesAnUnknownExtensionOrigin(t *testing.T) {
	srv, _ := newGuardedDaemon(t)
	for _, o := range []string{
		"chrome-extension://cccccccccccccccccccccccccccccccc",
		"chrome-extension://" + extension.DefaultExtensionID + ".evil",
		"https://evil.example",
	} {
		_, resp, err := dialWS(srv, browserHeaders(o))
		if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s reached the extension socket: %v %v", o, resp, err)
		}
	}
}

func TestGuardLetsThePairedExtensionInButNotWithoutAToken(t *testing.T) {
	srv, hub := newGuardedDaemon(t)
	for _, first := range []map[string]string{
		{"type": "hello"},
		{"type": "hello", "token": "atrx_made_up"},
		{"type": "tabs"},
	} {
		c, resp, err := dialWS(srv, browserHeaders(extOrigin))
		if err != nil {
			t.Fatalf("the extension origin did not get past the guard: %v %v", resp, err)
		}
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		var m map[string]any
		if err := c.ReadJSON(&m); err != nil || m["type"] != "challenge" {
			t.Fatalf("no challenge first: %v %v", m, err)
		}
		_ = c.WriteJSON(first)
		m = nil
		err = c.ReadJSON(&m)
		var ce *websocket.CloseError
		if !errors.As(err, &ce) || ce.Code != extension.CloseAuth {
			t.Fatalf("first message %v: want close %d, got %v %v", first, extension.CloseAuth, m, err)
		}
		c.Close()
	}

	// With a paired token, the same origin is welcomed.
	p, token, err := hub.Store.Add("test", extOrigin)
	if err != nil {
		t.Fatal(err)
	}
	c, _, err := dialWS(srv, browserHeaders(extOrigin))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	var ch struct{ Nonce string }
	if err := c.ReadJSON(&ch); err != nil {
		t.Fatal(err)
	}
	// The proof the extension makes: HMAC keyed with the token's SHA-256.
	sum := sha256.Sum256([]byte(token))
	en := strings.Repeat("e", 43)
	mac := hmac.New(sha256.New, []byte(hex.EncodeToString(sum[:])))
	mac.Write([]byte("atr-ext-client|" + ch.Nonce + "|" + en))
	_ = c.WriteJSON(map[string]string{"type": "hello", "profile": p.Name, "nonce": en, "proof": hex.EncodeToString(mac.Sum(nil))})
	var m map[string]any
	if err := c.ReadJSON(&m); err != nil || m["type"] != "welcome" {
		t.Fatalf("paired token refused: %v %v", m, err)
	}
}

func TestGuardStillRefusesTheExtensionOriginElsewhere(t *testing.T) {
	srv, _ := newGuardedDaemon(t)
	cases := []struct{ method, path string }{
		{"GET", "/api/v1/health"},
		{"GET", "/api/v1/tabs"},
		{"POST", "/api/v1/eval"},
		{"POST", "/api/v1/extension/pair"}, // codes are for the terminal, not the extension
		{"POST", MCPPath},
		{"POST", extension.WSPath}, // the exception is for the GET upgrade only
	}
	for _, c := range cases {
		req, _ := http.NewRequest(c.method, srv.URL+c.path, strings.NewReader("{}"))
		req.Header = browserHeaders(extOrigin)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s %s from the extension origin: %d, want 403", c.method, c.path, resp.StatusCode)
		}
	}
}

func TestGuardStillChecksHostOnTheExtensionRoute(t *testing.T) {
	srv, _ := newGuardedDaemon(t)
	req := httptest.NewRequest("GET", extension.WSPath, nil)
	req.Host = "evil.example:9333"
	req.Header = browserHeaders(extOrigin)
	rec := httptest.NewRecorder()
	srv.Config.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("DNS-rebound name reached the extension route: %d", rec.Code)
	}
}
