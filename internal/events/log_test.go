package events

import (
	"testing"
	"time"
)

func str(s string) *string { return &s }

func appendN(l *Log, n int, typ string) {
	for i := 0; i < n; i++ {
		l.Append(Event{Type: typ, Source: "atr://browser/test"})
	}
}

func TestNilCursorStartsFromNow(t *testing.T) {
	l := NewLog(10)
	appendN(l, 3, "a")
	r := l.ReadFrom(ReadOptions{})
	if len(r.Entries) != 0 || r.Truncated || r.Cursor != l.Head() {
		t.Fatalf("nil cursor replayed: %+v", r)
	}
	l.Append(Event{Type: "a"})
	r = l.ReadFrom(ReadOptions{Cursor: &r.Cursor})
	if len(r.Entries) != 1 || r.Entries[0].Seq != 4 {
		t.Fatalf("did not continue from the watermark: %+v", r)
	}
}

func TestCursorResumesExactlyOnce(t *testing.T) {
	l := NewLog(100)
	c := l.Head()
	appendN(l, 5, "a")
	r := l.ReadFrom(ReadOptions{Cursor: &c, Max: 2})
	if len(r.Entries) != 2 || !r.HasMore {
		t.Fatalf("page 1: %+v", r)
	}
	r2 := l.ReadFrom(ReadOptions{Cursor: &r.Cursor, Max: 10})
	if len(r2.Entries) != 3 || r2.HasMore || r2.Entries[0].Seq != 3 {
		t.Fatalf("page 2: %+v", r2)
	}
	r3 := l.ReadFrom(ReadOptions{Cursor: &r2.Cursor})
	if len(r3.Entries) != 0 || r3.Truncated || r3.Cursor != r2.Cursor {
		t.Fatalf("read past the end: %+v", r3)
	}
}

func TestFilteredReadAdvancesPastNonMatching(t *testing.T) {
	l := NewLog(100)
	c := l.Head()
	appendN(l, 4, "noise")
	appendN(l, 1, "want")
	r := l.ReadFrom(ReadOptions{Cursor: &c, Match: func(e Event) bool { return e.Type == "want" }})
	if len(r.Entries) != 1 || r.Cursor != l.Head() {
		t.Fatalf("%+v head=%s", r, l.Head())
	}
	// Only noise after: the cursor still moves, so a quiet subscription
	// does not rescan forever.
	appendN(l, 3, "noise")
	r = l.ReadFrom(ReadOptions{Cursor: &r.Cursor, Match: func(e Event) bool { return e.Type == "want" }})
	if len(r.Entries) != 0 || r.Cursor != l.Head() {
		t.Fatalf("cursor did not advance over non-matching events: %+v", r)
	}
}

func TestGaps(t *testing.T) {
	l := NewLog(3)
	c := l.Head()
	appendN(l, 5, "a") // seq 1..5; ring keeps 3..5
	r := l.ReadFrom(ReadOptions{Cursor: &c})
	if !r.Truncated || len(r.Entries) != 3 || r.Entries[0].Seq != 3 {
		t.Fatalf("overrun cursor not reported as a gap: %+v", r)
	}

	other := NewLog(3)
	foreign := other.Head()
	r = l.ReadFrom(ReadOptions{Cursor: &foreign})
	if !r.Truncated || len(r.Entries) != 3 {
		t.Fatalf("cursor from another daemon (restart) not a gap: %+v", r)
	}
	for _, bad := range []string{"garbage", l.Epoch() + ".x", l.Epoch() + ".99"} {
		r = l.ReadFrom(ReadOptions{Cursor: str(bad)})
		if !r.Truncated {
			t.Fatalf("malformed cursor %q not a gap", bad)
		}
	}
}

func TestMaxAgeReplay(t *testing.T) {
	l := NewLog(10)
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return now }
	l.Append(Event{Type: "old", Time: now.Add(-10 * time.Minute)})
	l.Append(Event{Type: "new", Time: now.Add(-time.Minute)})
	r := l.ReadFrom(ReadOptions{MaxAge: 5 * time.Minute})
	if len(r.Entries) != 1 || r.Entries[0].Event.Type != "new" {
		t.Fatalf("%+v", r)
	}
}

func TestAppendFillsEnvelopeAndWakes(t *testing.T) {
	l := NewLog(10)
	ch, cancel := l.Subscribe()
	defer cancel()
	e := l.Append(Event{Type: "browser.x.y", Data: map[string]any{"a": 1}})
	if e.Event.ID == "" || e.Event.SpecVersion != "1.0" || e.Event.Time.IsZero() || e.Event.DataContentType != "application/json" {
		t.Fatalf("%+v", e.Event)
	}
	select {
	case <-ch:
	default:
		t.Fatal("subscriber not woken")
	}
}

func TestAnEventSeenAgainIsNotAppendedTwice(t *testing.T) {
	l := NewLog(16)
	a := l.Append(Event{ID: "same", Type: "t"})
	b := l.Append(Event{ID: "same", Type: "t"})
	if a.Seq != b.Seq {
		t.Fatalf("appended twice: %d and %d", a.Seq, b.Seq)
	}
}
