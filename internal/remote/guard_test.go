package remote

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// serve sends r through the live view and returns the status it answered.
func serve(t *testing.T, s *Server, r *http.Request) int {
	t.Helper()
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, r)
	return rec.Code
}

// A site that points its own name at 127.0.0.1 is same-origin with the live
// view, and reads every answer. What it cannot do is name the server by an
// address or by localhost.
func TestARequestForAnotherHostNameIsRefused(t *testing.T) {
	s := testServer(t, false)

	for _, host := range []string{"evil.example:7788", "evil.example", "127.0.0.1.evil.example:7788", "localhost.evil.example"} {
		for _, path := range []string{"/", "/api/pages", "/ws"} {
			r := httptest.NewRequest(http.MethodGet, path, nil)
			r.Host = host
			if code := serve(t, s, r); code != http.StatusForbidden {
				t.Errorf("GET %s with Host %q = %d, want 403", path, host, code)
			}
		}
	}

	for _, host := range []string{"127.0.0.1:7788", "localhost:7788", "LOCALHOST", "localhost.:7788", "[::1]:7788", "10.0.0.5:7788", "viewer.localhost:7788", ""} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Host = host
		if code := serve(t, s, r); code != http.StatusOK {
			t.Errorf("GET / with Host %q = %d, want 200", host, code)
		}
	}
}

// A page on another site can send the browser at 127.0.0.1 even though it is
// not shown the answer. That is enough to drive it, so it is refused, whether
// the browser marks it with Sec-Fetch-Site or only with Origin.
func TestARequestFromAnotherSiteIsRefused(t *testing.T) {
	s := testServer(t, false)

	cases := map[string]map[string]string{
		"marked cross-site":           {"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "no-cors"},
		"from another origin":         {"Origin": "https://evil.example"},
		"from a sandboxed frame":      {"Origin": "null"},
		"from another port":           {"Sec-Fetch-Site": "same-site", "Origin": "http://127.0.0.1:5173"},
		"older, from another port":    {"Origin": "http://localhost:3000"},
		"cross-site, claiming origin": {"Sec-Fetch-Site": "cross-site", "Origin": "http://127.0.0.1:7788"},
	}
	for name, headers := range cases {
		for _, path := range []string{"/api/navigate?url=https://example.com", "/api/select?id=x"} {
			r := localRequest(http.MethodPost, path, nil)
			for k, v := range headers {
				r.Header.Set(k, v)
			}
			if code := serve(t, s, r); code != http.StatusForbidden {
				t.Errorf("%s: POST %s = %d, want 403", name, path, code)
			}
		}
		r := localRequest(http.MethodGet, "/api/pages", nil)
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		if code := serve(t, s, r); code != http.StatusForbidden {
			t.Errorf("%s: GET /api/pages = %d, want 403", name, code)
		}
	}
}

// The live view's own page has to get through the same check, or the test
// above is passing on a server that refuses everything.
func TestTheLiveViewsOwnPageIsServed(t *testing.T) {
	s := testServer(t, false)

	for name, headers := range map[string]map[string]string{
		"a fetch from the page":    {"Sec-Fetch-Site": "same-origin"},
		"a POST from the page":     {"Sec-Fetch-Site": "same-origin", "Origin": "http://127.0.0.1:7788"},
		"an older browser's POST":  {"Origin": "http://127.0.0.1:7788"},
		"a client that is no page": {},
		"typed in the address bar": {"Sec-Fetch-Site": "none", "Sec-Fetch-Mode": "navigate"},
	} {
		r := localRequest(http.MethodPost, "/api/navigate?url=https://example.com", nil)
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		// No browser is attached, so the streamer refuses with its own error.
		if code := serve(t, s, r); code == http.StatusForbidden {
			t.Errorf("%s: POST /api/navigate was refused (403)", name)
		}
	}
}

// Following a link to the live view is a navigation from another site, and
// has to open it. Framing it from one does not.
func TestALinkOpensTheLiveViewButAFrameDoesNot(t *testing.T) {
	s := testServer(t, false)

	link := localRequest(http.MethodGet, "/", nil)
	link.Header.Set("Sec-Fetch-Site", "cross-site")
	link.Header.Set("Sec-Fetch-Mode", "navigate")
	link.Header.Set("Sec-Fetch-Dest", "document")
	if code := serve(t, s, link); code != http.StatusOK {
		t.Errorf("following a link to / = %d, want 200", code)
	}

	frame := localRequest(http.MethodGet, "/", nil)
	frame.Header.Set("Sec-Fetch-Site", "cross-site")
	frame.Header.Set("Sec-Fetch-Mode", "navigate")
	frame.Header.Set("Sec-Fetch-Dest", "iframe")
	if code := serve(t, s, frame); code != http.StatusForbidden {
		t.Errorf("framing / from another site = %d, want 403", code)
	}

	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, localRequest(http.MethodGet, "/", nil))
	if got := rec.Header().Get("Content-Security-Policy"); got != "frame-ancestors 'self'" {
		t.Errorf("Content-Security-Policy = %q, want frame-ancestors 'self'", got)
	}

	api := localRequest(http.MethodGet, "/api/pages", nil)
	api.Header.Set("Sec-Fetch-Site", "cross-site")
	api.Header.Set("Sec-Fetch-Mode", "navigate")
	api.Header.Set("Sec-Fetch-Dest", "document")
	if code := serve(t, s, api); code != http.StatusForbidden {
		t.Errorf("navigating to /api/pages from another site = %d, want 403", code)
	}
}

// An <img> on another site sends a GET, and an older browser marks it with
// neither Origin nor Sec-Fetch-Site. So what changes the browser takes a POST.
func TestTheTabRoutesTakeOnlyAPOST(t *testing.T) {
	s := testServer(t, false)
	for _, path := range []string{"/api/navigate?url=https://example.com", "/api/select?id=x"} {
		if code := serve(t, s, localRequest(http.MethodGet, path, nil)); code != http.StatusMethodNotAllowed {
			t.Errorf("GET %s = %d, want 405", path, code)
		}
	}
}

// Behind a proxy the page is at the proxy's name. Caddy and Traefik pass that
// name on as the Host; nginx by default sends the upstream's address and
// leaves the Origin the public one. Both work once the name is allowed, and
// nothing else does.
func TestAnAllowedHostIsTheLiveViewsOwn(t *testing.T) {
	s := testServer(t, false).AllowHosts([]string{"Live.Example.com"})

	passed := localRequest(http.MethodGet, "/", nil)
	passed.Host = "live.example.com"
	if code := serve(t, s, passed); code != http.StatusOK {
		t.Errorf("GET / with the allowed Host = %d, want 200", code)
	}

	nginx := localRequest(http.MethodGet, "/ws", nil)
	nginx.Header.Set("Origin", "https://live.example.com")
	if !s.checkOrigin(nginx) {
		t.Error("the socket refused the proxy's page behind a Host-rewriting proxy")
	}

	other := localRequest(http.MethodGet, "/", nil)
	other.Host = "evil.example"
	if code := serve(t, s, other); code != http.StatusForbidden {
		t.Errorf("GET / with an unlisted Host = %d, want 403", code)
	}
	foreign := localRequest(http.MethodPost, "/api/navigate?url=https://example.com", nil)
	foreign.Header.Set("Origin", "https://evil.example")
	if code := serve(t, s, foreign); code != http.StatusForbidden {
		t.Errorf("POST from an unlisted origin = %d, want 403", code)
	}
}

// A port is part of an origin: another port on the proxy's host is another
// application. A name listed with a port matches only that port.
func TestAListedNameMatchesTheOriginsPort(t *testing.T) {
	s := testServer(t, false).AllowHosts([]string{"live.example.com", "app.example.com:8443"})
	for origin, want := range map[string]bool{
		"https://live.example.com":     true,
		"http://live.example.com:3000": false,
		"https://app.example.com:8443": true,
		"https://app.example.com":      false,
		"https://other.example.com":    false,
		"https://x.live.example.com":   false,
	} {
		r := localRequest(http.MethodGet, "/ws", nil)
		r.Header.Set("Origin", origin)
		if got := s.checkOrigin(r); got != want {
			t.Errorf("Origin %s: allowed = %v, want %v", origin, got, want)
		}
	}
	// The name answers on any port, as a Host.
	r := localRequest(http.MethodGet, "/", nil)
	r.Host = "app.example.com"
	if code := serve(t, s, r); code != http.StatusOK {
		t.Errorf("GET / with Host app.example.com = %d, want 200", code)
	}
}
