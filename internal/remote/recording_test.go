package remote

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/imyousuf/agentic-test-runner/internal/record"
)

func testJPEG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 32, 32)), nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func pagesMsg(id, url string) []byte {
	return []byte(`{"t":"pages","pages":[{"id":"` + id + `","url":"` + url + `","active":true}]}`)
}

// A single page application changes its URL without ever changing its tab. The
// timeline has to mark that, or a whole session of a React app looks like one
// long page with nothing happening on it.
func TestTheSinkMarksATabChangeAndANavigation(t *testing.T) {
	store, err := record.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rec, err := record.Start(store, record.StartOptions{Title: "a test"})
	if err != nil {
		t.Fatal(err)
	}
	sink := NewRecorderSink(rec, false)
	sink.Frame(&Frame{JPEG: testJPEG(t)})

	sink.Text(pagesMsg("A1", "https://example.test/one"))
	sink.Text(pagesMsg("A1", "https://example.test/one")) // no change, no mark
	sink.Text(pagesMsg("A1", ""))                         // part way through, no mark
	sink.Text(pagesMsg("A1", "https://example.test/two"))
	sink.Text(pagesMsg("B2", "https://other.test/"))
	sink.Action(Action{Kind: "click", Detail: "left"})

	m, err := rec.Stop()
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, ev := range m.Events {
		kinds = append(kinds, ev.T)
	}
	want := []string{"tab", "nav", "tab", "click"}
	if len(kinds) != len(want) {
		t.Fatalf("events = %v, want %v", kinds, want)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("events = %v, want %v", kinds, want)
		}
	}
	if m.Events[3].TargetID != "B2" {
		t.Errorf("the click was filed under %q, want the tab it happened in", m.Events[3].TargetID)
	}
}

// actorSink collects the actions a Streamer reports.
type actorSink struct{ acts []Action }

func (a *actorSink) Frame(*Frame)      {}
func (a *actorSink) Text([]byte)       {}
func (a *actorSink) Action(act Action) { a.acts = append(a.acts, act) }

// --redact-query covers the timeline as well as the log. A navigation mark
// carries the page's URL, and the manifest that holds it says redactQuery.
func TestTheSinkRedactsTheURLsItMarks(t *testing.T) {
	store, err := record.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rec, err := record.Start(store, record.StartOptions{Title: "redacted"})
	if err != nil {
		t.Fatal(err)
	}
	sink := NewRecorderSink(rec, true)
	sink.Frame(&Frame{JPEG: testJPEG(t)})
	sink.Text(pagesMsg("A1", "https://example.test/one?token=s3cret"))
	sink.Text(pagesMsg("A1", "https://example.test/cb#access_token=s3cret"))

	m, err := rec.Stop()
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Events) != 2 {
		t.Fatalf("events = %+v, want a tab and a nav", m.Events)
	}
	for _, ev := range m.Events {
		if strings.Contains(ev.URL, "s3cret") {
			t.Errorf("%s mark kept %q", ev.T, ev.URL)
		}
	}
	if got := m.Events[0].URL; got != "https://example.test/one?…" {
		t.Errorf("tab mark = %q", got)
	}
}

// The tab poll writes the sink's tab while the screencast and the binding read
// it. go test -race is what checks this.
func TestTheSinkIsSafeAcrossGoroutines(t *testing.T) {
	store, err := record.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rec, err := record.Start(store, record.StartOptions{Title: "racing"})
	if err != nil {
		t.Fatal(err)
	}
	sink := NewRecorderSink(rec, false)
	img := testJPEG(t)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			sink.Text(pagesMsg(fmt.Sprintf("T%d", i%3), fmt.Sprintf("https://example.test/%d", i)))
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			sink.Frame(&Frame{JPEG: img})
			sink.Action(Action{Kind: "click"})
		}
	}()
	wg.Wait()
	if _, err := rec.Stop(); err != nil {
		t.Fatal(err)
	}
}

// Two stops overlap when "atr record stop" is answered by Publish while the
// recorder's own loop stops the recording too. Whichever comes second must
// never see "nothing is running" before the manifest is on the disk: it waits
// for the first and gets the same manifest, or arrives after it and finds the
// manifest there.
func TestOverlappingStopsBothGetTheManifest(t *testing.T) {
	for round := 0; round < 20; round++ {
		store, err := record.NewStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		rec, err := record.Start(store, record.StartOptions{Title: "overlap"})
		if err != nil {
			t.Fatal(err)
		}
		sink := NewRecorderSink(rec, false)
		for i := 0; i < 20; i++ {
			sink.Frame(&Frame{JPEG: testJPEG(t)})
		}
		s := NewSession(store, NewStreamer(Options{}), record.Limits{}, false)
		s.rec, s.sink = rec, sink

		var wg sync.WaitGroup
		var mu sync.Mutex
		got := 0
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				m, err := s.Stop()
				if err == nil {
					mu.Lock()
					got++
					mu.Unlock()
					if m.ID != rec.ID() {
						t.Errorf("stop returned %q, want %s", m.ID, rec.ID())
					}
					return
				}
				if _, lerr := store.Load(rec.ID()); lerr != nil {
					t.Errorf("round %d: %q while the manifest is not there yet: %v", round, err, lerr)
				}
			}()
		}
		wg.Wait()
		if got == 0 {
			t.Errorf("round %d: neither stop returned the manifest", round)
		}
		if s.Active() {
			t.Error("the session still holds the recording after both stops")
		}
	}
}

// "atr record stop" the way the detached recorder meets it: a stop request
// that Publish answers, and the recorder's own loop polling Status. The
// moment the loop reads "not recording", the manifest has to be on the disk,
// or the recorder exits without it.
func TestAStopRequestLeavesNoMomentWithoutAManifest(t *testing.T) {
	for round := 0; round < 5; round++ {
		store, err := record.NewStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		rec, err := record.Start(store, record.StartOptions{Title: "requested"})
		if err != nil {
			t.Fatal(err)
		}
		sink := NewRecorderSink(rec, false)
		for i := 0; i < 50; i++ {
			sink.Frame(&Frame{JPEG: testJPEG(t)})
		}
		s := NewSession(store, NewStreamer(Options{}), record.Limits{}, false)
		s.rec, s.sink = rec, sink

		ctx, cancel := context.WithCancel(context.Background())
		go s.Publish(ctx)
		if err := store.RequestStop(rec.ID()); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(10 * time.Second)
		for s.Status().Recording {
			if time.Now().After(deadline) {
				t.Fatal("the request was never answered")
			}
			time.Sleep(time.Millisecond)
		}
		if _, err := store.Load(rec.ID()); err != nil {
			t.Errorf("round %d: not recording, and no manifest: %v", round, err)
		}
		cancel()
	}
}
