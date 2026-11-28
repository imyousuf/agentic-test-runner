package remote

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A home directory containing XML metacharacters must not produce a plist that
// launchctl cannot parse.
func TestXMLEscapeProtectsThePlist(t *testing.T) {
	got := xmlEscape(`/Users/a&b/<tools>/atr`)
	for _, bad := range []string{"&b", "<tools>"} {
		if strings.Contains(got, bad) {
			t.Fatalf("xmlEscape left %q unescaped: %s", bad, got)
		}
	}
	if !strings.Contains(got, "&amp;") || !strings.Contains(got, "&lt;") {
		t.Fatalf("xmlEscape produced %s", got)
	}
}

// The service used to carry a token, in an EnvironmentFile on Linux and in the
// plist on macOS. Nothing authenticates any more, so neither should mention
// one -- a stale ATR_REMOTE_TOKEN in a unit file would be a credential that
// looks live and is not.
func TestTheServiceCarriesNoToken(t *testing.T) {
	path := writeTestUnit(t, "/usr/local/bin/atr", "127.0.0.1")
	unit, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("no unit written: %v", err)
	}
	for _, bad := range []string{"TOKEN", "EnvironmentFile"} {
		if strings.Contains(string(unit), bad) {
			t.Errorf("the unit still mentions %q:\n%s", bad, unit)
		}
	}
}

// writeTestUnit writes a unit as setup would, with no service manager to tell:
// a test must not reload, or enable anything in, the session it runs in.
func writeTestUnit(t *testing.T, binary, bind string) string {
	t.Helper()
	old := systemctl
	systemctl = "atr-test-no-systemctl"
	t.Cleanup(func() { systemctl = old })

	path := filepath.Join(t.TempDir(), serviceName+".service")
	if err := setupSystemd(path, binary,
		SetupOptions{Port: 7788, Bind: bind, FPS: 20}, &SetupResult{}); err != nil {
		t.Fatal(err)
	}
	return path
}

// systemd reads % as a specifier and splits ExecStart on spaces, so a binary
// under a path with either has to be quoted and escaped to run at all.
func TestTheUnitQuotesTheBinaryPath(t *testing.T) {
	path := writeTestUnit(t, "/home/a b/50%/$HOME/atr", "127.0.0.1")
	unit, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := `ExecStart="/home/a b/50%%/$$HOME/atr" remote --port 7788 --bind "127.0.0.1" --fps 20`; !strings.Contains(string(unit), want) {
		t.Errorf("the unit does not carry %s:\n%s", want, unit)
	}
	if got := InstalledURL(path); got != "http://127.0.0.1:7788/" {
		t.Errorf("InstalledURL = %q", got)
	}
}

func TestTheUnitCarriesTheAllowedHosts(t *testing.T) {
	old := systemctl
	systemctl = "atr-test-no-systemctl"
	t.Cleanup(func() { systemctl = old })
	path := filepath.Join(t.TempDir(), serviceName+".service")
	if err := setupSystemd(path, "/usr/local/bin/atr", SetupOptions{
		Port: 7788, Bind: "127.0.0.1", FPS: 20, AllowHosts: []string{"live.example.com", "box.local"},
	}, &SetupResult{}); err != nil {
		t.Fatal(err)
	}
	unit, _ := os.ReadFile(path)
	if !strings.Contains(string(unit), `--fps 20 --allow-host "live.example.com" --allow-host "box.local"`) {
		t.Errorf("the unit does not pass the allowed hosts on:\n%s", unit)
	}
}
