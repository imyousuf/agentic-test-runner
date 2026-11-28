package remote

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"strings"
	"time"

	"github.com/go-rod/rod"
	"github.com/ysmood/gson"

	"github.com/imyousuf/agentic-test-runner/internal/browser"
)

/*
timelineBinding is the JS→Go function the capture script calls.

It is deliberately not the name "atr browser record" uses. Both can be
capturing from the same page -- writing a spec and recording a session are
things people do together -- and one global would mean whichever attached
second silently replaced the first.
*/
const timelineBinding = "__atrTimelineEvent"

// newTimelineBinding names one streamer's binding: timelineBinding and a
// suffix of its own.
//
// One name for every streamer did not work. "atr remote" and "atr record" can
// both capture from one page, the capture script attaches once per name, and
// the page holds one function under it: whichever attached last. When that
// one exited, every click went to a binding nobody listened to, until the page
// reloaded. A name nobody else holds also leaves page script nothing it can
// guess, and call, to put a mark of its own on the timeline.
func newTimelineBinding() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return timelineBinding + "_" + hex.EncodeToString(b)
}

/*
startActions puts what a person or an agent did onto the recording's timeline.

Until this existed, the marks came from the live view's own input handlers, so
a click only counted if a human moved a mouse in the live view. Everything an
agent did -- every compiled test, every "atr browser click", every MCP call --
produced a recording whose timeline showed navigations and errors and not one
interaction. That is the wrong way round: the recording exists to explain an
agent's run.

The script is the one "atr browser record" uses, because it is the only thing
that reads a DOM event properly: selectors, shadow DOM, click de-duplication
and password masking are hard enough to get right once.

What reaches the timeline is only the shape of the action. A "type" mark says
somebody typed; it never says what. The script does mask password fields, but
the mark carries no value at all, because a search box and a passphrase are
typed the same way.
*/
func (s *Streamer) startActions(page *rod.Page, gen int) {
	// A context of its own rather than the stream's. The stream's is cancelled
	// when the tab is left, and a binding asked to go on a cancelled page is
	// never removed: one more global in the tab for every visit.
	ctx, cancel := context.WithCancel(context.Background())
	p := page.Context(ctx)

	// Attaching needs the renderer to answer. One that never does is given
	// up on, which cancels the calls still waiting on it.
	attached := make(chan struct{})
	go func() {
		select {
		case <-attached:
		case <-time.After(cdpTimeout):
			cancel()
		}
	}()
	stop, err := p.Expose(s.binding, func(payload gson.JSON) (any, error) {
		if act, ok := timelineAction(payload); ok {
			s.act(act)
		}
		return nil, nil
	})
	if err == nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		// A page that will not take the binding still streams and still logs.
		// Losing the marks is worth less than losing the picture.
		cancel()
		return
	}

	script := browser.CaptureScript(s.binding, false)
	// On every document, so a navigation does not silently end the capture,
	// and once now, because the current document has already loaded.
	remove, _ := p.EvalOnNewDocument(script)
	_, _ = p.Timeout(cdpTimeout).Eval(`() => { ` + script + ` }`)
	close(attached)

	detach := func() {
		// Bounded, and then cancelled either way: a renderer that has wedged
		// answers neither call, and the stop must not wait on it.
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = stop()
			if remove != nil {
				_ = remove()
			}
		}()
		select {
		case <-done:
		case <-time.After(cdpTimeout):
		}
		cancel()
	}

	s.mu.Lock()
	if s.gen != gen {
		// The stream moved on while this was attaching.
		s.mu.Unlock()
		detach()
		return
	}
	s.actionStops = append(s.actionStops, detach)
	s.mu.Unlock()
}

// stopActions detaches the capture from the page it was on. Called when the
// stream stops, before its page is cancelled.
func (s *Streamer) stopActions() {
	s.mu.Lock()
	stops := s.actionStops
	s.actionStops = nil
	s.mu.Unlock()
	for _, stop := range stops {
		stop()
	}
}

// typedWithAlt reports whether a key combination is a character typed with
// AltGr or Option, rather than a shortcut: Alt is held, and the key is one
// character rather than a named key such as Enter or F5.
func typedWithAlt(combo string) bool {
	// The key itself may be "+", as in "Ctrl+Alt++".
	mods, key := "", combo
	if strings.HasSuffix(combo, "++") {
		mods, key = combo[:len(combo)-2], "+"
	} else if i := strings.LastIndex(combo, "+"); i >= 0 {
		mods, key = combo[:i], combo[i+1:]
	}
	if len([]rune(key)) != 1 {
		return false
	}
	for _, mod := range strings.Split(mods, "+") {
		if mod == "Alt" {
			return true
		}
	}
	return false
}

/*
timelineAction turns one captured DOM event into a mark, or drops it.

Two kinds are dropped rather than translated. A scroll is continuous and would
bury every other mark on the bar. A navigation is already on the timeline from
the page poll, which sees the ones no interaction caused.
*/
func timelineAction(payload gson.JSON) (Action, bool) {
	switch payload.Get("type").Str() {
	case "click", "double_click":
		return Action{Kind: "click", Detail: label(payload)}, true

	case "keypress":
		// A named combination, such as Ctrl+A or Enter. Not a character: the
		// script only reports a keypress when a modifier or a named key is
		// involved, so this cannot spell out what was typed -- except where
		// typing itself takes a modifier. AltGr arrives as Ctrl+Alt, and
		// macOS's Option as Alt, and with them "@", "{" or "€" on a European
		// keyboard, into a password field as readily as anywhere.
		value := payload.Get("value").Str()
		if typedWithAlt(value) {
			return Action{Kind: "type"}, true
		}
		return Action{Kind: "key", Detail: value}, true

	case "fill", "select_option":
		// No detail, on purpose. The value is what somebody typed or chose,
		// and a passphrase is typed exactly like a search term.
		return Action{Kind: "type"}, true
	}
	return Action{}, false
}

// label is the shortest honest description of what was acted on: its visible
// text if it has any, otherwise the selector that found it.
func label(payload gson.JSON) string {
	if text := strings.TrimSpace(payload.Get("innerText").Str()); text != "" {
		return clip(text, 60)
	}
	return clip(strings.TrimSpace(payload.Get("selector").Str()), 60)
}
