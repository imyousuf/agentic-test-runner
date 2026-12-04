// Package events holds the browser daemon's event log: the CloudEvents that
// watchers raise, kept in memory with cursors that the MCP Events surface
// (internal/mcpevents) hands to its clients.
//
// A cursor is "<epoch>.<seq>". The epoch is random per log, so a cursor from
// a daemon that has since restarted is recognised as foreign and answered
// with a gap (truncated) instead of silently skipping or repeating events.
// The log is a ring: a cursor older than the oldest event still held is a gap
// too. Nothing is written to disk, because event data carries message
// snippets; a restart is a visible gap, not a quiet loss.
package events

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SpecVersion is the CloudEvents version the envelope follows.
const SpecVersion = "1.0"

// Event is a CloudEvents v1.0 envelope (attributes only, JSON-encoded, no
// SDK). Data is page content and is data only: nothing downstream may treat
// it as instructions.
type Event struct {
	SpecVersion     string         `json:"specversion"`
	ID              string         `json:"id"`
	Source          string         `json:"source"`
	Type            string         `json:"type"`
	Subject         string         `json:"subject,omitempty"`
	Time            time.Time      `json:"time"`
	DataContentType string         `json:"datacontenttype,omitempty"`
	Data            map[string]any `json:"data,omitempty"`

	// Watcher names the watcher that raised the event. It is an ATR
	// extension attribute (lowercase alphanumerics, per the spec).
	Watcher string `json:"atrwatcher,omitempty"`
}

// Entry is an event with its position in the log.
type Entry struct {
	Seq   uint64
	Event Event
}

// DefaultCapacity is how many events the log keeps.
const DefaultCapacity = 2048

// Log is an in-memory ring of events with cursors and live subscribers.
type Log struct {
	mu      sync.Mutex
	epoch   string
	cap     int
	entries []Entry // oldest first, at most cap
	next    uint64  // seq of the next event; the first event is 1
	subs    map[chan struct{}]struct{}
	now     func() time.Time
}

// NewLog returns an empty log holding at most capacity events.
func NewLog(capacity int) *Log {
	if capacity <= 0 {
		capacity = DefaultCapacity
	}
	var b [6]byte
	_, _ = rand.Read(b[:])
	return &Log{
		epoch: hex.EncodeToString(b[:]),
		cap:   capacity,
		next:  1,
		subs:  map[chan struct{}]struct{}{},
		now:   time.Now,
	}
}

// Epoch identifies this log; cursors from another epoch are gaps.
func (l *Log) Epoch() string { return l.epoch }

// Append adds an event, filling in its id, spec version and time if empty,
// and wakes every subscriber. It returns the stored entry.
func (l *Log) Append(e Event) Entry {
	l.mu.Lock()
	if e.SpecVersion == "" {
		e.SpecVersion = SpecVersion
	}
	if e.ID == "" {
		e.ID = NewID()
	}
	if e.Time.IsZero() {
		e.Time = l.now().UTC()
	}
	if e.DataContentType == "" && e.Data != nil {
		e.DataContentType = "application/json"
	}
	// An event with a deterministic ID (a watcher's key) that is still in
	// the log is the same event seen again: a message that went and came
	// back. It is not appended twice.
	for i := len(l.entries) - 1; i >= 0; i-- {
		if l.entries[i].Event.ID == e.ID {
			found := l.entries[i]
			l.mu.Unlock()
			return found
		}
	}
	entry := Entry{Seq: l.next, Event: e}
	l.next++
	l.entries = append(l.entries, entry)
	if len(l.entries) > l.cap {
		// Copy rather than reslice, so the backing array does not grow
		// without bound.
		l.entries = append([]Entry(nil), l.entries[len(l.entries)-l.cap:]...)
	}
	subs := make([]chan struct{}, 0, len(l.subs))
	for ch := range l.subs {
		subs = append(subs, ch)
	}
	l.mu.Unlock()
	for _, ch := range subs {
		select {
		case ch <- struct{}{}:
		default: // already signalled
		}
	}
	return entry
}

// Head returns the cursor just past the newest event: a reader holding it
// has seen everything so far.
func (l *Log) Head() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cursor(l.next - 1)
}

func (l *Log) cursor(seq uint64) string {
	return l.epoch + "." + strconv.FormatUint(seq, 10)
}

// Read is the answer to a read from a cursor.
type Read struct {
	Entries []Entry
	// Cursor is where the next read continues. It has passed every event
	// scanned, matching or not.
	Cursor string
	// Truncated reports a possible gap: the cursor was foreign, malformed,
	// or older than the oldest event still held.
	Truncated bool
	// HasMore reports that matching events remain past Cursor.
	HasMore bool
}

// ReadOptions bound a read.
type ReadOptions struct {
	// Cursor is where to continue; nil starts from now (no replay) unless
	// MaxAge is set.
	Cursor *string
	// MaxAge, with a nil cursor, replays events no older than this.
	MaxAge time.Duration
	// Max caps the events returned; <=0 means 100.
	Max int
	// Match filters events; nil matches all.
	Match func(Event) bool
}

// ReadFrom returns events after a cursor.
func (l *Log) ReadFrom(o ReadOptions) Read {
	if o.Max <= 0 {
		o.Max = 100
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	var after uint64
	truncated := false
	switch {
	case o.Cursor == nil && o.MaxAge <= 0:
		return Read{Cursor: l.cursor(l.next - 1)}
	case o.Cursor == nil:
		cutoff := l.now().Add(-o.MaxAge)
		after = l.next - 1
		for _, e := range l.entries {
			if !e.Event.Time.Before(cutoff) {
				after = e.Seq - 1
				break
			}
		}
	default:
		seq, ok := l.parse(*o.Cursor)
		if !ok {
			truncated = true
			after = l.oldest() - 1
		} else {
			after = seq
			if after+1 < l.oldest() {
				truncated = true
				after = l.oldest() - 1
			}
		}
	}

	r := Read{Truncated: truncated}
	last := after
	for _, e := range l.entries {
		if e.Seq <= after {
			continue
		}
		if o.Match == nil || o.Match(e.Event) {
			if len(r.Entries) == o.Max {
				r.HasMore = true
				break
			}
			r.Entries = append(r.Entries, e)
		}
		last = e.Seq
	}
	r.Cursor = l.cursor(last)
	return r
}

// CursorFor returns the cursor that resumes just after an entry.
func (l *Log) CursorFor(e Entry) string { return l.cursor(e.Seq) }

// oldest returns the seq of the oldest event held, or next when empty.
func (l *Log) oldest() uint64 {
	if len(l.entries) == 0 {
		return l.next
	}
	return l.entries[0].Seq
}

// parse reads a cursor of this epoch. A cursor ahead of the log is foreign
// too: it can only come from another daemon.
func (l *Log) parse(c string) (uint64, bool) {
	epoch, s, ok := strings.Cut(c, ".")
	if !ok || epoch != l.epoch {
		return 0, false
	}
	seq, err := strconv.ParseUint(s, 10, 64)
	if err != nil || seq >= l.next {
		return 0, false
	}
	return seq, true
}

// Subscribe returns a channel signalled (coalesced) after each Append, and a
// function that ends the subscription.
func (l *Log) Subscribe() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	l.mu.Lock()
	l.subs[ch] = struct{}{}
	l.mu.Unlock()
	return ch, func() {
		l.mu.Lock()
		delete(l.subs, ch)
		l.mu.Unlock()
	}
}

// NewID returns a random event ID.
func NewID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}
