package cli

import (
	"bytes"
	"image"
	"image/jpeg"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/imyousuf/agentic-test-runner/internal/record"
)

// The bug this replaced: "record" ran the recorder and ignored its arguments,
// so "atr record stop" started a recording instead of stopping one. Every typo
// did the same. The parent must refuse anything it does not know.
func TestRecordRefusesAnUnknownSubcommand(t *testing.T) {
	for _, arg := range []string{"stop-it", "bogus", "strt"} {
		cmd := newRecordCmd()
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{arg})
		if err := cmd.Execute(); err == nil {
			t.Errorf("%q was accepted, and the recorder may have started", arg)
		}
	}
}

// Bare "atr record" records nothing now. It has to say so rather than exit 0
// and leave a script believing it started something.
func TestBareRecordFailsAndPointsAtStart(t *testing.T) {
	cmd := newRecordCmd()
	out := &bytes.Buffer{}
	cmd.SetOut(out)
	cmd.SetErr(out)
	cmd.SetArgs(nil)

	err := cmd.Execute()
	if err == nil {
		t.Fatal("bare \"record\" succeeded, so a script cannot tell it did nothing")
	}
	if !strings.Contains(err.Error(), "atr record start") {
		t.Errorf("the error does not name the command to use: %v", err)
	}
}

func TestRecordHasTheControlSubcommands(t *testing.T) {
	want := map[string]bool{
		"start": false, "stop": false, "status": false,
		"list": false, "encode": false, "repair": false, "rm": false, "doctor": false,
	}
	for _, sub := range newRecordCmd().Commands() {
		want[sub.Name()] = true
	}
	for name, found := range want {
		if !found {
			t.Errorf("atr record has no %q subcommand", name)
		}
	}
}

// start takes every flag the old top-level command took, or a script that
// upgrades breaks on a flag that quietly disappeared.
func TestStartKeptEveryRecordingFlag(t *testing.T) {
	start := newRecordStartCmd()
	for _, name := range []string{
		"output", "title", "attach", "quality", "max-width", "fps",
		"max-duration", "max-size", "keep-last", "max-log-size", "redact-query",
		"heartbeat", "policy", "encode", "change-threshold", "keep-every", "keep-all",
	} {
		if start.Flags().Lookup(name) == nil {
			t.Errorf("atr record start lost --%s", name)
		}
	}
	if start.Flags().Lookup("foreground") == nil {
		t.Error("atr record start has no --foreground")
	}
}

func TestStopAndStatusRefuseStrayArguments(t *testing.T) {
	stop := newRecordStopCmd()
	stop.SetOut(&bytes.Buffer{})
	stop.SetErr(&bytes.Buffer{})
	stop.SetArgs([]string{"one", "two"})
	if err := stop.Execute(); err == nil {
		t.Error("stop took two ids")
	}

	status := newRecordStatusCmd()
	status.SetOut(&bytes.Buffer{})
	status.SetErr(&bytes.Buffer{})
	status.SetArgs([]string{"extra"})
	if err := status.Execute(); err == nil {
		t.Error("status took an argument")
	}
}

// Nothing running is not the same as a broken directory, and each has to say
// which it is.
func TestStopSaysWhenNothingIsRecording(t *testing.T) {
	dir := t.TempDir()
	cmd := newRecordStopCmd()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"--output", dir})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("stopping nothing succeeded")
	}
	if !strings.Contains(err.Error(), "nothing is recording") {
		t.Errorf("unclear message: %v", err)
	}
}

func TestStopNamesAnIDThatIsNotRunning(t *testing.T) {
	dir := t.TempDir()
	// A directory that looks like a recording but has no live marker.
	if err := os.MkdirAll(dir+"/20260101-000000-old", 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := newRecordStopCmd()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"--output", dir, "20260101-000000-old"})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("stopping a recording that is not running succeeded")
	}
	if !strings.Contains(err.Error(), "nothing is recording") {
		t.Errorf("unclear message: %v", err)
	}
}

func TestChildReasonDropsTheDuplicatedPrefix(t *testing.T) {
	cases := map[string]string{
		"Error: no browser found\n":            "no browser found",
		"ATR recording\nError: disk is full\n": "disk is full",
		"  Error: trailing space  ":            "trailing space",
		"":                                     "",
		"   \n  ":                              "",
		"plain failure":                        "plain failure",
	}
	for in, want := range cases {
		if got := childReason([]byte(in)); got != want {
			t.Errorf("childReason(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDetachAttrIsSet(t *testing.T) {
	if detachAttr() == nil {
		t.Fatal("the recorder would stay in the caller's process group")
	}
}

// The recorder is this same binary re-run with --foreground appended. If the
// flag were ever dropped the child would spawn a child of its own, forever.
func TestStartAcceptsForegroundTwice(t *testing.T) {
	cmd := newRecordStartCmd()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"--foreground", "--foreground"})
	// It fails on the browser, not on the flags, which is all this checks.
	if err := cmd.Flags().Parse([]string{"--foreground", "--foreground"}); err != nil {
		t.Fatalf("repeating --foreground is a parse error: %v", err)
	}
	if fg, _ := cmd.Flags().GetBool("foreground"); !fg {
		t.Error("--foreground did not survive being passed twice")
	}
}

// A smoke test over the built binary, so the wiring is checked the way a caller
// meets it. It needs no browser: every case here fails before attaching.
func TestBinaryRejectsTheOldFootguns(t *testing.T) {
	exe := buildATR(t)
	for _, args := range [][]string{
		{"record", "stop-recording"},
		{"record", "begin"},
		{"record"},
	} {
		run := exec.Command(exe, args...)
		run.Env = isolatedHome(t)
		out, err := run.CombinedOutput()
		if err == nil {
			t.Errorf("atr %s exited 0:\n%s", strings.Join(args, " "), out)
		}
		if strings.Contains(string(out), "ATR recording") {
			t.Errorf("atr %s started a recording:\n%s", strings.Join(args, " "), out)
		}
	}
}

// isolatedHome is the environment with HOME pointed at an empty directory. The
// binary checks for an update before every command, which with the developer's
// own HOME means a network call, a write to their ~/.atr, and possibly the
// binary under test replacing itself with a release.
func isolatedHome(t *testing.T) []string {
	t.Helper()
	home := t.TempDir()
	return append(os.Environ(), "HOME="+home, "USERPROFILE="+home)
}

func buildATR(t *testing.T) string {
	t.Helper()
	exe := t.TempDir() + "/atr"
	build := exec.Command("go", "build", "-o", exe, "../../cmd/atr")
	if out, err := build.CombinedOutput(); err != nil {
		t.Skipf("cannot build atr here: %v\n%s", err, out)
	}
	return exe
}

// Stop asks, and never signals the process in the marker. That process may be
// "atr remote" or "atr run", and here it is this test: a signal would end it.
func TestStopAsksTheOwnerInsteadOfSignallingIt(t *testing.T) {
	store, err := record.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := record.Start(store, record.StartOptions{Title: "Owned elsewhere", Source: "live-view"})
	if err != nil {
		t.Fatal(err)
	}
	r.Write(record.Image{JPEG: blankJPEG(t)})
	running, err := store.Running()
	if err != nil || len(running) != 1 {
		t.Fatalf("Running() = %v, %v; want the one recording", running, err)
	}
	if running[0].PID != os.Getpid() {
		t.Fatalf("the marker names pid %d, not this test", running[0].PID)
	}

	// The owner, as Session.Publish does it.
	owner := make(chan error, 1)
	go func() {
		for !r.StopRequested() {
			time.Sleep(20 * time.Millisecond)
		}
		_, err := r.Stop()
		owner <- err
	}()

	if err := stopOne(store, running[0], 10*time.Second); err != nil {
		t.Fatalf("stopOne: %v", err)
	}
	if err := <-owner; err != nil {
		t.Fatal(err)
	}
}

func blankJPEG(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, image.NewGray(image.Rect(0, 0, 16, 16)), nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// Two "atr record start" calls race, and each prints the id of its own child.
func TestStartMatchesItsChildByPID(t *testing.T) {
	store, err := record.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r, err := record.Start(store, record.StartOptions{Title: "Mine", Source: "cli"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = r.Stop() }()

	if l, ok := startedBy(store, os.Getpid()); !ok || l.ID != r.ID() {
		t.Errorf("startedBy(this pid) = %+v, %v; want %s", l, ok, r.ID())
	}
	if l, ok := startedBy(store, os.Getpid()+1); ok {
		t.Errorf("startedBy(another pid) = %+v; want nothing", l)
	}
}
