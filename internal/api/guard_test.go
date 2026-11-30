package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Each case is a request as something would send it to a daemon on
// 127.0.0.1:9333, and whether the daemon should act on it.
func TestTheGuardRefusesWhatAPageOnAnotherSiteCanSend(t *testing.T) {
	const json = "application/json"
	tests := []struct {
		name    string
		bind    string
		method  string
		host    string
		headers map[string]string
		want    int
	}{
		// What the CLI, the MCP server and curl send: no Origin, no
		// Sec-Fetch-Site.
		{name: "CLI POST", method: "POST", host: "localhost:9333",
			headers: map[string]string{"Content-Type": json}, want: http.StatusOK},
		{name: "CLI GET", method: "GET", host: "localhost:9333", want: http.StatusOK},
		{name: "by address", method: "POST", host: "127.0.0.1:9333",
			headers: map[string]string{"Content-Type": json}, want: http.StatusOK},
		{name: "by IPv6 address", method: "GET", host: "[::1]:9333", want: http.StatusOK},
		{name: "a localhost subdomain", method: "GET", host: "atr.localhost:9333", want: http.StatusOK},
		{name: "JSON with a charset", method: "POST", host: "localhost:9333",
			headers: map[string]string{"Content-Type": "application/json; charset=utf-8"}, want: http.StatusOK},
		{name: "typed into the address bar", method: "GET", host: "localhost:9333",
			headers: map[string]string{"Sec-Fetch-Site": "none"}, want: http.StatusOK},

		// DNS rebinding: a site's own name pointed at 127.0.0.1.
		{name: "a foreign Host", method: "GET", host: "evil.example:9333", want: http.StatusForbidden},
		{name: "a foreign Host posting JSON", method: "POST", host: "evil.example:9333",
			headers: map[string]string{"Content-Type": json}, want: http.StatusForbidden},
		{name: "the name it was bound to", bind: "atr-box.lan", method: "GET", host: "atr-box.lan:9333", want: http.StatusOK},
		{name: "another name than the one bound", bind: "atr-box.lan", method: "GET", host: "evil.example:9333", want: http.StatusForbidden},

		// A page on another site, in the user's own browser.
		{name: "cross-site", method: "POST", host: "localhost:9333",
			headers: map[string]string{"Content-Type": json, "Sec-Fetch-Site": "cross-site"}, want: http.StatusForbidden},
		{name: "cross-site text/plain, as a no-cors fetch sends it", method: "POST", host: "127.0.0.1:9333",
			headers: map[string]string{"Content-Type": "text/plain", "Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"},
			want:    http.StatusForbidden},
		{name: "another port on this host", method: "POST", host: "localhost:9333",
			headers: map[string]string{"Content-Type": json, "Sec-Fetch-Site": "same-site"}, want: http.StatusForbidden},
		{name: "a cross-site GET", method: "GET", host: "localhost:9333",
			headers: map[string]string{"Sec-Fetch-Site": "cross-site"}, want: http.StatusForbidden},
		{name: "an older browser's Origin", method: "POST", host: "localhost:9333",
			headers: map[string]string{"Content-Type": json, "Origin": "https://evil.example"}, want: http.StatusForbidden},
		{name: "a null Origin", method: "POST", host: "localhost:9333",
			headers: map[string]string{"Content-Type": json, "Origin": "null"}, want: http.StatusForbidden},
		{name: "an Origin that is the daemon", method: "POST", host: "localhost:9333",
			headers: map[string]string{"Content-Type": json, "Origin": "http://localhost:9333"}, want: http.StatusOK},

		// A body a page can send without a preflight.
		{name: "a text/plain POST", method: "POST", host: "localhost:9333",
			headers: map[string]string{"Content-Type": "text/plain"}, want: http.StatusUnsupportedMediaType},
		{name: "a form POST", method: "POST", host: "localhost:9333",
			headers: map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, want: http.StatusUnsupportedMediaType},
		{name: "a POST with no Content-Type", method: "POST", host: "localhost:9333", want: http.StatusUnsupportedMediaType},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reached := false
			h := guard(tt.bind, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				reached = true
			}))
			r := httptest.NewRequest(tt.method, "http://"+tt.host+"/api/v1/eval", strings.NewReader(`{"script":"6*7"}`))
			r.Host = tt.host
			for k, v := range tt.headers {
				r.Header.Set(k, v)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tt.want {
				t.Errorf("status %d, want %d (%s)", w.Code, tt.want, strings.TrimSpace(w.Body.String()))
			}
			if reached != (tt.want == http.StatusOK) {
				t.Errorf("handler reached = %v, want %v", reached, tt.want == http.StatusOK)
			}
		})
	}
}
