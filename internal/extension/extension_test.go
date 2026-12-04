package extension

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const testOrigin = "chrome-extension://" + DefaultExtensionID

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }
func newClockedPairing() (*Pairing, *clock) {
	c := &clock{t: time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)}
	p := NewPairing()
	p.now = c.now
	return p, c
}

func TestCodeShape(t *testing.T) {
	p, _ := newClockedPairing()
	code, _, err := p.Issue()
	if err != nil {
		t.Fatal(err)
	}
	if len(code) != CodeLength || strings.Trim(code, codeAlphabet) != "" {
		t.Fatalf("code %q", code)
	}
}

func TestCodeIsSingleUseAndForgiving(t *testing.T) {
	p, _ := newClockedPairing()
	code, _, _ := p.Issue()
	if err := p.Redeem(strings.ToLower(code[:4]) + "-" + code[4:]); err != nil {
		t.Fatalf("hyphenated lower-case code refused: %v", err)
	}
	if err := p.Redeem(code); !errors.Is(err, ErrNoCode) {
		t.Fatalf("code reused: %v", err)
	}
}

func TestCodeExpires(t *testing.T) {
	p, c := newClockedPairing()
	code, exp, _ := p.Issue()
	if got := exp.Sub(c.now()); got != CodeTTL {
		t.Fatalf("ttl %v", got)
	}
	c.add(CodeTTL)
	if err := p.Redeem(code); !errors.Is(err, ErrCodeExpired) {
		t.Fatalf("expired code accepted: %v", err)
	}
	if err := p.Redeem(code); !errors.Is(err, ErrNoCode) {
		t.Fatalf("expired code not discarded: %v", err)
	}
}

func TestWrongGuessesDiscardTheCode(t *testing.T) {
	p, _ := newClockedPairing()
	code, _, _ := p.Issue()
	for i := 0; i < MaxCodeAttempts; i++ {
		if err := p.Redeem("ZZZZZZZZ"); !errors.Is(err, ErrWrongCode) {
			t.Fatalf("guess %d: %v", i, err)
		}
	}
	if err := p.Redeem(code); !errors.Is(err, ErrNoCode) {
		t.Fatalf("code survived %d wrong guesses: %v", MaxCodeAttempts, err)
	}
}

func TestRedeemRateLimit(t *testing.T) {
	p, c := newClockedPairing()
	for i := 0; i < MaxAttemptsPerWindow; i++ {
		if i%MaxCodeAttempts == 0 {
			if _, _, err := p.Issue(); err != nil {
				t.Fatal(err)
			}
		}
		_ = p.Redeem("ZZZZZZZZ")
	}
	code, _, err := p.Issue()
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Redeem(code); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("attempt %d not rate-limited: %v", MaxAttemptsPerWindow+1, err)
	}
	c.add(AttemptWindow)
	if err := p.Redeem(code); err != nil {
		t.Fatalf("after the window: %v", err)
	}
}

func TestIssueRateLimit(t *testing.T) {
	p, c := newClockedPairing()
	for i := 0; i < MaxIssues; i++ {
		if _, _, err := p.Issue(); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := p.Issue(); !errors.Is(err, ErrIssueLimited) {
		t.Fatalf("issue not limited: %v", err)
	}
	c.add(IssueWindow)
	if _, _, err := p.Issue(); err != nil {
		t.Fatal(err)
	}
}

func TestStoreModeOriginAndRevoke(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", TokensFileName)
	s := NewStore(path)
	p, token, err := s.Add("Work Chrome", testOrigin)
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != "work-chrome" {
		t.Fatalf("name %q", p.Name)
	}
	fi, err := os.Stat(path)
	// Windows has no Unix permission bits; Go reports 0666 there.
	if err != nil || (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600) {
		t.Fatalf("token file mode %v %v", fi.Mode(), err)
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), token) {
		t.Fatal("token stored in the clear")
	}
	p2, _, _ := s.Add("Work Chrome", testOrigin)
	if p2.Name != "work-chrome-2" {
		t.Fatalf("duplicate name %q", p2.Name)
	}
	if _, err := s.Verify(token, testOrigin); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Verify(token, "chrome-extension://"+strings.Repeat("a", 32)); !errors.Is(err, ErrBadToken) {
		t.Fatalf("token accepted from another origin: %v", err)
	}
	if ok, _ := s.Revoke("work-chrome"); !ok {
		t.Fatal("not revoked")
	}
	if _, err := s.Verify(token, testOrigin); !errors.Is(err, ErrBadToken) {
		t.Fatalf("revoked token accepted: %v", err)
	}
}

func TestOriginAllowlist(t *testing.T) {
	h := NewHub(nil, nil)
	t.Setenv(ExtensionIDsEnv, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb, not-an-id")
	for origin, want := range map[string]bool{
		testOrigin: true,
		"chrome-extension://bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb": true,
		"chrome-extension://cccccccccccccccccccccccccccccccc": false,
		"chrome-extension://not-an-id":                        false,
		"chrome-extension://" + DefaultExtensionID + "/":      false,
		"https://" + DefaultExtensionID:                       false,
		"null":                                                false,
		"":                                                    false,
	} {
		if got := h.OriginAllowed(origin); got != want {
			t.Errorf("%q: %v", origin, got)
		}
	}
}

// --- over a real WebSocket ---------------------------------------------------

type rig struct {
	hub *Hub
	srv *httptest.Server
	url string

	mu     sync.Mutex
	nonces map[*websocket.Conn]string // the daemon's challenge, per connection
}

func newRig(t *testing.T) *rig {
	t.Helper()
	h := NewHub(NewStore(filepath.Join(t.TempDir(), TokensFileName)), NewPairing())
	srv := httptest.NewServer(http.HandlerFunc(h.ServeWS))
	t.Cleanup(func() { h.Close(); srv.Close() })
	return &rig{hub: h, srv: srv, url: "ws" + strings.TrimPrefix(srv.URL, "http"), nonces: map[*websocket.Conn]string{}}
}

func (r *rig) dial(t *testing.T, origin string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	hdr := http.Header{}
	if origin != "" {
		hdr.Set("Origin", origin)
	}
	c, resp, err := websocket.DefaultDialer.Dial(r.url, hdr)
	if err != nil {
		return c, resp, err
	}
	m, err := readMsg(t, c)
	if err != nil || m.Type != "challenge" || len(m.Nonce) < 32 {
		t.Fatalf("no challenge first: %+v %v", m, err)
	}
	r.mu.Lock()
	r.nonces[c] = m.Nonce
	r.mu.Unlock()
	return c, resp, nil
}

// hello authenticates c as the extension does: it proves it holds token
// without sending it, and checks the daemon's proof in the welcome.
func (r *rig) hello(t *testing.T, c *websocket.Conn, profile, token string) (wire, error) {
	t.Helper()
	r.mu.Lock()
	dn := r.nonces[c]
	r.mu.Unlock()
	en := newNonce()
	key := hashToken(token)
	_ = c.WriteJSON(wire{Type: "hello", Profile: profile, Nonce: en, Proof: proof(key, "client", dn, en)})
	m, err := readMsg(t, c)
	if err == nil && m.Type == "welcome" && m.Proof != proof(key, "daemon", dn, en) {
		t.Fatalf("the daemon's proof does not check out: %+v", m)
	}
	return m, err
}

func readMsg(t *testing.T, c *websocket.Conn) (wire, error) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	var m wire
	err := c.ReadJSON(&m)
	return m, err
}

func closeCode(err error) int {
	var ce *websocket.CloseError
	if errors.As(err, &ce) {
		return ce.Code
	}
	return 0
}

func (r *rig) pair(t *testing.T) (*websocket.Conn, string, string) {
	t.Helper()
	code, _, err := r.hub.Pairing.Issue()
	if err != nil {
		t.Fatal(err)
	}
	c, _, err := r.dial(t, testOrigin)
	if err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	dn := r.nonces[c]
	r.mu.Unlock()
	en := newNonce()
	_ = c.WriteJSON(wire{Type: "pair", Label: "test", Nonce: en, Proof: pairProof(code, "client", dn, en)})
	m, err := readMsg(t, c)
	if err != nil || m.Type != "paired" || m.Token == "" {
		t.Fatalf("pair: %+v %v", m, err)
	}
	if m.Proof != pairProof(code, "daemon", dn, en) {
		t.Fatalf("the daemon's pairing proof does not check out: %+v", m)
	}
	return c, m.Profile, m.Token
}

func TestWSRefusesOtherOrigins(t *testing.T) {
	r := newRig(t)
	for _, o := range []string{"", "https://evil.example", "chrome-extension://cccccccccccccccccccccccccccccccc"} {
		_, resp, err := r.dial(t, o)
		if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
			t.Fatalf("origin %q: %v %v", o, resp, err)
		}
	}
}

func TestWSRequiresAuthFirst(t *testing.T) {
	r := newRig(t)
	_, profile, _ := r.pair(t)
	for _, first := range []wire{
		{Type: "tabs"}, {Type: "hello"}, {Type: "hello", Token: "atrx_forged"},
		// The token itself is no longer accepted on the wire, nor a proof
		// made without it, nor a replayed or too-short nonce.
		{Type: "hello", Profile: profile, Nonce: strings.Repeat("a", 43), Proof: "00"},
		{Type: "hello", Profile: profile, Nonce: "short", Proof: proof("k", "client", "x", "short")},
		{Type: "pair", Code: "AAAAAAAA"},
	} {
		c, _, err := r.dial(t, testOrigin)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.WriteJSON(first)
		_, err = readMsg(t, c)
		if code := closeCode(err); code != CloseAuth && code != ClosePair {
			t.Fatalf("first message %+v: close %d %v", first, code, err)
		}
		c.Close()
	}
	if tabs := r.hub.Tabs(); len(tabs) != 0 {
		t.Fatal(tabs)
	}
}

func TestPairHelloTabsExtractRevoke(t *testing.T) {
	r := newRig(t)
	changed := make(chan struct{}, 16)
	r.hub.OnTabs = func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	}
	c, profile, token := r.pair(t)
	c.Close()

	// Reconnect with the token, as the service worker does after a restart.
	c, _, err := r.dial(t, testOrigin)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if m, err := r.hello(t, c, profile, token); err != nil || m.Type != "welcome" || m.Profile != profile {
		t.Fatalf("hello: %+v %v", m, err)
	}
	_ = c.WriteJSON(wire{Type: "tabs", Tabs: []Tab{{TabID: 7, URL: "http://127.0.0.1/inbox", Title: "Inbox", Shared: true, Profile: "spoofed"}}})
	deadline := time.Now().Add(3 * time.Second)
	for len(r.hub.Tabs()) == 0 && time.Now().Before(deadline) {
		select {
		case <-changed:
		case <-time.After(50 * time.Millisecond):
		}
	}
	tabs := r.hub.Tabs()
	if len(tabs) != 1 || tabs[0].Profile != profile || !tabs[0].Shared {
		t.Fatalf("tabs %+v", tabs)
	}

	// Extract round trip: the hub sends a spec, the extension answers.
	go func() {
		m, err := readMsg(t, c)
		if err != nil || m.Type != "extract" || m.TabID != 7 {
			return
		}
		_ = c.WriteJSON(wire{Type: "result", ID: m.ID, OK: true, Snapshot: json.RawMessage(`{"title":"Inbox"}`)})
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	snap, err := r.hub.Extract(ctx, profile, 7, json.RawMessage(`{}`))
	if err != nil || string(snap) != `{"title":"Inbox"}` {
		t.Fatalf("extract %s %v", snap, err)
	}

	// Revoke: the live connection is closed with CloseAuth, and the token
	// no longer works.
	if ok, err := r.hub.Revoke(profile); !ok || err != nil {
		t.Fatalf("revoke %v %v", ok, err)
	}
	if _, err := readMsg(t, c); closeCode(err) != CloseAuth {
		t.Fatalf("revoked connection not closed with %d: %v", CloseAuth, err)
	}
	c2, _, err := r.dial(t, testOrigin)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	if _, err := r.hello(t, c2, profile, token); closeCode(err) != CloseAuth {
		t.Fatalf("revoked token accepted: %v", err)
	}
	if _, err := r.hub.Extract(ctx, profile, 7, nil); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("extract after revoke: %v", err)
	}
}

func TestMessagesAreBounded(t *testing.T) {
	r := newRig(t)
	c, _, _ := r.pair(t)
	defer c.Close()
	big := strings.Repeat("x", MaxMessageBytes)
	_ = c.WriteJSON(wire{Type: "tabs", Tabs: []Tab{{Title: big}}})
	for {
		if _, err := readMsg(t, c); err != nil {
			if code := closeCode(err); code != websocket.CloseMessageTooBig && code != 0 {
				t.Fatalf("oversized message: close %d", code)
			}
			break
		}
	}
	if len(r.hub.Tabs()) != 0 {
		t.Fatal("oversized tab list accepted")
	}
}

func TestNewerConnectionReplacesOlder(t *testing.T) {
	r := newRig(t)
	old, profile, token := r.pair(t)
	defer old.Close()
	c, _, _ := r.dial(t, testOrigin)
	defer c.Close()
	if m, _ := r.hello(t, c, profile, token); m.Profile != profile {
		t.Fatal(m)
	}
	if _, err := readMsg(t, old); closeCode(err) != CloseReplaced {
		t.Fatalf("old connection: %v", err)
	}
}

func TestPopupRequestsAnswerForTheConnectionsOwnProfile(t *testing.T) {
	r := newRig(t)
	var asked []string
	var mu sync.Mutex
	r.hub.OnRequest = func(profile, kind, url string) (any, error) {
		mu.Lock()
		asked = append(asked, profile+"|"+kind+"|"+url)
		mu.Unlock()
		if kind == "disconnect" {
			return r.hub.Revoke(profile)
		}
		return map[string]string{"kind": kind}, nil
	}
	c, profile, _ := r.pair(t)
	defer c.Close()

	_ = c.WriteJSON(wire{Type: "request", ID: "r1", Kind: "match", URL: "https://mail.google.com/mail/", Profile: "someone-else"})
	m, err := readMsg(t, c)
	if err != nil || m.Type != "reply" || m.ID != "r1" || !m.OK || string(m.Data) != `{"kind":"match"}` {
		t.Fatalf("%+v %v", m, err)
	}
	_ = c.WriteJSON(wire{Type: "request", ID: "r2", Kind: "eval"})
	if m, _ := readMsg(t, c); m.OK || !strings.Contains(m.Error, "unknown request") {
		t.Fatalf("unknown request answered: %+v", m)
	}
	_ = c.WriteJSON(wire{Type: "request", ID: "r3", Kind: "disconnect"})
	for {
		_, err := readMsg(t, c)
		if err != nil {
			if closeCode(err) != CloseAuth {
				t.Fatalf("disconnect did not revoke: %v", err)
			}
			break
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(asked) != 2 || asked[0] != profile+"|match|https://mail.google.com/mail/" || asked[1] != profile+"|disconnect|" {
		t.Fatalf("%v", asked)
	}
	if ps, _ := r.hub.Store.List(); len(ps) != 0 {
		t.Fatal("disconnect left the token")
	}
}
