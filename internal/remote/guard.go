package remote

import (
	"net"
	"net/http"
	"net/url"
	"strings"
)

/*
guard refuses what a page on another site can make the user's browser send.

Nothing here authenticates (see NewServer), so the loopback bind is the
boundary -- and the user's own browser is inside it. Two things would let any
site the user visits reach through it:

  - A cross-site request. A form or an <img> on any page reaches 127.0.0.1; the
    browser sends it and only withholds the answer. That is enough to navigate
    the browser, or to start, stop or delete a recording.
  - DNS rebinding. A site points its own name at 127.0.0.1, and from then on it
    is same-origin with this server and reads every answer: the tabs, the
    frames, the devtools log of whatever the browser is logged in to.

So a request has to name this server by an address or by localhost, which a
rebound name cannot, and one the browser says came from another site is
refused. The exception is opening the page itself from a link, which is a
navigation and carries nothing back to the site it came from. Nor may another
site frame the page, where a click meant for it would land in the browser.
*/
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "frame-ancestors 'self'")
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")

		if !hostAllowed(r.Host) {
			http.Error(w, "this live view answers only to localhost or an IP address, "+
				"not to "+r.Host, http.StatusForbidden)
			return
		}
		if crossSite(r) && !openingThePage(r) {
			http.Error(w, "refused a request from another site", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// hostAllowed reports whether the Host a request names is one that no other
// site can point at this server. An address is reached as written, and
// browsers resolve localhost and its subdomains to loopback themselves.
func hostAllowed(hostport string) bool {
	if hostport == "" {
		return true // HTTP/1.0, which no browser speaks
	}
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.ToLower(strings.Trim(host, "[]")), ".")
	if net.ParseIP(host) != nil {
		return true
	}
	return host == "localhost" || strings.HasSuffix(host, ".localhost")
}

// crossSite reports whether the browser says r came from a page other than
// the live view's own. A browser marks every request with Sec-Fetch-Site; an
// older one that does not still sends Origin with anything other than a GET.
//
// "same-site" is refused as well: it is another port on this host, which is
// any development server -- including the application the agent is testing,
// in the very browser this would hand it.
func crossSite(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "none":
		return false
	case "":
		return r.Header.Get("Origin") != "" && !originAllowed(r)
	}
	return true
}

// openingThePage reports whether r is the browser opening the live view
// itself, as from a link. The API is never that.
func openingThePage(r *http.Request) bool {
	return r.Method == http.MethodGet &&
		r.Header.Get("Sec-Fetch-Mode") == "navigate" &&
		r.Header.Get("Sec-Fetch-Dest") == "document" &&
		!strings.HasPrefix(r.URL.Path, "/api/")
}

// originAllowed reports whether the page r came from may drive the browser,
// which only the live view's own page may: the same scheme-less host and port
// the request names, which guard has already held to an address or localhost.
// A request with no Origin is not from a page at all.
//
// Same-origin rather than "any loopback page": another port on this host is
// another application. It also lets a view reached by its LAN address, under
// --bind 0.0.0.0, open its own socket.
func originAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false // includes "null", from a sandboxed frame or a file
	}
	return strings.EqualFold(u.Host, r.Host)
}
