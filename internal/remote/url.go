package remote

import (
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"
)

// bareSchemes are the URL schemes that carry no "//" authority.
//
// They matter because the rule below treats anything without a scheme as a
// bare host, and "about:blank" would otherwise become "https://about:blank".
// Recognising one is not accepting it: navigable decides that.
var bareSchemes = map[string]bool{
	"about":       true,
	"blob":        true,
	"chrome":      true,
	"data":        true,
	"devtools":    true,
	"file":        true,
	"javascript":  true,
	"mailto":      true,
	"view-source": true,
}

// hasScheme matches an absolute URL. Only at the start: a query string may
// carry a URL of its own, as "example.com/login?next=https://x" does.
var hasScheme = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*://`)

/*
resolveURL supplies the scheme a person leaves out.

Chrome refuses "example.com" outright -- "Cannot navigate to invalid URL" --
so without this the address box only accepted input that already looked like a
URL, which is not how an address box has behaved in twenty years.

https, not http: an address typed without a scheme should not silently choose
the insecure one. Except for localhost and an address, as Chrome's own box
does: those are development servers, which seldom speak TLS at all, so https
would only fail.
*/
func resolveURL(raw string) string {
	u := strings.TrimSpace(raw)
	if u == "" {
		return u
	}
	// Already absolute.
	if hasScheme.MatchString(u) {
		return u
	}
	// Protocol-relative, as an href copied out of a page can be.
	if strings.HasPrefix(u, "//") {
		return "https:" + u
	}
	// A scheme that takes no authority, such as about:blank. Checked before
	// the host rule, because "localhost:9333" looks exactly like one of these
	// and is a host with a port.
	if scheme, _, found := strings.Cut(u, ":"); found && bareSchemes[strings.ToLower(scheme)] {
		return u
	}
	if local(u) {
		return "http://" + u
	}
	return "https://" + u
}

// local reports whether a bare address names localhost or an IP address.
func local(bare string) bool {
	host := bare
	if i := strings.IndexAny(host, "/?#"); i >= 0 {
		host = host[:i]
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.Trim(host, "[]"))
	return host == "localhost" || strings.HasSuffix(host, ".localhost") || net.ParseIP(host) != nil
}

/*
navigable refuses a URL that is not a web page.

The live view takes an address from whoever reaches it, and a page is all it is
for. A javascript: URL runs its script in whatever the tab is showing -- with
that site's cookies, as the user it is logged in as -- and file: reads the disk
of the machine the browser runs on. chrome: and devtools: are the browser's own
controls. None of that is a page to look at, so only http, https and the blank
page a new tab opens are let through.
*/
func navigable(raw string) error {
	if raw == blankPage {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("not a URL: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		return nil
	}
	return fmt.Errorf("the live view opens only http and https pages, not %s:", strings.ToLower(u.Scheme))
}
