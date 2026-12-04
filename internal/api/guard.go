package api

import (
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
)

/*
guard refuses what a page on another site can make the user's browser send to
a daemon.

Nothing here authenticates, so the loopback bind is the boundary, and the
user's own browser is inside it. Two things would let any site the user visits
reach through it and drive the browser (a logged-in one, perhaps) or the
desktop:

  - A cross-site request. A form or a no-cors fetch on any page reaches
    127.0.0.1. The browser sends it and only withholds the answer, which is
    enough to navigate, or to evaluate script in the page.
  - DNS rebinding. A site points its own name at 127.0.0.1, and from then on
    it is same-origin with the daemon and reads every answer.

So a request has to name the daemon by an address, by localhost, or by the
name it was bound to, which a rebound name is not. A request the browser says
came from another site is refused. A POST has to carry a JSON body, which a
page on another site cannot send without a CORS preflight, and the daemon
answers none.

The CLI, the MCP server and curl send neither Sec-Fetch-Site nor Origin, so
they are let through. The CLI marks every POST as JSON.

This is internal/remote's guard, less what the live view needs for its own
page: the daemons serve no page, so nothing on one is ever same-origin.
*/
func guard(bind string, next http.Handler) http.Handler {
	return guardWith(bind, next, nil)
}

// guardWith is guard with one narrow exception: a request for which
// crossOK returns true skips the cross-site check (and only that). The
// browser daemon uses it for the extension's WebSocket alone, from the exact
// extension origin; the extension then has to authenticate with its paired
// token in its first message. Every other route, and that route from any
// other origin, is guarded as before.
func guardWith(bind string, next http.Handler, crossOK func(*http.Request) bool) http.Handler {
	bindName := ""
	if h := hostOnly(bind); h != "" && net.ParseIP(h) == nil {
		bindName = h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hostAllowed(r.Host) && (bindName == "" || hostOnly(r.Host) != bindName) {
			http.Error(w, "this daemon answers only to localhost, an IP address, or the name "+
				"given with --bind, not to "+r.Host, http.StatusForbidden)
			return
		}
		if crossSite(r) && (crossOK == nil || !crossOK(r)) {
			http.Error(w, "refused a request from another site", http.StatusForbidden)
			return
		}
		if r.Method == http.MethodPost && !isJSON(r.Header.Get("Content-Type")) {
			http.Error(w, "a POST must have Content-Type: application/json", http.StatusUnsupportedMediaType)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// hostAllowed reports whether the Host a request names is one that no other
// site can point at the daemon. An address is reached as written, and
// browsers resolve localhost and its subdomains to loopback themselves.
func hostAllowed(hostport string) bool {
	if hostport == "" {
		return true // HTTP/1.0, which no browser speaks
	}
	host := hostOnly(hostport)
	if net.ParseIP(host) != nil {
		return true
	}
	return host == "localhost" || strings.HasSuffix(host, ".localhost")
}

// crossSite reports whether the browser says r came from a page. A browser
// marks every request with Sec-Fetch-Site; an older one that does not still
// sends Origin with anything other than a GET.
//
// "same-site" is refused too: it is another port on this host, which is any
// development server, including the application under test in the very
// browser the daemon drives. Only "none" (typed into the address bar) and
// "same-origin" pass, and the daemon serves no page for the second to come
// from, short of DNS rebinding, which the Host check has already refused.
func crossSite(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "none":
		return false
	case "":
		origin := r.Header.Get("Origin")
		if origin == "" {
			return false // not from a page at all
		}
		u, err := url.Parse(origin)
		if err != nil || u.Host == "" {
			return true // includes "null", from a sandboxed frame or a file
		}
		return !strings.EqualFold(u.Host, r.Host)
	}
	return true
}

// isJSON reports whether a Content-Type is application/json, parameters
// such as charset aside.
func isJSON(contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	return err == nil && mediaType == "application/json"
}

// hostOnly lowercases a host and drops its port, its brackets and a trailing
// dot.
func hostOnly(hostport string) string {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	return strings.TrimSuffix(strings.ToLower(strings.Trim(host, "[]")), ".")
}
