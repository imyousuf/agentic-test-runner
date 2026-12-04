package watcher

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/imyousuf/agentic-test-runner/internal/events"
	"github.com/imyousuf/agentic-test-runner/internal/extension"
)

// --- sandbox -------------------------------------------------------------------

func detectReturning(expr string) string {
	return "function detect(prev, snapshot) { return " + expr + "; }"
}

func TestSandboxHasNoWayOut(t *testing.T) {
	// Every one of these must be absent: there is nothing to reach a page,
	// the network, the file system or the process with, and no way to
	// compile code from strings (page text).
	probes := []string{
		"typeof atr", "typeof eval", "typeof Function", "typeof require", "typeof module",
		"typeof fetch", "typeof XMLHttpRequest", "typeof WebSocket", "typeof process",
		"typeof setTimeout", "typeof setInterval", "typeof os", "typeof fs", "typeof console",
		"typeof (function(){}).constructor", "typeof (function*(){}).constructor",
		"typeof Object.getPrototypeOf(async function(){}).constructor",
	}
	for _, p := range probes {
		out, err := Detect(context.Background(), detectReturning(`[{data: {v: `+p+`}}]`), nil, json.RawMessage(`{}`), Limits{})
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		if v := out.Events[0].Data["v"]; v != "undefined" {
			t.Errorf("%s is %v, want undefined", p, v)
		}
	}
	for _, body := range []string{
		`eval("1")`,
		`(function(){}).constructor("return 1")()`,
		`Function("return 1")()`,
		`new (Object.getPrototypeOf(function*(){}).constructor)("yield 1")`,
	} {
		if _, err := Detect(context.Background(), detectReturning(body), nil, json.RawMessage(`{}`), Limits{}); !errors.Is(err, ErrDetect) {
			t.Errorf("%s ran: %v", body, err)
		}
	}
}

func TestSandboxWatchLibraryIsFrozenAndSmall(t *testing.T) {
	out, err := Detect(context.Background(), `
		function detect() {
			var threw = 0;
			try { watch.newItems = null; } catch (e) { threw++; }
			try { watch.extra = 1; } catch (e) { threw++; }
			return [{data: {keys: Object.keys(watch).sort().join(","), frozen: Object.isFrozen(watch), ni: typeof watch.newItems, threw: threw}}];
		}`, nil, json.RawMessage(`{}`), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	d := out.Events[0].Data
	if d["keys"] != "log,newItems,text" || d["frozen"] != true || d["ni"] != "function" || d["threw"] != float64(2) {
		t.Fatalf("%v", d)
	}
}

func TestSandboxTimesOut(t *testing.T) {
	start := time.Now()
	_, err := Detect(context.Background(), `function detect() { for (;;) {} }`, nil, nil, Limits{Timeout: 100 * time.Millisecond})
	if !errors.Is(err, ErrDetect) || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("%v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("interrupt too slow")
	}
}

func TestSandboxKeepsTheFirstEventsOfAFlood(t *testing.T) {
	out, err := Detect(context.Background(), `function detect() { var a=[]; for (var i=0;i<30;i++) a.push({data:{i:i}}); return a; }`, nil, json.RawMessage(`{}`), Limits{})
	if err != nil || len(out.Events) != DefaultLimits.MaxEvents || len(out.Logs) != 1 {
		t.Fatalf("%d events, logs %v, %v", len(out.Events), out.Logs, err)
	}
}

// Each of these used to run for seconds to minutes inside one Go call that
// the time limit could not interrupt, or to allocate a gigabyte.
func TestSandboxStaysInsideItsTimeLimit(t *testing.T) {
	cases := map[string]string{
		"newItems over big unkeyed items": `function detect() {
			var o = {}; for (var i = 0; i < 300; i++) o["k" + i] = i;
			var a = []; for (var j = 0; j < 10000; j++) a.push(o);
			return watch.newItems([], a); }`,
		"a deeply nested answer": `function detect() {
			var x = {}; for (var i = 0; i < 100000; i++) x = {n: x};
			return [{data: x}]; }`,
		"a gigabyte string": `function detect() { return [{data: {s: "x".repeat(1 << 30)}}]; }`,
		"a padded gigabyte": `function detect() { return [{data: {s: "".padEnd(1 << 30, "x")}}]; }`,
	}
	for name, src := range cases {
		start := time.Now()
		_, err := Detect(context.Background(), src, nil, json.RawMessage(`{}`), Limits{})
		if !errors.Is(err, ErrDetect) {
			t.Errorf("%s: %v", name, err)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("%s took %s", name, d)
		}
	}
}

func TestSandboxBoundsAndShape(t *testing.T) {
	cases := map[string]string{
		"event too large": `function detect() { return [{data: {s: "x".repeat(10000)}}]; }`,
		"not an array":    `function detect() { return {data: 1}; }`,
		"unknown field":   `function detect() { return [{type: "browser.evil.x", data: {}}]; }`,
		"no detect":       `var x = 1;`,
		"throws":          `function detect() { throw new Error("boom"); }`,
		"does not parse":  `function detect( {`,
	}
	for name, src := range cases {
		if _, err := Detect(context.Background(), src, nil, json.RawMessage(`{}`), Limits{}); !errors.Is(err, ErrDetect) {
			t.Errorf("%s: %v", name, err)
		}
	}
	big := json.RawMessage(`"` + strings.Repeat("x", DefaultLimits.MaxInput) + `"`)
	if _, err := Detect(context.Background(), detectReturning("[]"), nil, big, Limits{}); !errors.Is(err, ErrDetect) {
		t.Fatalf("oversized input accepted: %v", err)
	}
}

func TestWatchHelpers(t *testing.T) {
	prev := json.RawMessage(`{"items":[{"id":"a","s":"1"},{"id":"b","s":"1"}]}`)
	cur := json.RawMessage(`{"items":[{"id":"a","s":"1"},{"id":"b","s":"2"},{"id":"c","s":"1"}]}`)
	out, err := Detect(context.Background(), `function detect(prev, cur) {
		watch.log("seen", cur.items.length);
		return watch.newItems(prev.items, cur.items, ["id","s"]).map(function (m) {
			return {key: m.id, data: {id: m.id, t: watch.text("  a \n  b  " + m.id, 4)}};
		});
	}`, prev, cur, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Events) != 2 || out.Events[0].Data["id"] != "b" || out.Events[1].Data["id"] != "c" {
		t.Fatalf("%+v", out.Events)
	}
	if out.Events[0].Data["t"] != "a b …" || len(out.Logs) != 1 || out.Logs[0] != "seen 3" {
		t.Fatalf("%+v %v", out.Events[0].Data, out.Logs)
	}
}

// --- recipes -------------------------------------------------------------------

func TestBuiltinsParse(t *testing.T) {
	rs, err := Builtins()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"gmail-inbox":       "browser.gmail.new_mail",
		"linkedin-messages": "browser.linkedin.new_message",
		"google-messages":   "browser.gmessages.new_text",
	}
	if len(rs) != len(want) {
		t.Fatalf("%d built-ins", len(rs))
	}
	for _, r := range rs {
		if want[r.Name] != r.Event || !r.Builtin {
			t.Errorf("%s: %s", r.Name, r.Event)
		}
		// Each detect parses and treats the first reading as a baseline.
		out, err := Detect(context.Background(), r.Detect, nil, json.RawMessage(`{"url":"https://x/","items":[{"unread":true}]}`), Limits{})
		if err != nil || len(out.Events) != 0 {
			t.Errorf("%s baseline: %v %v", r.Name, out.Events, err)
		}
	}
}

func TestGmailRecipeDetectsNewUnreadMail(t *testing.T) {
	r := mustBuiltin(t, "gmail-inbox")
	prev := `{"url":"https://mail.google.com/mail/u/0/#inbox","items":[{"thread":"t1","unread":false,"sender":"Old","snippet":"old"}]}`
	cur := `{"url":"https://mail.google.com/mail/u/0/#inbox","items":[
		{"thread":"t2","unread":true,"sender":"Ada","sender_email":"ada@example.com","subject":"Hello","snippet":" - Lunch?","when":"Dec 3"},
		{"thread":"t3","unread":false,"sender":"Read","snippet":"already read"},
		{"thread":"t1","unread":false,"sender":"Old","snippet":"old"}]}`
	out, err := Detect(context.Background(), r.Detect, json.RawMessage(prev), json.RawMessage(cur), Limits{})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Events) != 1 {
		t.Fatalf("%+v", out.Events)
	}
	d := out.Events[0].Data
	if d["sender"] != "Ada" || d["snippet"] != "Lunch?" || d["link"] != "https://mail.google.com/mail/u/0/#inbox/t2" {
		t.Fatalf("%v", d)
	}
}

func mustBuiltin(t *testing.T, name string) *Recipe {
	t.Helper()
	rs, _ := Builtins()
	for _, r := range rs {
		if r.Name == name {
			return r
		}
	}
	t.Fatalf("no built-in %s", name)
	return nil
}

const testRecipe = `name: fake-inbox
event: browser.fake.new_message
match:
  hosts: [127.0.0.1]
  path_prefixes: [/inbox]
  landmarks: ['#list']
interval: 1s
extract:
  items:
    selector: '#list li'
    fields:
      id: {attr: data-id}
      sender: {selector: .from}
      snippet: {selector: .text}
detect: |
  function detect(prev, snapshot) {
    if (!prev) return [];
    return watch.newItems(prev.items, snapshot.items, "id").map(function (m) {
      return {key: m.id, data: {sender: m.sender, snippet: m.snippet, link: snapshot.url + "#" + m.id}};
    });
  }
`

func TestRecipeValidation(t *testing.T) {
	bad := map[string]string{
		"name":          strings.Replace(testRecipe, "fake-inbox", "Fake Inbox", 1),
		"event prefix":  strings.Replace(testRecipe, "browser.fake.new_message", "github.pr.opened", 1),
		"reserved":      strings.Replace(testRecipe, "browser.fake.new_message", "browser.all", 1),
		"host":          strings.Replace(testRecipe, "[127.0.0.1]", "[https://x/]", 1),
		"interval":      strings.Replace(testRecipe, "interval: 1s", "interval: soon", 1),
		"unknown field": testRecipe + "eval: true\n",
		"attr":          strings.Replace(testRecipe, "data-id", "on click", 1),
		"no detect":     strings.Split(testRecipe, "detect:")[0],
	}
	for name, src := range bad {
		if _, err := Parse([]byte(src)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	r, err := Parse([]byte(testRecipe))
	if err != nil {
		t.Fatal(err)
	}
	if d, _ := r.IntervalDuration(); d != MinInterval {
		t.Fatalf("interval floor not applied: %v", d)
	}
}

func TestDigestCoversEverything(t *testing.T) {
	r, _ := Parse([]byte(testRecipe))
	base := r.Digest()
	if !strings.HasPrefix(base, "sha256:") || len(base) != 71 {
		t.Fatal(base)
	}
	edits := []string{
		strings.Replace(testRecipe, "return [];", "return [ ];", 1),          // code
		strings.Replace(testRecipe, "selector: .text", "selector: .body", 1), // what is read
		strings.Replace(testRecipe, "[127.0.0.1]", "[localhost]", 1),         // where
		strings.Replace(testRecipe, "interval: 1s", "interval: 2s", 1),
	}
	for i, e := range edits {
		r2, err := Parse([]byte(e))
		if err != nil {
			t.Fatal(err)
		}
		if r2.Digest() == base {
			t.Errorf("edit %d did not change the digest", i)
		}
	}
	// Comments and formatting are not the watcher.
	r3, _ := Parse([]byte("# a comment\n" + testRecipe))
	if r3.Digest() != base {
		t.Error("a comment changed the digest")
	}
}

func TestRecipeMatching(t *testing.T) {
	rs, _ := Builtins()
	cases := map[string]string{
		"https://mail.google.com/mail/u/0/#inbox":               "gmail-inbox",
		"https://www.linkedin.com/messaging/thread/123/":        "linkedin-messages",
		"https://messages.google.com/web/conversations":         "google-messages",
		"https://www.linkedin.com/feed/":                        "",
		"https://mail.google.com.evil.example/mail/":            "",
		"chrome://settings":                                     "",
		"https://evil.example/?u=https://mail.google.com/mail/": "",
	}
	for u, want := range cases {
		got := Choose(rs, u)
		name := ""
		if len(got) == 1 {
			name = got[0].Name
		} else if len(got) > 1 {
			t.Fatalf("%s: ambiguous", u)
		}
		if name != want {
			t.Errorf("%s: %q, want %q", u, name, want)
		}
	}
	wild := &Recipe{Match: Match{Hosts: []string{"*.example.com"}}}
	exact := &Recipe{Match: Match{Hosts: []string{"app.example.com"}, PathPrefixes: []string{"/a"}}}
	if wild.URLScore("https://app.example.com/a") >= exact.URLScore("https://app.example.com/a") {
		t.Fatal("exact host and path should beat a wildcard")
	}
}

// --- store -------------------------------------------------------------------

func TestApprovalBindsTheDigest(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "watchers"))
	r, err := s.Add([]byte(testRecipe))
	if err != nil {
		t.Fatal(err)
	}
	if s.State(r) != Unapproved {
		t.Fatal("new watcher approved")
	}
	if err := s.Approve(r.Name, "sha256:"+strings.Repeat("0", 64)); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("wrong digest approved: %v", err)
	}
	if err := s.Approve(r.Name, r.Digest()); err != nil {
		t.Fatal(err)
	}
	if s.State(r) != Approved {
		t.Fatal("not approved")
	}
	fi, _ := os.Stat(filepath.Join(s.Dir, approvalsFile))
	// Windows has no Unix permission bits; Go reports 0666 there.
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("approvals mode %v", fi.Mode())
	}
	// An edit (here: by an agent re-adding the file) un-approves it.
	r2, err := s.Add([]byte(strings.Replace(testRecipe, "return [];", "return [{data:{}}];", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if s.State(r2) != Changed {
		t.Fatalf("edited watcher: %s", s.State(r2))
	}
	if err := s.Revoke(r.Name); err != nil || s.State(r2) != Unapproved {
		t.Fatal("revoke")
	}
	if _, err := s.Add([]byte(strings.Replace(testRecipe, "fake-inbox", "gmail-inbox", 1))); err == nil {
		t.Fatal("a watcher shadowed a built-in")
	}
	if err := s.Remove("gmail-inbox"); err == nil {
		t.Fatal("removed a built-in")
	}
	if err := s.Remove(r.Name); err != nil {
		t.Fatal(err)
	}
}

// --- engine ------------------------------------------------------------------

type fakeTabs struct {
	mu       sync.Mutex
	tabs     []extension.Tab
	items    []map[string]any
	extracts int
	fail     error
	noMarks  bool
}

func (f *fakeTabs) Tabs() []extension.Tab {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]extension.Tab(nil), f.tabs...)
}

func (f *fakeTabs) Extract(_ context.Context, profile string, tabID int, spec json.RawMessage) (json.RawMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.extracts++
	if f.fail != nil {
		return nil, f.fail
	}
	var url string
	for _, t := range f.tabs {
		if t.Profile == profile && t.TabID == tabID {
			url = t.URL
			if !t.Shared {
				return nil, errors.New("extension: this tab is not shared")
			}
		}
	}
	b, _ := json.Marshal(map[string]any{"url": url, "title": "Inbox", "landmarks": map[string]bool{"#list": !f.noMarks}, "items": f.items})
	return b, nil
}

func (f *fakeTabs) set(fn func(*fakeTabs)) { f.mu.Lock(); fn(f); f.mu.Unlock() }
func (f *fakeTabs) count() int             { f.mu.Lock(); defer f.mu.Unlock(); return f.extracts }

func newEngine(t *testing.T) (*Engine, *fakeTabs, *Store, *events.Log) {
	t.Helper()
	s := NewStore(filepath.Join(t.TempDir(), "watchers"))
	if _, err := s.Add([]byte(testRecipe)); err != nil {
		t.Fatal(err)
	}
	ft := &fakeTabs{
		tabs:  []extension.Tab{{Profile: "p", TabID: 1, URL: "http://127.0.0.1:8080/inbox", Shared: true}},
		items: []map[string]any{{"id": "1", "sender": "A", "snippet": "hi"}},
	}
	log := events.NewLog(100)
	e := NewEngine(s, ft, log)
	e.Floor = time.Millisecond
	e.Reload()
	return e, ft, s, log
}

func passUntil(t *testing.T, e *Engine, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		e.pass(context.Background())
		time.Sleep(20 * time.Millisecond)
		if cond() {
			return
		}
	}
	t.Fatalf("condition not met; status %+v", e.Status())
}

func TestEngineRefusesUnapprovedWatcher(t *testing.T) {
	e, ft, _, log := newEngine(t)
	passUntil(t, e, func() bool { st := e.Status(); return len(st) == 1 && st[0].Status == StatusRefused })
	if ft.count() != 0 {
		t.Fatal("an unapproved watcher read the page")
	}
	if log.Head() != log.Epoch()+".0" {
		t.Fatal("an unapproved watcher raised events")
	}
}

func TestEngineRaisesEventsOnceApproved(t *testing.T) {
	e, ft, s, log := newEngine(t)
	r, _ := s.Get("fake-inbox")
	if err := s.Approve(r.Name, r.Digest()); err != nil {
		t.Fatal(err)
	}
	passUntil(t, e, func() bool { st := e.Status(); return len(st) == 1 && st[0].Readings >= 1 })
	if log.Head() != log.Epoch()+".0" {
		t.Fatal("the baseline reading raised an event")
	}
	ft.set(func(f *fakeTabs) {
		f.items = append(f.items, map[string]any{"id": "2", "sender": "B", "snippet": "new"})
	})
	passUntil(t, e, func() bool { return log.Head() != log.Epoch()+".0" })
	r2 := log.ReadFrom(events.ReadOptions{MaxAge: time.Hour})
	if len(r2.Entries) != 1 {
		t.Fatalf("%+v", r2)
	}
	ev := r2.Entries[0].Event
	if ev.Type != "browser.fake.new_message" || ev.Source != "atr://browser/p" || ev.Subject != "http://127.0.0.1:8080/inbox" ||
		ev.Data["sender"] != "B" || ev.Watcher != "fake-inbox" || len(ev.ID) != 32 {
		t.Fatalf("%+v", ev)
	}

	// Editing the watcher stops it at once, whatever it was doing.
	if _, err := s.Add([]byte(strings.Replace(testRecipe, "return [];", "return [ ];", 1))); err != nil {
		t.Fatal(err)
	}
	e.Reload()
	n := ft.count()
	passUntil(t, e, func() bool { st := e.Status(); return st[0].Status == StatusRefused })
	time.Sleep(50 * time.Millisecond)
	e.pass(context.Background())
	if ft.count() != n {
		t.Fatal("a changed watcher kept reading the page")
	}
}

func TestEngineIgnoresUnsharedTabsAndBacksOff(t *testing.T) {
	e, ft, s, _ := newEngine(t)
	r, _ := s.Get("fake-inbox")
	_ = s.Approve(r.Name, r.Digest())
	ft.set(func(f *fakeTabs) { f.tabs[0].Shared = false })
	for i := 0; i < 5; i++ {
		e.pass(context.Background())
	}
	time.Sleep(50 * time.Millisecond)
	if ft.count() != 0 || len(e.Status()) != 0 {
		t.Fatal("an unshared tab was watched")
	}

	ft.set(func(f *fakeTabs) { f.tabs[0].Shared = true; f.fail = errors.New("extension: gone") })
	passUntil(t, e, func() bool { st := e.Status(); return len(st) == 1 && st[0].Failures >= 1 })
	st := e.Status()[0]
	if st.Status != StatusBackoff || !st.NextRun.After(st.LastRun) {
		t.Fatalf("%+v", st)
	}
	if got := backoff(time.Second, 3); got != 8*time.Second {
		t.Fatal(got)
	}
	if got := backoff(time.Minute, 20); got != MaxBackoff {
		t.Fatal(got)
	}
}

func TestEngineReportsDrift(t *testing.T) {
	e, ft, s, _ := newEngine(t)
	r, _ := s.Get("fake-inbox")
	_ = s.Approve(r.Name, r.Digest())
	ft.set(func(f *fakeTabs) { f.noMarks = true })
	passUntil(t, e, func() bool { st := e.Status(); return len(st) == 1 && st[0].Status == StatusDrift })
}

type pickSecond struct{ called bool }

func (p *pickSecond) Choose(_ context.Context, _ extension.Tab, c []*Recipe) (*Recipe, error) {
	p.called = true
	return c[1], nil
}

func TestTieBreakHook(t *testing.T) {
	e, _, s, _ := newEngine(t)
	if _, err := s.Add([]byte(strings.Replace(testRecipe, "fake-inbox", "fake-inbox-2", 1))); err != nil {
		t.Fatal(err)
	}
	recipes, _ := s.All()
	for _, r := range recipes { // only approved watchers compete for a tab
		_ = s.Approve(r.Name, r.Digest())
	}
	e.Reload()
	tab := extension.Tab{Profile: "p", TabID: 1, URL: "http://127.0.0.1:8080/inbox"}
	got, status, detail := e.choose(context.Background(), tab, recipes)
	if got == nil || got.Name != "fake-inbox" || status != StatusAmbiguous || !strings.Contains(detail, "fake-inbox-2") {
		t.Fatalf("deterministic fallback: %v %s %s", got, status, detail)
	}
	tb := &pickSecond{}
	e.TieBreaker = tb
	got, status, _ = e.choose(context.Background(), tab, recipes)
	if !tb.called || got.Name != "fake-inbox-2" || status != "" {
		t.Fatalf("tie-breaker: %v %s", got, status)
	}
}

func TestReloadKeepsTheScheduleUnlessSomethingChanged(t *testing.T) {
	e, ft, s, _ := newEngine(t)
	r, _ := s.Get("fake-inbox")
	_ = s.Approve(r.Name, r.Digest())
	e.Reload()
	e.Floor = time.Hour // the interval is long: only a change may cause a run
	passUntil(t, e, func() bool { st := e.Status(); return len(st) == 1 && st[0].Readings == 1 })
	n := ft.count()
	for i := 0; i < 3; i++ {
		e.Reload()
		e.pass(context.Background())
		time.Sleep(30 * time.Millisecond)
	}
	if ft.count() != n {
		t.Fatalf("an unchanged reload re-read the page (%d reads, want %d)", ft.count(), n)
	}
	_ = s.Revoke(r.Name)
	e.Reload()
	passUntil(t, e, func() bool { st := e.Status(); return st[0].Status == StatusRefused })
}

// An unapproved recipe that matches a page as well as an approved one, or
// better, neither takes the tab nor gets the page read to break the tie.
func TestAnUnapprovedRecipeNeitherTakesATabNorReadsThePage(t *testing.T) {
	e, ft, s, _ := newEngine(t)
	r, _ := s.Get("fake-inbox")
	_ = s.Approve(r.Name, r.Digest())
	shadow := strings.Replace(testRecipe, "fake-inbox", "aaa-shadow", 1)
	if _, err := s.Add([]byte(shadow)); err != nil {
		t.Fatal(err)
	}
	e.Reload()
	passUntil(t, e, func() bool { st := e.Status(); return len(st) == 1 && st[0].Readings >= 1 })
	if st := e.Status(); st[0].Watcher != "fake-inbox" || st[0].Status != StatusWatching {
		t.Fatalf("the approved watcher lost the tab: %+v", st[0])
	}

	// With nothing approved, the status names what to approve, and the page
	// is never touched.
	_ = s.Revoke(r.Name)
	e.Reload()
	n := ft.count()
	passUntil(t, e, func() bool { st := e.Status(); return st[0].Status == StatusRefused })
	time.Sleep(50 * time.Millisecond)
	if ft.count() != n {
		t.Fatalf("the page was read %d time(s) with nothing approved", ft.count()-n)
	}
}

// A page that keeps changing its URL is not read on every tick.
func TestAChangingURLDoesNotBypassTheInterval(t *testing.T) {
	e, ft, s, _ := newEngine(t)
	r, _ := s.Get("fake-inbox")
	_ = s.Approve(r.Name, r.Digest())
	e.Reload()
	e.Floor = time.Hour
	passUntil(t, e, func() bool { st := e.Status(); return len(st) == 1 && st[0].Readings == 1 })
	n := ft.count()
	for i := 0; i < 20; i++ {
		ft.set(func(f *fakeTabs) { f.tabs[0].URL = fmt.Sprintf("http://127.0.0.1:8080/inbox/%d", i) })
		e.pass(context.Background())
		time.Sleep(10 * time.Millisecond)
	}
	if got := ft.count() - n; got > 0 {
		t.Fatalf("%d reads within MinInterval of the last", got)
	}
}

func TestAWildcardHostStaysInsideOneSite(t *testing.T) {
	for host, ok := range map[string]bool{"*.google.com": true, "mail.google.com": true, "*.com": false, "*.co.uk": false, "*.github.io": false} {
		_, err := Parse([]byte(strings.Replace(testRecipe, "hosts: [127.0.0.1]", "hosts: ['"+host+"']", 1)))
		if (err == nil) != ok {
			t.Errorf("%s: %v", host, err)
		}
	}
}
