package cli

import "testing"

func TestSummarizeMapShowsAConsoleMessagesText(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   map[string]interface{}
		want string
	}{
		{"uncaught exception", map[string]interface{}{
			"level": "error", "text": "Uncaught RangeError: boom\n    at http://x.test/:4:26",
			"url": "http://x.test/", "line": float64(4),
		}, "[error] Uncaught RangeError: boom (http://x.test/:4)"},
		{"console call", map[string]interface{}{"level": "log", "text": "hello "}, "[log] hello"},
		{"network request", map[string]interface{}{"url": "http://x.test/a.js", "method": "GET"}, "http://x.test/a.js"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := summarizeMap(tc.in); got != tc.want {
				t.Errorf("summarizeMap = %q, want %q", got, tc.want)
			}
		})
	}
}
