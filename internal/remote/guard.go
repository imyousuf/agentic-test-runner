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

		if !hostAllowed(r.Host) && !s.hostListed(r.Host) {
			http.Error(w, "this live view answers only to localhost, an IP address, or a "+
				"name given with --allow-host, not to "+r.Host, http.StatusForbidden)
			return
		}
		if s.crossSite(r) && !openingThePage(r) {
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
	host := hostOnly(hostport)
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
func (s *Server) crossSite(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "none":
		return false
	case "":
		return r.Header.Get("Origin") != "" && !s.originAllowed(r)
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
//
// Behind a proxy the page is the proxy's, at a name given with --allow-host,
// while the request may name 127.0.0.1 -- nginx sends the upstream's address
// by default -- so an Origin on a listed name is the live view's own too.
func (s *Server) originAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false // includes "null", from a sandboxed frame or a file
	}
	return strings.EqualFold(u.Host, r.Host) || s.originListed(u)
}

// originListed reports whether a page's origin is at a listed name. A port is
// part of an origin: another port on the proxy's host is another application,
// so an origin with one matches only a name listed with that port, and one
// without matches a name listed without.
func (s *Server) originListed(u *url.URL) bool {
	name := hostOnly(u.Host)
	if p := u.Port(); p != "" {
		return s.origins[net.JoinHostPort(name, p)]
	}
	return s.origins[name]
}

/*
AllowHosts names the hosts, besides localhost and an address, that the live
view answers to: the public name of a reverse proxy in front of it, or a LAN
name. Every name listed is one a page on it may drive the browser from, so it
is a name the person running this controls -- never a wildcard.
*/
//
// A name may carry a port, "live.example.com:8443", for a page served on
// one; the live view answers to that name on any port either way.
func (s *Server) AllowHosts(hosts []string) *Server {
	s.allowed, s.origins = map[string]bool{}, map[string]bool{}
	for _, h := range hosts {
		name := hostOnly(h)
		if name == "" {
			continue
		}
		s.allowed[name] = true
		if _, port, err := net.SplitHostPort(strings.ToLower(h)); err == nil && port != "" {
			s.origins[net.JoinHostPort(name, port)] = true
		} else {
			s.origins[name] = true
		}
	}
	return s
}

// hostListed reports whether a request's Host names one of AllowHosts, on
// whatever port.
func (s *Server) hostListed(hostport string) bool {
	return s.allowed[hostOnly(hostport)]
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
