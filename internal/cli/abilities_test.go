package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/imyousuf/agentic-test-runner/internal/watcher"
)

func TestApprovalPromptShowsWhatIsRead(t *testing.T) {
	rs, err := watcher.Builtins()
	if err != nil {
		t.Fatal(err)
	}
	var r *watcher.Recipe
	for _, x := range rs {
		if x.Name == "gmail-inbox" {
			r = x
		}
	}
	var b bytes.Buffer
	printForApproval(&b, r, watcher.Unapproved)
	out := b.String()
	for _, want := range []string{
		"Watcher:  gmail-inbox (built-in, not approved)",
		"browser.gmail.new_mail, new mail (Gmail)",
		"hosts:          mail.google.com",
		"paths starting: /mail/",
		`page has:       div[role="main"]`,
		"for each div[role=\"main\"] tr.zA (up to 50):",
		"thread: attribute data-legacy-thread-id of [data-legacy-thread-id]",
		"unread: whether the item matches .zE",
		"snippet: text of .y2 (up to 200 characters)",
		"function detect(prev, snapshot)",
		"Digest: " + r.Digest(),
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}
