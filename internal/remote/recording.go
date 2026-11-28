package remote

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/imyousuf/agentic-test-runner/internal/record"
)

// RecorderSink feeds a record.Recorder from a Streamer.
//
// It is the only place that knows about both packages, which is what keeps
// record free of any CDP or HTTP type.
type RecorderSink struct {
	r *record.Recorder

	// mu guards the tab below. Text writes it from the tab poll, and Frame and
	// Action read it from the screencast and the binding goroutines.
	mu       sync.Mutex
	targetID string
	url      string
	redact   bool
}

// NewRecorderSink wraps a recorder as a Sink. redact strips the query string
// from the URLs it marks on the timeline, as the log does with --redact-query.
func NewRecorderSink(r *record.Recorder, redact bool) *RecorderSink {
	return &RecorderSink{r: r, redact: redact}
}

// tab is the tab being recorded.
func (k *RecorderSink) tab() string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.targetID
}

// Frame hands the image to the recorder. record.Recorder.Write never blocks,
// so the screencast acknowledgement is never held up by the disk.
func (k *RecorderSink) Frame(f *Frame) {
	if f == nil || len(f.JPEG) == 0 {
		return
	}
	k.r.Write(record.Image{JPEG: f.JPEG, TargetID: k.tab()})
}

// Text watches the control messages for a tab change or a navigation, so the
// player can mark on the timeline where the page moved.
//
// It rides on the tab list the Streamer polls, which is the same message the
// live view uses to draw its tabs. That makes it work for a browser nobody is
// driving through ATR, and it costs the recording nothing.
func (k *RecorderSink) Text(msg []byte) {
	var m struct {
		T     string     `json:"t"`
		Pages []PageInfo `json:"pages"`
	}
	if err := json.Unmarshal(msg, &m); err != nil || m.T != "pages" {
		return
	}
	for _, p := range m.Pages {
		if !p.Active {
			continue
		}
		// A page that is part way through a navigation reports no URL yet.
		// Marking that would put a mark with nothing on it beside the real one.
		if p.URL == "" {
			return
		}
		url := p.URL
		if k.redact {
			url = redactURL(url)
		}
		k.mu.Lock()
		var mark *record.Event
		switch {
		case p.ID != k.targetID:
			k.targetID, k.url = p.ID, p.URL
			mark = &record.Event{T: "tab", TargetID: p.ID, URL: url}
		case p.URL != k.url:
			k.url = p.URL
			mark = &record.Event{T: "nav", TargetID: p.ID, URL: url}
		}
		k.mu.Unlock()
		if mark != nil {
			k.r.Note(*mark)
		}
		return
	}
}

// Log hands one line to the recorder. record.Recorder.Log never blocks either,
// so a busy page cannot hold up the CDP event goroutine.
func (k *RecorderSink) Log(ev record.LogEvent) { k.r.Log(ev) }

// Action records something a viewer did to the page.
func (k *RecorderSink) Action(a Action) {
	k.r.Note(record.Event{T: a.Kind, TargetID: k.tab(), Reason: a.Detail})
}

// Session ties one running recording to the streamer that feeds it. The
// server holds at most one, because a second recording of the same browser
// would only duplicate the frames.
type Session struct {
	mu       sync.Mutex
	store    *record.Store
	streamer *Streamer
	rec      *record.Recorder
	sink     *RecorderSink
	limits   record.Limits
	change   record.ChangeOptions
	encode   bool
	source   string
}

// NewSession prepares the recording control for a server.
func NewSession(store *record.Store, streamer *Streamer, limits record.Limits, encode bool) *Session {
	return &Session{
		store: store, streamer: streamer, limits: limits, encode: encode,
		source: "live-view",
	}
}

// SetSource names what starts the recordings of this session, for the marker
// that tells other viewers a recording is running.
func (s *Session) SetSource(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.source = name
}

// SetChangeOptions tunes the activity detector for the recordings this session
// starts. The zero value keeps the defaults.
func (s *Session) SetChangeOptions(c record.ChangeOptions) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.change = c
}

// Store exposes the recordings library.
func (s *Session) Store() *record.Store { return s.store }

// Active reports whether a recording is running.
func (s *Session) Active() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rec != nil
}

// ErrAlreadyRecording says a second start arrived while one was running.
var ErrAlreadyRecording = fmt.Errorf("a recording is already running")

// Start begins a recording and attaches it to the stream.
func (s *Session) Start(title string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rec != nil {
		return "", ErrAlreadyRecording
	}

	pages, _ := s.streamer.Pages()
	pre := record.Preflight{Root: s.store.Root(), Encode: s.encode, Pages: len(pages)}
	if err := record.FirstError(pre.Run()); err != nil {
		return "", err
	}

	rec, err := record.Start(s.store, record.StartOptions{
		Title:   title,
		Browser: s.streamer.Version(),
		Options: record.Options{
			Quality:  s.streamer.opts.Quality,
			MaxWidth: s.streamer.opts.MaxWidth,
			FPS:      s.streamer.opts.FPS,
			Policy:   s.streamer.Policy(),
		},
		Limits: s.limits,
		Change: s.change,
		Source: s.source,
		// No body and no header is not a setting, it is what the tap collects.
		// It goes in the manifest anyway, so a reader years from now can tell
		// "this recording kept none" from "this recording is too old to say".
		Capture: record.DevTools{RedactQuery: s.streamer.RedactQuery()},
	})
	if err != nil {
		return "", err
	}

	sink := NewRecorderSink(rec, s.streamer.RedactQuery())
	// Seed the recording with what is on the screen now. Without this a still
	// page would produce nothing until the heartbeat came round.
	if f, err := s.streamer.Snapshot(); err == nil {
		sink.Frame(f)
	} else if f := s.streamer.LastFrame(); f != nil {
		sink.Frame(f)
	}
	s.streamer.AddSink(sink)
	// Tell the new sink which tab it is recording. The poll only speaks when
	// the tabs change, so without this the recording has no idea where it is
	// until the first navigation.
	s.streamer.publishPages()

	s.rec, s.sink = rec, sink
	return rec.ID(), nil
}

// Stop ends the recording and writes its manifest.
//
// The recording stays the session's until its manifest is on the disk. Two
// stops can overlap -- "atr record stop" answered by Publish while the
// recorder's own loop stops it too -- and the second has to wait for the
// first and get its manifest. Let go of the recording any earlier and the
// second finds nothing running and no manifest yet, and a recorder that
// exits on that takes the half-written manifest with it.
func (s *Session) Stop() (*record.Manifest, error) {
	s.mu.Lock()
	rec, sink := s.rec, s.sink
	s.mu.Unlock()

	if rec == nil {
		return nil, fmt.Errorf("no recording is running")
	}
	// Detach first. Stopping a recording must not interrupt the people who
	// are still watching the live view.
	s.streamer.RemoveSink(sink)
	// Recorder.Stop runs once; a call that overlaps it waits for it and gets
	// the same manifest.
	m, err := rec.Stop()

	s.mu.Lock()
	if s.rec == rec {
		s.rec, s.sink = nil, nil
	}
	s.mu.Unlock()
	return m, err
}

// stopIf stops rec if it is still the session's recording. Publish decides
// to stop one recording, and a stop and a new start can land between that
// and the call: what was meant for the old one must not end the new one.
func (s *Session) stopIf(rec *record.Recorder) (*record.Manifest, error) {
	s.mu.Lock()
	current := s.rec
	s.mu.Unlock()
	if current != rec {
		return nil, fmt.Errorf("that recording has already stopped")
	}
	return s.Stop()
}

// Status reports the recording in progress, or an idle status.
func (s *Session) Status() record.Status {
	s.mu.Lock()
	rec := s.rec
	s.mu.Unlock()
	if rec == nil {
		return record.Status{}
	}
	return rec.Status()
}

// elsewhereJSON shapes the running recordings of other processes for the
// client. It is always a list, never null, so the page has nothing to guard.
func elsewhereJSON(live []record.Live) []map[string]any {
	out := make([]map[string]any, 0, len(live))
	for _, l := range live {
		out = append(out, map[string]any{
			"id":        l.ID,
			"title":     l.Title,
			"source":    l.Source,
			"elapsedMs": l.ElapsedMs(),
		})
	}
	return out
}

// Publish broadcasts the recording status once a second, so the button in the
// page shows the elapsed time and the frame count without polling.
//
// It also enforces the limits: a recording that reaches --max-duration or
// --max-size stops itself and keeps what it captured. And it answers "atr
// record stop", which asks rather than signals. Whoever owns a session runs
// this, or neither works.
func (s *Session) Publish(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	var wasActive, wasElsewhere bool
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.mu.Lock()
			rec := s.rec
			s.mu.Unlock()

			// "atr record stop" asks through the recording directory, whoever
			// owns it, so it stops the recording and not this process.
			if rec != nil && (rec.Full() || rec.StopRequested()) {
				note := "the recording reached its limit and stopped"
				switch {
				case rec.Err() != nil:
					note = "the recording stopped: " + rec.Err().Error()
				case !rec.Full():
					note = "the recording was stopped by \"atr record stop\""
				}
				if _, err := s.stopIf(rec); err != nil {
					s.broadcastRecord(record.Status{}, err.Error())
					continue
				}
				s.broadcastRecord(record.Status{}, note)
				wasActive = false
				continue
			}

			st := s.Status()
			// Somebody else may be recording this browser: "atr record" is its
			// own process and knows nothing about this server. Stay quiet only
			// when nothing is running and nothing was running a moment ago.
			elsewhere := len(s.Elsewhere()) > 0
			if !st.Recording && !wasActive && !elsewhere && !wasElsewhere {
				continue
			}
			wasActive, wasElsewhere = st.Recording, elsewhere
			s.broadcastRecord(st, "")
		}
	}
}

// Elsewhere lists the recordings of this library that some other process is
// writing. A viewer needs to see them: the frames on the screen are being kept
// by somebody, even when the button in this page says Record.
func (s *Session) Elsewhere() []record.Live {
	if s == nil || s.store == nil {
		return nil
	}
	all, err := s.store.Running()
	if err != nil {
		return nil
	}
	mine := s.Status().ID
	out := make([]record.Live, 0, len(all))
	for _, l := range all {
		if l.ID != mine {
			out = append(out, l)
		}
	}
	return out
}

func (s *Session) broadcastRecord(st record.Status, note string) {
	body := map[string]any{
		"t":         "record",
		"recording": st.Recording,
		"id":        st.ID,
		"title":     st.Title,
		"elapsedMs": st.ElapsedMs,
		"frames":    st.Frames,
		"bytes":     st.Bytes,
		"dropped":   st.Dropped,
		"elsewhere": elsewhereJSON(s.Elsewhere()),
	}
	if note != "" {
		body["note"] = note
	}
	msg, err := json.Marshal(body)
	if err != nil {
		return
	}
	s.streamer.emitText(msg)
}
