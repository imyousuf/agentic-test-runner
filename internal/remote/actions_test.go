package remote

import (
	"strings"
	"testing"

	"github.com/ysmood/gson"
)

func event(fields map[string]any) gson.JSON { return gson.New(fields) }

/*
The timeline used to be fed by the live view's own input handlers, so a click
counted only if a human moved a mouse in the live view. Every agent-driven
recording showed navigations and errors and not one interaction. These pin the
translation that replaced it.
*/
func TestTimelineActionTranslatesWhatHappened(t *testing.T) {
	cases := []struct {
		name   string
		in     map[string]any
		want   Action
		wanted bool
	}{
		{
			"a click names what was clicked",
			map[string]any{"type": "click", "innerText": "Sign in", "selector": "#submit"},
			Action{Kind: "click", Detail: "Sign in"}, true,
		},
		{
			"with no text it falls back to the selector",
			map[string]any{"type": "click", "innerText": "", "selector": "#submit"},
			Action{Kind: "click", Detail: "#submit"}, true,
		},
		{
			"a double click is still a click",
			map[string]any{"type": "double_click", "innerText": "Open", "selector": "a"},
			Action{Kind: "click", Detail: "Open"}, true,
		},
		{
			"a named combination keeps its name",
			map[string]any{"type": "keypress", "value": "Ctrl+A"},
			Action{Kind: "key", Detail: "Ctrl+A"}, true,
		},
		// A scroll is continuous and would bury every other mark; a navigation
		// is already on the timeline from the page poll.
		{"a scroll is dropped", map[string]any{"type": "scroll"}, Action{}, false},
		{"a navigation is dropped", map[string]any{"type": "navigate"}, Action{}, false},
		{"an unknown kind is dropped", map[string]any{"type": "wat"}, Action{}, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := timelineAction(event(tc.in))
			if ok != tc.wanted {
				t.Fatalf("kept = %v, want %v", ok, tc.wanted)
			}
			if ok && got != tc.want {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

/*
A mark says that somebody typed. It must never say what.

The capture script masks password fields, but that is not enough to rely on: a
passphrase typed into a field nobody marked as a password is typed exactly like
a search term. So the value never leaves the script.
*/
func TestATypeMarkCarriesNoValue(t *testing.T) {
	for _, kind := range []string{"fill", "select_option"} {
		got, ok := timelineAction(event(map[string]any{
			"type":      kind,
			"value":     "hunter2",
			"innerText": "Password",
			"selector":  "#password",
		}))
		if !ok {
			t.Fatalf("%s produced no mark", kind)
		}
		if got.Kind != "type" {
			t.Errorf("%s became %q, want type", kind, got.Kind)
		}
		if got.Detail != "" {
			t.Errorf("%s leaked %q onto the timeline", kind, got.Detail)
		}
	}
}

// Two consumers can capture from one page, so the bindings must differ or
// whichever attaches second silently replaces the first.
func TestTheTimelineBindingIsItsOwn(t *testing.T) {
	if timelineBinding == "__atrRecordEvent" {
		t.Fatal("the timeline shares a binding with \"atr browser record\"")
	}
}

// AltGr arrives as Ctrl+Alt and macOS's Option as Alt, and both type
// characters: "@" and "{" on a European keyboard. A mark of those would spell
// out what was typed, password fields included. A shortcut is still a key.
func TestACharacterTypedWithAltIsTypingNotAKey(t *testing.T) {
	for combo, typed := range map[string]bool{
		"Ctrl+Alt+@": true, "Alt+€": true, "Ctrl+Alt++": true, "Alt+Shift+{": true,
		"Ctrl+A": false, "Enter": false, "Ctrl+Alt+Delete": false, "Alt+F4": false, "Ctrl++": false,
	} {
		got, ok := timelineAction(event(map[string]any{"type": "keypress", "value": combo}))
		if !ok {
			t.Fatalf("%q: dropped", combo)
		}
		if typed && (got.Kind != "type" || got.Detail != "") {
			t.Errorf("%q became %+v, want a type mark with no detail", combo, got)
		}
		if !typed && (got.Kind != "key" || got.Detail != combo) {
			t.Errorf("%q became %+v, want the key", combo, got)
		}
	}
}

// Two streamers on one page each need a binding of their own: the page holds
// one function per name, and the one that exited first would take every click
// with it.
func TestEachStreamerReportsThroughItsOwnBinding(t *testing.T) {
	a, b := NewStreamer(Options{}), NewStreamer(Options{})
	if a.binding == b.binding {
		t.Fatalf("two streamers share the binding %q", a.binding)
	}
	if !strings.HasPrefix(a.binding, timelineBinding+"_") {
		t.Errorf("binding %q does not start with %q", a.binding, timelineBinding)
	}
}
