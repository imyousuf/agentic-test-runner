package mcpevents

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/imyousuf/agentic-test-runner/internal/events"
)

func newTestServer(t *testing.T) (*httptest.Server, *events.Log) {
	t.Helper()
	log := events.NewLog(8)
	s := New(Config{
		Log:       log,
		Types:     func() []EventType { return []EventType{{Name: "browser.test.new_message"}} },
		Token:     func() string { return "secret" },
		Heartbeat: 50 * time.Millisecond,
	})
	srv := httptest.NewServer(s)
	t.Cleanup(func() { s.Close(); srv.Close() })
	return srv, log
}

func call(t *testing.T, url, token, method string, params any) (map[string]json.RawMessage, *rpcError, int) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "mcp-1", "method": method, "params": params})
	req, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, nil, resp.StatusCode
	}
	var m struct {
		Result map[string]json.RawMessage `json:"result"`
		Error  *rpcError                  `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		t.Fatal(err)
	}
	return m.Result, m.Error, 200
}

func TestBearerTokenRequired(t *testing.T) {
	srv, _ := newTestServer(t)
	for _, tok := range []string{"", "wrong"} {
		if _, _, code := call(t, srv.URL, tok, "server/discover", nil); code != http.StatusUnauthorized {
			t.Fatalf("token %q: status %d", tok, code)
		}
	}
}

func TestDiscoverAdvertisesEventsAndPersonalSpace(t *testing.T) {
	srv, _ := newTestServer(t)
	res, rerr, _ := call(t, srv.URL, "secret", "server/discover", nil)
	if rerr != nil {
		t.Fatal(rerr)
	}
	var versions []string
	_ = json.Unmarshal(res["supportedVersions"], &versions)
	if len(versions) != 1 || versions[0] != Modern {
		t.Fatalf("versions %v", versions)
	}
	var caps struct {
		Extensions   map[string]json.RawMessage `json:"extensions"`
		Experimental map[string]json.RawMessage `json:"experimental"`
	}
	_ = json.Unmarshal(res["capabilities"], &caps)
	if _, ok := caps.Extensions[EventsExtension]; !ok {
		t.Fatal("events extension not advertised")
	}
	for _, where := range []map[string]json.RawMessage{caps.Extensions, caps.Experimental} {
		if string(where[SakabatoKey]) != `{"spaces":["personal"]}` {
			t.Fatalf("space declaration: %s", where[SakabatoKey])
		}
	}
	// The legacy handshake carries the space declaration too.
	res, _, _ = call(t, srv.URL, "secret", "initialize", map[string]any{"protocolVersion": Legacy})
	if !strings.Contains(string(res["capabilities"]), `"spaces":["personal"]`) {
		t.Fatalf("initialize capabilities: %s", res["capabilities"])
	}
}

func TestEventsListShape(t *testing.T) {
	srv, _ := newTestServer(t)
	res, _, _ := call(t, srv.URL, "secret", "events/list", map[string]any{})
	var list []struct {
		Name          string          `json:"name"`
		InputSchema   json.RawMessage `json:"inputSchema"`
		PayloadSchema json.RawMessage `json:"payloadSchema"`
		Delivery      []string        `json:"delivery"`
	}
	_ = json.Unmarshal(res["events"], &list)
	if len(list) != 2 || list[0].Name != AllEvents || list[1].Name != "browser.test.new_message" {
		t.Fatalf("%+v", list)
	}
	for _, e := range list {
		if len(e.InputSchema) == 0 || len(e.PayloadSchema) == 0 || strings.Join(e.Delivery, ",") != "push,poll" {
			t.Fatalf("%+v", e)
		}
	}
	if _, ok := res["nextCursor"]; ok {
		t.Fatal("single page must not carry nextCursor")
	}
}

type pollResult struct {
	Events []struct {
		EventID   string       `json:"eventId"`
		Name      string       `json:"name"`
		Timestamp string       `json:"timestamp"`
		Data      events.Event `json:"data"`
	} `json:"events"`
	Cursor     *string `json:"cursor"`
	Truncated  bool    `json:"truncated"`
	HasMore    bool    `json:"hasMore"`
	NextPollMS int64   `json:"nextPollMs"`
}

func poll(t *testing.T, url string, params map[string]any) pollResult {
	t.Helper()
	res, rerr, code := call(t, url, "secret", "events/poll", params)
	if code != 200 || rerr != nil {
		t.Fatalf("poll: %d %v", code, rerr)
	}
	raw, _ := json.Marshal(res)
	var r pollResult
	_ = json.Unmarshal(raw, &r)
	return r
}

func TestPollCursorsAndGaps(t *testing.T) {
	srv, log := newTestServer(t)
	name := "browser.test.new_message"

	first := poll(t, srv.URL, map[string]any{"name": name, "arguments": map[string]any{}, "cursor": nil})
	if len(first.Events) != 0 || first.Cursor == nil || first.NextPollMS <= 0 {
		t.Fatalf("null cursor: %+v", first)
	}
	log.Append(events.Event{Type: name, Source: SourceFor("work"), Subject: "http://127.0.0.1/inbox", Data: map[string]any{"sender": "A"}})
	log.Append(events.Event{Type: "browser.other.thing", Source: SourceFor("work")})
	log.Append(events.Event{Type: name, Source: SourceFor("home"), Data: map[string]any{"sender": "B"}})

	r := poll(t, srv.URL, map[string]any{"name": name, "cursor": *first.Cursor})
	if len(r.Events) != 2 || r.Truncated || r.Events[0].Name != name || r.Events[0].Data.Data["sender"] != "A" {
		t.Fatalf("%+v", r)
	}
	if _, err := time.Parse(time.RFC3339Nano, r.Events[0].Timestamp); err != nil || r.Events[0].EventID != r.Events[0].Data.ID {
		t.Fatalf("occurrence identity: %+v", r.Events[0])
	}
	// Profile filter.
	r2 := poll(t, srv.URL, map[string]any{"name": AllEvents, "arguments": map[string]any{"profile": "work"}, "cursor": *first.Cursor})
	if len(r2.Events) != 2 || r2.Events[1].Data.Type != "browser.other.thing" || r2.Events[1].Name != AllEvents {
		t.Fatalf("profile filter: %+v", r2)
	}
	// Caught up.
	r3 := poll(t, srv.URL, map[string]any{"name": name, "cursor": *r.Cursor})
	if len(r3.Events) != 0 || *r3.Cursor != *r.Cursor {
		t.Fatalf("%+v", r3)
	}
	// Overrun the ring (capacity 8): the old cursor is a gap.
	for i := 0; i < 10; i++ {
		log.Append(events.Event{Type: name, Source: SourceFor("work")})
	}
	r4 := poll(t, srv.URL, map[string]any{"name": name, "cursor": *r.Cursor, "maxEvents": 3})
	if !r4.Truncated || len(r4.Events) != 3 || !r4.HasMore || r4.NextPollMS != 0 {
		t.Fatalf("gap: %+v", r4)
	}
	// A cursor from a restarted daemon is a gap too.
	r5 := poll(t, srv.URL, map[string]any{"name": name, "cursor": "deadbeef0000.3"})
	if !r5.Truncated {
		t.Fatalf("foreign cursor: %+v", r5)
	}
}

func TestPollRejectsBadSubscriptions(t *testing.T) {
	srv, _ := newTestServer(t)
	for _, p := range []map[string]any{
		{"name": "browser.nope"},
		{},
		{"name": AllEvents, "arguments": map[string]any{"evil": 1}},
		{"name": AllEvents, "cursor": 7},
	} {
		if _, rerr, _ := call(t, srv.URL, "secret", "events/poll", p); rerr == nil || rerr.Code != -32602 {
			t.Fatalf("%v accepted: %v", p, rerr)
		}
	}
}

type sseMsg struct {
	Method string                     `json:"method"`
	Params map[string]json.RawMessage `json:"params"`
	ID     json.RawMessage            `json:"id"`
}

func TestStream(t *testing.T) {
	srv, log := newTestServer(t)
	name := "browser.test.new_message"
	c := log.Head()
	log.Append(events.Event{Type: name, Source: SourceFor("p"), Data: map[string]any{"n": 1}})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "mcp-7", "method": "events/stream",
		"params": map[string]any{"name": name, "arguments": map[string]any{}, "cursor": c, "heartbeatMs": 1000}})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	msgs := make(chan sseMsg, 16)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				var m sseMsg
				_ = json.Unmarshal([]byte(data), &m)
				msgs <- m
			}
		}
		close(msgs)
	}()
	next := func() sseMsg {
		select {
		case m := <-msgs:
			return m
		case <-ctx.Done():
			t.Fatal("stream stalled")
		}
		return sseMsg{}
	}
	checkSub := func(m sseMsg) {
		var meta map[string]json.RawMessage
		_ = json.Unmarshal(m.Params["_meta"], &meta)
		if string(meta[metaPrefix+"subscriptionId"]) != `"mcp-7"` {
			t.Fatalf("%s without subscription id: %s", m.Method, m.Params["_meta"])
		}
	}

	m := next()
	if m.Method != "notifications/events/active" || string(m.Params["heartbeatMs"]) != "1000" {
		t.Fatalf("first message %+v", m)
	}
	checkSub(m)
	m = next() // backlog after the cursor
	if m.Method != "notifications/events/event" || len(m.Params["cursor"]) == 0 || len(m.Params["eventId"]) == 0 {
		t.Fatalf("backlog %+v", m)
	}
	checkSub(m)
	log.Append(events.Event{Type: "browser.other.thing"}) // filtered out
	log.Append(events.Event{Type: name, Data: map[string]any{"n": 2}})
	m = next()
	if m.Method != "notifications/events/event" || !strings.Contains(string(m.Params["data"]), `"n":2`) {
		t.Fatalf("live %+v", m)
	}
	m = next()
	if m.Method != "notifications/events/heartbeat" || string(m.Params["cursor"]) != `"`+log.Head()+`"` {
		t.Fatalf("heartbeat %+v (head %s)", m, log.Head())
	}
	checkSub(m)
}

func TestListenAcknowledges(t *testing.T) {
	srv, _ := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "subscriptions/listen",
		"params": map[string]any{"notifications": map[string]any{"eventsListChanged": true, "toolsListChanged": true}}})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
			if !strings.Contains(data, `"notifications/subscriptions/acknowledged"`) ||
				!strings.Contains(data, `"eventsListChanged":true`) || !strings.Contains(data, `"toolsListChanged":false`) ||
				!strings.Contains(data, `subscriptionId":3`) {
				t.Fatalf("ack %s", data)
			}
			return
		}
	}
	t.Fatal("no acknowledgement")
}

// A burst that overruns the log while a stream is open is reported as a gap
// on that stream, not passed over in silence.
func TestStreamReportsAGapItFellInto(t *testing.T) {
	srv, log := newTestServer(t) // the log holds 8
	name := "browser.test.new_message"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "s1", "method": "events/stream",
		"params": map[string]any{"name": name, "arguments": map[string]any{}, "heartbeatMs": 60000}})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	next := func() sseMsg {
		for sc.Scan() {
			if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				var m sseMsg
				_ = json.Unmarshal([]byte(data), &m)
				return m
			}
		}
		t.Fatal("stream ended")
		return sseMsg{}
	}
	if m := next(); m.Method != "notifications/events/active" {
		t.Fatalf("first: %s", m.Method)
	}
	for i := 0; i < 200; i++ {
		log.Append(events.Event{Type: name, Source: SourceFor("p"), Data: map[string]any{"n": i}})
	}
	for {
		m := next()
		if string(m.Params["truncated"]) == "true" {
			return
		}
		if m.Method != "notifications/events/event" {
			t.Fatalf("no gap reported before %s", m.Method)
		}
	}
}
