package remote

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/proto"

	"github.com/imyousuf/agentic-test-runner/internal/record"
)

// logSink collects what a Streamer fans out.
type logSink struct{ rows []record.LogEvent }

func (k *logSink) Frame(*Frame)           {}
func (k *logSink) Text([]byte)            {}
func (k *logSink) Log(ev record.LogEvent) { k.rows = append(k.rows, ev) }

func TestTheRateCapKeepsTwoHundredLinesASecond(t *testing.T) {
	s := NewStreamer(Options{})
	sink := &logSink{}
	s.AddSink(sink)

	start := time.Now()
	tp := &tap{s: s, targetID: "A1", windowAt: start}

	// A thousand lines in one window. Two hundred go through, and the rest are
	// refused rather than written.
	for i := 0; i < 1000; i++ {
		if tp.allow(start) {
			tp.s.log(record.LogEvent{T: record.LogConsole})
		}
	}
	if got := len(sink.rows); got != logCap {
		t.Fatalf("the cap let %d lines through, want %d", got, logCap)
	}
	if tp.refused != 1000-logCap {
		t.Errorf("the tap refused %d, want %d", tp.refused, 1000-logCap)
	}

	// The next window opens by saying what it lost. A gap in the log always
	// says it is a gap.
	if !tp.allow(start.Add(time.Second)) {
		t.Fatal("the next window refused the first line")
	}
	last := sink.rows[len(sink.rows)-1]
	if last.T != record.LogDrop || last.Count != 1000-logCap {
		t.Fatalf("the drop line is %+v", last)
	}
	if tp.refused != 0 {
		t.Errorf("the new window starts with %d refusals", tp.refused)
	}
}

func TestScrubTakesTheWholeQueryString(t *testing.T) {
	on := &tap{redact: true}
	off := &tap{}

	const u = "https://example.test/a?token=secret&page=2"
	if got := on.scrub(u); got != "https://example.test/a?…" {
		t.Errorf("redacted to %q", got)
	}
	if got := off.scrub(u); got != u {
		t.Errorf("changed a URL nobody asked to change: %q", got)
	}
	if got := on.scrub("https://example.test/a"); got != "https://example.test/a" {
		t.Errorf("a URL with no query came back as %q", got)
	}
}

// A CSP report names the request it blocked, and it names it in prose. The
// query string is just as secret there as it is in the url field.
func TestScrubTextTakesTheQueryOutOfAMessage(t *testing.T) {
	on := &tap{redact: true}
	off := &tap{}

	const msg = "security: Connecting to 'https://example.test/x?token=secret&a=b' " +
		"violates the policy \"connect-src 'self'\"."
	got := on.scrubText(msg)
	if strings.Contains(got, "secret") {
		t.Errorf("the secret survived: %q", got)
	}
	if !strings.Contains(got, "https://example.test/x?…'") {
		t.Errorf("the closing quote was eaten or the URL was lost: %q", got)
	}
	if got := off.scrubText(msg); got != msg {
		t.Errorf("changed a message nobody asked to change: %q", got)
	}

	// Two URLs in one line, and one of them has no query at all.
	two := on.scrubText("from https://a.test/p to https://b.test/q?k=v now")
	if two != "from https://a.test/p to https://b.test/q?… now" {
		t.Errorf("two URLs became %q", two)
	}
}

func TestConsoleLevelMapsWhatChromeSays(t *testing.T) {
	cases := map[string]string{
		"error": "error", "assert": "error",
		"warning": "warning", "warn": "warning",
		"debug": "debug", "verbose": "debug",
		"info": "info", "log": "log", "table": "log",
	}
	for in, want := range cases {
		if got := consoleLevel(in); got != want {
			t.Errorf("%q became %q, want %q", in, got, want)
		}
	}
}

func TestClipKeepsALineSmall(t *testing.T) {
	long := make([]byte, maxText+100)
	for i := range long {
		long[i] = 'x'
	}
	if got := clip(string(long), maxText); len([]rune(got)) != maxText {
		t.Errorf("a long line came back %d runes", len([]rune(got)))
	}
	if got := clip("short", maxText); got != "short" {
		t.Errorf("a short line changed: %q", got)
	}
}

func TestTheHubKeepsABacklogForALateViewer(t *testing.T) {
	h := NewHub()
	if h.Backlog() != nil {
		t.Fatal("a hub that has heard nothing offered a backlog")
	}
	for i := 0; i < 3*logRing+50; i++ {
		h.Log(record.LogEvent{T: record.LogConsole, Text: fmt.Sprint(i)})
	}
	if got := len(h.recent); got >= 2*logRing {
		t.Errorf("the ring holds %d rows, want fewer than %d", got, 2*logRing)
	}
	var backlog struct {
		Rows []record.LogEvent `json:"rows"`
	}
	if err := json.Unmarshal(h.Backlog(), &backlog); err != nil {
		t.Fatal(err)
	}
	if len(backlog.Rows) != logRing {
		t.Errorf("the backlog holds %d rows, want %d", len(backlog.Rows), logRing)
	}
	if last := backlog.Rows[len(backlog.Rows)-1].Text; last != fmt.Sprint(3*logRing+49) {
		t.Errorf("the backlog ends at %q, want the newest line", last)
	}
}

func newTestTap() (*tap, *logSink) {
	s := NewStreamer(Options{})
	sink := &logSink{}
	s.AddSink(sink)
	return &tap{s: s, targetID: "A1", windowAt: time.Now(),
		pending: map[proto.NetworkRequestID]*pendingReq{}}, sink
}

// A redirect is a second request under the same id. The step that redirected
// has to be settled, or the login POST that answered 302 stays pending for
// good in the log.
func TestARedirectSettlesTheStepThatRedirected(t *testing.T) {
	tp, sink := newTestTap()
	tp.reqSent(&proto.NetworkRequestWillBeSent{RequestID: "r1",
		Request: &proto.NetworkRequest{Method: "POST", URL: "https://app.test/login"}})
	tp.reqSent(&proto.NetworkRequestWillBeSent{RequestID: "r1",
		Request:          &proto.NetworkRequest{Method: "GET", URL: "https://app.test/home"},
		RedirectResponse: &proto.NetworkResponse{Status: 302}})
	tp.resReceived(&proto.NetworkResponseReceived{RequestID: "r1", Response: &proto.NetworkResponse{Status: 200}})
	tp.reqDone(&proto.NetworkLoadingFinished{RequestID: "r1"})

	var res []string
	for _, r := range sink.rows {
		if r.T == record.LogRes {
			res = append(res, fmt.Sprintf("%s %s %d", r.Method, r.URL, r.Status))
		}
	}
	want := []string{"POST https://app.test/login 302", "GET https://app.test/home 200"}
	if strings.Join(res, "|") != strings.Join(want, "|") {
		t.Errorf("responses = %q, want %q", res, want)
	}
}

// Requests that never settle must not fill the table, or every later response
// is logged with nothing to say what it was.
func TestTheOldestUnsettledRequestMakesRoom(t *testing.T) {
	tp, sink := newTestTap()
	for i := 0; i < maxPending+10; i++ {
		tp.reqSent(&proto.NetworkRequestWillBeSent{RequestID: proto.NetworkRequestID(fmt.Sprint("poll", i)),
			Request: &proto.NetworkRequest{Method: "GET", URL: "https://app.test/poll"}})
	}
	// A new rate window, so the lines below are not refused by the cap.
	tp.windowAt = time.Now().Add(-2 * time.Second)
	tp.reqSent(&proto.NetworkRequestWillBeSent{RequestID: "late",
		Request: &proto.NetworkRequest{Method: "GET", URL: "https://app.test/late"}})
	tp.resReceived(&proto.NetworkResponseReceived{RequestID: "late", Response: &proto.NetworkResponse{Status: 500}})
	tp.reqDone(&proto.NetworkLoadingFinished{RequestID: "late"})

	if len(tp.pending) > maxPending {
		t.Errorf("the table holds %d, more than %d", len(tp.pending), maxPending)
	}
	last := sink.rows[len(sink.rows)-1]
	if last.URL != "https://app.test/late" || last.Status != 500 {
		t.Errorf("the late response was logged as %+v", last)
	}
}

// A data: URL is the whole resource on one line.
func TestALongURLIsClipped(t *testing.T) {
	tp, sink := newTestTap()
	tp.reqSent(&proto.NetworkRequestWillBeSent{RequestID: "d",
		Request: &proto.NetworkRequest{Method: "GET", URL: "data:image/png;base64," + strings.Repeat("A", 1<<20)}})
	if got := len(sink.rows[len(sink.rows)-1].URL); got > 2048+8 {
		t.Errorf("a data: URL went into the log at %d bytes", got)
	}
}
