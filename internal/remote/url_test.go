package remote

import (
	"strings"
	"testing"
)

func TestResolveURLSuppliesTheMissingScheme(t *testing.T) {
	cases := map[string]string{
		// The complaint this exists for: Chrome refuses a bare host outright.
		"example.com":          "https://example.com",
		"www.iana.org/domains": "https://www.iana.org/domains",
		"  example.com  ":      "https://example.com",
		"example.com?a=b":      "https://example.com?a=b",

		// A host with a port reads like a scheme and is not one. Localhost
		// and an address are development servers, which speak http.
		"localhost:9333":        "http://localhost:9333",
		"127.0.0.1:7788/#/x":    "http://127.0.0.1:7788/#/x",
		"127.0.0.1:8080/app":    "http://127.0.0.1:8080/app",
		"app.localhost:3000":    "http://app.localhost:3000",
		"[::1]:3000":            "http://[::1]:3000",
		"localhost.example.com": "https://localhost.example.com",

		// A URL inside the query is not this one's scheme.
		"example.com/login?next=https://x": "https://example.com/login?next=https://x",

		// Already absolute: left exactly as it came.
		"https://example.com": "https://example.com",
		"http://example.com":  "http://example.com",
		"HTTP://example.com":  "HTTP://example.com",
		"chrome://version":    "chrome://version",

		// Schemes that carry no authority must not be treated as hosts.
		"about:blank":             "about:blank",
		"data:text/html,<p>hi":    "data:text/html,<p>hi",
		"view-source:https://a.b": "view-source:https://a.b",

		// Protocol-relative, as an href copied out of a page can be.
		"//example.com/a": "https://example.com/a",

		// Nothing in, nothing invented; the caller reports it.
		"":    "",
		"   ": "",
	}
	for in, want := range cases {
		if got := resolveURL(in); got != want {
			t.Errorf("resolveURL(%q) = %q, want %q", in, got, want)
		}
	}
}

// https, never http: an address typed without a scheme must not silently pick
// the insecure one. A site that only serves http will redirect.
func TestResolveURLPrefersHTTPS(t *testing.T) {
	if got := resolveURL("example.com"); got != "https://example.com" {
		t.Errorf("a bare host became %q, want https", got)
	}
}

// A javascript: URL runs in the page the tab is showing, as the user it is
// logged in as, and file: reads the disk. The live view opens web pages only.
func TestNavigableRefusesWhatIsNotAPage(t *testing.T) {
	for _, u := range []string{
		"javascript:alert(document.cookie)", "JavaScript:void(0)", " javascript:1",
		"file:///etc/passwd", "chrome://settings", "devtools://devtools/x",
		"view-source:https://example.com", "data:text/html,<script>1</script>",
		"about:settings",
	} {
		if err := navigable(resolveURL(u)); err == nil {
			t.Errorf("navigable(%q) let it through", u)
		}
	}
	for _, u := range []string{"https://example.com", "HTTP://example.com", "example.com", "localhost:3000", "about:blank"} {
		if err := navigable(resolveURL(u)); err != nil {
			t.Errorf("navigable(%q) = %v, want nil", u, err)
		}
	}
}

// The streamer refuses it itself, so the REST route and the socket both do.
func TestTheStreamerRefusesAJavascriptURL(t *testing.T) {
	st := NewStreamer(Options{})
	for name, err := range map[string]error{
		"navigate": st.Navigate("javascript:alert(1)"),
		"new tab":  st.NewPage("javascript:alert(1)"),
	} {
		if err == nil || !strings.Contains(err.Error(), "only http and https") {
			t.Errorf("%s: got %v, want the refusal", name, err)
		}
	}
}
