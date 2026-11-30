package browser

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/proto"
	"github.com/ysmood/gson"
)

func TestAnUncaughtExceptionReachesTheConsole(t *testing.T) {
	ctx := context.Background()
	page := `<!doctype html><html><body><p>throws</p>
<script>
throw new TypeError('thrown by the page');
</script></body></html>`
	url := serveHTML(t, page)
	if err := testBrowser.Navigate(ctx, url); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		for _, m := range testBrowser.GetConsoleMessages(0) {
			if !strings.Contains(m.Text, "thrown by the page") {
				continue
			}
			if m.Level != "error" || !strings.HasPrefix(m.Text, "Uncaught TypeError: thrown by the page") {
				t.Errorf("exception reported as %+v", m)
			}
			if m.URL == "" || m.Line != 3 {
				t.Errorf("exception should name where it was thrown (line 3 of the page): %+v", m)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no console message for the uncaught exception; console: %+v", testBrowser.GetConsoleMessages(0))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestExceptionMessage(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   *proto.RuntimeExceptionDetails
		want ConsoleMessage
	}{
		{"no details", nil, ConsoleMessage{Level: "error", Text: "Uncaught exception"}},
		{"error object", &proto.RuntimeExceptionDetails{
			Text: "Uncaught", URL: "https://example.test/app.js", LineNumber: 41,
			Exception: &proto.RuntimeRemoteObject{Description: "TypeError: x is not a function\n    at f (app.js:42:3)"},
		}, ConsoleMessage{Level: "error", Text: "Uncaught TypeError: x is not a function\n    at f (app.js:42:3)", URL: "https://example.test/app.js", Line: 42}},
		{"thrown string", &proto.RuntimeExceptionDetails{
			Text: "Uncaught", Exception: &proto.RuntimeRemoteObject{Value: gson.New("plain string")},
		}, ConsoleMessage{Level: "error", Text: "Uncaught plain string"}},
		{"text only", &proto.RuntimeExceptionDetails{Text: "Uncaught SyntaxError: Unexpected token"},
			ConsoleMessage{Level: "error", Text: "Uncaught SyntaxError: Unexpected token"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := exceptionMessage(tc.in)
			got.Timestamp = time.Time{}
			if got != tc.want {
				t.Errorf("got %+v\nwant %+v", got, tc.want)
			}
		})
	}
}
