package extension

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// DefaultExtensionID is the ID of the extension in extension/, fixed by the
// public key in its manifest, so an unpacked copy has the same ID on every
// machine and in Chrome, Edge and Brave.
const DefaultExtensionID = "ggahenbglefbfldmeooekandpabkkaln"

// ExtensionIDsEnv adds extension IDs allowed to connect (comma-separated),
// for a store-published build or a fork.
const ExtensionIDsEnv = "ATR_EXTENSION_IDS"

// WSPath is the extension's endpoint on the browser daemon.
const WSPath = "/api/v1/extension/ws"

const (
	// MaxMessageBytes bounds every message the extension sends.
	MaxMessageBytes = 1 << 20
	// MaxTabs bounds a tab list.
	MaxTabs = 500
	// authTimeout is how long a new connection has to authenticate.
	authTimeout = 10 * time.Second
	// readIdle is how long a connection may stay silent. The extension
	// sends a ping every 20 seconds, which also keeps its MV3 service
	// worker alive.
	readIdle  = 75 * time.Second
	writeWait = 10 * time.Second

	CloseAuth     = 4001 // bad token, or revoked
	CloseReplaced = 4002 // another connection for the same profile
	ClosePair     = 4003 // pairing refused
)

var extensionID = regexp.MustCompile(`^[a-p]{32}$`)

// AllowedOrigins returns the extension origins that may connect.
func AllowedOrigins() []string {
	ids := []string{DefaultExtensionID}
	for _, id := range strings.Split(os.Getenv(ExtensionIDsEnv), ",") {
		id = strings.TrimSpace(id)
		if extensionID.MatchString(id) {
			ids = append(ids, id)
		}
	}
	origins := make([]string, 0, len(ids))
	for _, id := range ids {
		origins = append(origins, "chrome-extension://"+id)
	}
	return origins
}

// Tab is a tab the extension reports.
type Tab struct {
	Profile   string `json:"profile"`
	TabID     int    `json:"tab_id"`
	WindowID  int    `json:"window_id"`
	URL       string `json:"url"`
	Title     string `json:"title"`
	Active    bool   `json:"active"`
	Shared    bool   `json:"shared"`
	Status    string `json:"status,omitempty"`
	Discarded bool   `json:"discarded,omitempty"`
}

// ProfileStatus is a paired profile and whether it is connected.
type ProfileStatus struct {
	Profile
	Connected bool `json:"connected"`
	Tabs      int  `json:"tabs"`
}

// Hub holds the connected extensions.
type Hub struct {
	Store   *Store
	Pairing *Pairing
	// Origins are the allowed extension origins; nil means AllowedOrigins().
	Origins []string
	// OnTabs is called (from a connection's reader goroutine) after a tab
	// list changes or a connection comes or goes.
	OnTabs func()
	// OnRequest answers the popup's questions, which the extension relays
	// as a "request" message: "match" (which watcher applies to a URL),
	// "watch-status" (this profile's watched tabs) and "disconnect" (revoke
	// this profile). It runs off the reader goroutine. The profile is the
	// connection's own, never one the message names.
	OnRequest func(profile, kind, url string) (any, error)

	upgrader websocket.Upgrader
	mu       sync.Mutex
	conns    map[string]*conn
	nextID   atomic.Int64
}

// NewHub returns a hub.
func NewHub(store *Store, pairing *Pairing) *Hub {
	h := &Hub{Store: store, Pairing: pairing, conns: map[string]*conn{}}
	// ServeWS checks the Origin exactly before upgrading.
	h.upgrader.CheckOrigin = func(*http.Request) bool { return true }
	return h
}

// OriginAllowed reports whether origin is exactly an allowed extension
// origin. It is the guard's one exception, and only for WSPath.
func (h *Hub) OriginAllowed(origin string) bool {
	origins := h.Origins
	if origins == nil {
		origins = AllowedOrigins()
	}
	for _, o := range origins {
		if origin == o {
			return true
		}
	}
	return false
}

type conn struct {
	hub     *Hub
	ws      *websocket.Conn
	profile string
	writeMu sync.Mutex
	mu      sync.Mutex
	tabs    []Tab
	pending map[string]chan result
	closed  chan struct{}
	once    sync.Once
}

type result struct {
	snapshot json.RawMessage
	err      error
}

// wire is every message on the socket, in either direction.
type wire struct {
	Type     string          `json:"type"`
	Token    string          `json:"token,omitempty"`
	Code     string          `json:"code,omitempty"`
	Label    string          `json:"label,omitempty"`
	Version  string          `json:"version,omitempty"`
	Profile  string          `json:"profile,omitempty"`
	Tabs     []Tab           `json:"tabs,omitempty"`
	ID       string          `json:"id,omitempty"`
	TabID    int             `json:"tab_id,omitempty"`
	Spec     json.RawMessage `json:"spec,omitempty"`
	OK       bool            `json:"ok,omitempty"`
	Snapshot json.RawMessage `json:"snapshot,omitempty"`
	Error    string          `json:"error,omitempty"`
	Kind     string          `json:"kind,omitempty"`
	URL      string          `json:"url,omitempty"`
	Data     json.RawMessage `json:"data,omitempty"`
	Nonce    string          `json:"nonce,omitempty"`
	Proof    string          `json:"proof,omitempty"`
}

/*
The handshake. Each side proves it holds the profile's token without sending
it, so whatever happens to be listening on the port while the daemon is down
learns nothing it can use, and an extension never takes orders from it.

	daemon    -> {"type":"challenge","nonce":Nd}
	extension -> {"type":"hello","profile":P,"nonce":Ne,"proof":HMAC(K,"atr-ext-client|"+Nd+"|"+Ne)}
	daemon    -> {"type":"welcome","profile":P,"proof":HMAC(K,"atr-ext-daemon|"+Nd+"|"+Ne)}

K is the hex SHA-256 of the token, which is all the daemon keeps of it. The
extension ignores everything until the daemon's proof checks out. Pairing has
no token yet: it sends the one-time code instead of a hello, after the
challenge, proving it holds the code the same way, keyed by the code:

	extension -> {"type":"pair","label":L,"nonce":Ne,"proof":HMAC(code,"atr-pair-client|"+Nd+"|"+Ne)}
	daemon    -> {"type":"paired","profile":P,"token":T,"proof":HMAC(code,"atr-pair-daemon|"+Nd+"|"+Ne)}
*/

func newNonce() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func proof(key, side, daemonNonce, extNonce string) string {
	m := hmac.New(sha256.New, []byte(key))
	m.Write([]byte("atr-ext-" + side + "|" + daemonNonce + "|" + extNonce))
	return hex.EncodeToString(m.Sum(nil))
}

// ServeWS upgrades and serves one extension connection.
func (h *Hub) ServeWS(w http.ResponseWriter, r *http.Request) {
	origin := r.Header.Get("Origin")
	if !h.OriginAllowed(origin) {
		http.Error(w, "refused: not the ATR extension", http.StatusForbidden)
		return
	}
	ws, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	ws.SetReadLimit(MaxMessageBytes)
	_ = ws.SetReadDeadline(time.Now().Add(authTimeout))
	_ = ws.SetWriteDeadline(time.Now().Add(writeWait))
	dn := newNonce()
	if ws.WriteJSON(wire{Type: "challenge", Nonce: dn}) != nil {
		_ = ws.Close()
		return
	}

	var first wire
	if err := ws.ReadJSON(&first); err != nil {
		closeWith(ws, CloseAuth, "authenticate first")
		return
	}
	switch first.Type {
	case "hello":
		key, ok := h.Store.Lookup(first.Profile, origin)
		if !ok || len(first.Nonce) < 32 ||
			!hmac.Equal([]byte(first.Proof), []byte(proof(key, "client", dn, first.Nonce))) {
			closeWith(ws, CloseAuth, "token refused: pair again")
			return
		}
		profile, err := h.Store.VerifyHash(key, origin) // records when it was last seen
		if err != nil {
			closeWith(ws, CloseAuth, "token refused: pair again")
			return
		}
		c := h.attach(ws, profile.Name, origin, key)
		if c == nil {
			return
		}
		if c.send(wire{Type: "welcome", Profile: profile.Name, Proof: proof(key, "daemon", dn, first.Nonce)}) != nil {
			c.close()
			return
		}
		c.read()
	case "pair":
		// The extension proves it holds the code rather than sending it.
		if len(first.Nonce) < 32 || first.Proof == "" {
			closeWith(ws, ClosePair, "pairing needs a proof of the code; update the extension")
			return
		}
		code, err := h.Pairing.RedeemProof(dn, first.Nonce, first.Proof)
		if err != nil {
			closeWith(ws, ClosePair, err.Error())
			return
		}
		label := first.Label
		if label == "" {
			label = "default"
		}
		profile, token, err := h.Store.Add(label, origin)
		if err != nil {
			closeWith(ws, ClosePair, "could not store the pairing")
			return
		}
		c := h.attach(ws, profile.Name, origin, profile.TokenHash)
		if c == nil {
			return
		}
		// The daemon proves it issued the code before the extension takes
		// the token as its own.
		if c.send(wire{Type: "paired", Profile: profile.Name, Token: token, Proof: pairProof(code, "daemon", dn, first.Nonce)}) != nil {
			c.close()
			return
		}
		c.read()
	default:
		closeWith(ws, CloseAuth, "authenticate first")
	}
}

func closeWith(ws *websocket.Conn, code int, reason string) {
	if len(reason) > 120 {
		reason = reason[:120]
	}
	_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason), time.Now().Add(time.Second))
	_ = ws.Close()
}

// attach registers an authenticated connection. A revoke can land between
// the check and this point, and would then have found nothing to close, so
// the profile is looked up again once the connection is registered: a
// connection never outlives its profile's revoke. It returns nil, having
// closed the socket, if the profile is gone.
func (h *Hub) attach(ws *websocket.Conn, profile, origin, key string) *conn {
	c := &conn{hub: h, ws: ws, profile: profile, pending: map[string]chan result{}, closed: make(chan struct{})}
	h.mu.Lock()
	old := h.conns[profile]
	h.conns[profile] = c
	h.mu.Unlock()
	if old != nil {
		old.closeCode(CloseReplaced, "replaced by a newer connection")
	}
	if still, ok := h.Store.Lookup(profile, origin); !ok || still != key {
		c.closeCode(CloseAuth, "token refused: pair again")
		return nil
	}
	return c
}

func (c *conn) send(m wire) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.ws.SetWriteDeadline(time.Now().Add(writeWait))
	return c.ws.WriteJSON(m)
}

func (c *conn) closeCode(code int, reason string) {
	c.writeMu.Lock()
	_ = c.ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason), time.Now().Add(time.Second))
	c.writeMu.Unlock()
	c.close()
}

func (c *conn) close() {
	c.once.Do(func() {
		close(c.closed)
		_ = c.ws.Close()
		c.hub.mu.Lock()
		if c.hub.conns[c.profile] == c {
			delete(c.hub.conns, c.profile)
		}
		c.hub.mu.Unlock()
		c.mu.Lock()
		for id, ch := range c.pending {
			ch <- result{err: errors.New("the extension disconnected")}
			delete(c.pending, id)
		}
		c.mu.Unlock()
		c.hub.changed()
	})
}

func (h *Hub) changed() {
	if h.OnTabs != nil {
		h.OnTabs()
	}
}

func (c *conn) read() {
	defer c.close()
	for {
		_ = c.ws.SetReadDeadline(time.Now().Add(readIdle))
		var m wire
		if err := c.ws.ReadJSON(&m); err != nil {
			return
		}
		switch m.Type {
		case "ping":
			if c.send(wire{Type: "pong"}) != nil {
				return
			}
		case "tabs":
			tabs := m.Tabs
			if len(tabs) > MaxTabs {
				tabs = tabs[:MaxTabs]
			}
			for i := range tabs {
				tabs[i].Profile = c.profile
				tabs[i].URL = clip(tabs[i].URL, 2048)
				tabs[i].Title = clip(tabs[i].Title, 512)
			}
			c.mu.Lock()
			c.tabs = tabs
			c.mu.Unlock()
			c.hub.changed()
		case "result":
			c.mu.Lock()
			ch, ok := c.pending[m.ID]
			delete(c.pending, m.ID)
			c.mu.Unlock()
			if ok {
				if m.OK {
					ch <- result{snapshot: m.Snapshot}
				} else {
					ch <- result{err: fmt.Errorf("extension: %s", clip(m.Error, 300))}
				}
			}
		case "request":
			go c.answer(m)
		default:
			// Unknown messages are ignored, so a newer extension can talk
			// to an older daemon.
		}
	}
}

// answer replies to a "request" with a "reply" carrying the same ID.
func (c *conn) answer(m wire) {
	reply := wire{Type: "reply", ID: m.ID}
	var out any
	var err error
	switch {
	case c.hub.OnRequest == nil:
		err = errors.New("not supported by this daemon")
	case m.Kind == "match" || m.Kind == "watch-status" || m.Kind == "disconnect":
		out, err = c.hub.OnRequest(c.profile, m.Kind, clip(m.URL, 2048))
	default:
		err = fmt.Errorf("unknown request %q", clip(m.Kind, 40))
	}
	if err != nil {
		reply.Error = clip(err.Error(), 300)
	} else {
		reply.OK = true
		reply.Data, _ = json.Marshal(out)
	}
	_ = c.send(reply) // a disconnect has closed the socket; nothing to tell
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// Tabs returns every connected profile's tabs, by profile then tab ID.
func (h *Hub) Tabs() []Tab {
	h.mu.Lock()
	conns := make([]*conn, 0, len(h.conns))
	for _, c := range h.conns {
		conns = append(conns, c)
	}
	h.mu.Unlock()
	var out []Tab
	for _, c := range conns {
		c.mu.Lock()
		out = append(out, c.tabs...)
		c.mu.Unlock()
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Profile != out[j].Profile {
			return out[i].Profile < out[j].Profile
		}
		return out[i].TabID < out[j].TabID
	})
	return out
}

// ErrNotConnected means the profile has no live connection.
var ErrNotConnected = errors.New("that browser profile is not connected")

// Extract asks the extension to run an extract spec in a tab. The extension
// refuses a tab the person has not shared.
func (h *Hub) Extract(ctx context.Context, profile string, tabID int, spec json.RawMessage) (json.RawMessage, error) {
	h.mu.Lock()
	c := h.conns[profile]
	h.mu.Unlock()
	if c == nil {
		return nil, ErrNotConnected
	}
	id := fmt.Sprintf("x%d", h.nextID.Add(1))
	ch := make(chan result, 1)
	c.mu.Lock()
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()
	if err := c.send(wire{Type: "extract", ID: id, TabID: tabID, Spec: spec}); err != nil {
		return nil, fmt.Errorf("sending to the extension: %w", err)
	}
	select {
	case r := <-ch:
		return r.snapshot, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.closed:
		return nil, ErrNotConnected
	}
}

// Profiles lists paired profiles with their connection state.
func (h *Hub) Profiles() ([]ProfileStatus, error) {
	ps, err := h.Store.List()
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]ProfileStatus, 0, len(ps))
	for _, p := range ps {
		st := ProfileStatus{Profile: p}
		if c := h.conns[p.Name]; c != nil {
			st.Connected = true
			c.mu.Lock()
			st.Tabs = len(c.tabs)
			c.mu.Unlock()
		}
		out = append(out, st)
	}
	return out, nil
}

// Revoke removes a profile's token and drops its connection at once.
func (h *Hub) Revoke(name string) (bool, error) {
	removed, err := h.Store.Revoke(name)
	if err != nil {
		return false, err
	}
	h.mu.Lock()
	c := h.conns[name]
	h.mu.Unlock()
	if c != nil {
		c.closeCode(CloseAuth, "revoked")
		removed = true
	}
	return removed, nil
}

// Close drops every connection.
func (h *Hub) Close() {
	h.mu.Lock()
	conns := make([]*conn, 0, len(h.conns))
	for _, c := range h.conns {
		conns = append(conns, c)
	}
	h.mu.Unlock()
	for _, c := range conns {
		c.close()
	}
}
