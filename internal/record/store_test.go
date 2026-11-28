package record

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestValidIDRejectsAnythingThatCouldEscapeTheDirectory(t *testing.T) {
	good := []string{
		"20260831-142530",
		"20260831-142530-login-flow",
		"20260831-142530-a",
	}
	for _, id := range good {
		if !ValidID(id) {
			t.Errorf("ValidID(%q) = false, want true", id)
		}
	}

	bad := []string{
		"", ".", "..", "../etc/passwd", "/etc/passwd",
		"20260831-142530/../..",
		"20260831-142530-../x",
		"20260831-142530-UPPER",
		"20260831-142530-with_underscore",
		"2026831-142530",
		"20260831-1425300",
		"20260831-142530-" + string(make([]byte, 41)),
		"20260831-142530-a\nb",
	}
	for _, id := range bad {
		if ValidID(id) {
			t.Errorf("ValidID(%q) = true, want false", id)
		}
	}
}

func TestValidFrameName(t *testing.T) {
	if !ValidFrameName("000001.jpg") {
		t.Error("000001.jpg should be valid")
	}
	for _, name := range []string{"1.jpg", "000001.png", "../000001.jpg", "000001.jpg.exe", ""} {
		if ValidFrameName(name) {
			t.Errorf("ValidFrameName(%q) = true, want false", name)
		}
	}
}

func TestSlug(t *testing.T) {
	cases := map[string]string{
		"Login flow":       "login-flow",
		"  Check  out!!  ": "check-out",
		"":                 "",
		"???":              "",
		"Ünïcödé test":     "n-c-d-test",
	}
	for in, want := range cases {
		if got := Slug(in); got != want {
			t.Errorf("Slug(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNewIDStaysValid(t *testing.T) {
	now := time.Date(2026, 8, 31, 14, 25, 30, 0, time.UTC)
	if got := NewID(now, ""); got != "20260831-142530" {
		t.Errorf("NewID = %q", got)
	}
	id := NewID(now, "A very long title that goes on and on and on and will be cut short")
	if !ValidID(id) {
		t.Errorf("NewID produced an id that fails ValidID: %q", id)
	}
}

func newTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestStoreSaveLoadRenameDelete(t *testing.T) {
	s := newTestStore(t)
	id := "20260831-142530-demo"
	if _, err := s.Create(id); err != nil {
		t.Fatal(err)
	}

	m := &Manifest{Version: Version, ID: id, Title: "Demo", DurationMs: 1200,
		Frames: []FrameRecord{{Seq: 1, File: "000001.jpg", AtMs: 0}}}
	if err := s.Save(m); err != nil {
		t.Fatal(err)
	}

	got, err := s.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Title != "Demo" || len(got.Frames) != 1 {
		t.Fatalf("round trip lost data: %+v", got)
	}

	if err := s.Rename(id, "Renamed"); err != nil {
		t.Fatal(err)
	}
	if got, _ = s.Load(id); got.Title != "Renamed" {
		t.Errorf("title = %q, want Renamed", got.Title)
	}

	if err := s.Delete(id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Load(id); err == nil {
		t.Error("Load succeeded after Delete")
	}
}

func TestStoreRejectsABadID(t *testing.T) {
	s := newTestStore(t)
	for _, id := range []string{"../escape", "nope"} {
		if _, err := s.Dir(id); err == nil {
			t.Errorf("Dir(%q) returned no error", id)
		}
		if err := s.Delete(id); err == nil {
			t.Errorf("Delete(%q) returned no error", id)
		}
	}
}

func TestListSkipsForeignDirectoriesAndSortsNewestFirst(t *testing.T) {
	s := newTestStore(t)
	for _, id := range []string{"20260101-000000", "20260831-142530-b"} {
		if _, err := s.Create(id); err != nil {
			t.Fatal(err)
		}
		if err := s.Save(&Manifest{Version: Version, ID: id}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(s.Root(), "not-a-recording"), 0o755); err != nil {
		t.Fatal(err)
	}

	list, err := s.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("got %d recordings, want 2: %+v", len(list), list)
	}
	if list[0].ID != "20260831-142530-b" {
		t.Errorf("newest first failed: %s came first", list[0].ID)
	}
}

func TestListOnAMissingRootIsEmptyNotAnError(t *testing.T) {
	s, err := NewStore(filepath.Join(t.TempDir(), "never-created"))
	if err != nil {
		t.Fatal(err)
	}
	list, err := s.List()
	if err != nil {
		t.Fatalf("List returned %v", err)
	}
	if len(list) != 0 {
		t.Errorf("got %d, want 0", len(list))
	}
}

func TestRepairRebuildsTheManifestAndDropsAFrameThatIsNotOnDisk(t *testing.T) {
	s := newTestStore(t)
	id := "20260831-142530"
	dir, err := s.Create(id)
	if err != nil {
		t.Fatal(err)
	}

	w, err := newWriter(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		if _, err := w.write(i, int64(i-1)*100, []byte("x"), 320, 240, "", 0); err != nil {
			t.Fatal(err)
		}
	}
	// A fourth line reached the journal, but the process died before the file
	// did. That is the exact case repair has to survive.
	if _, err := w.write(4, 300, []byte("y"), 320, 240, "", 0); err != nil {
		t.Fatal(err)
	}
	if err := w.close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, framesDir, "000004.jpg")); err != nil {
		t.Fatal(err)
	}

	m, err := s.Repair(id)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Frames) != 3 {
		t.Fatalf("recovered %d frames, want 3", len(m.Frames))
	}
	if m.DurationMs != 200 {
		t.Errorf("durationMs = %d, want 200", m.DurationMs)
	}
	if _, err := s.Load(id); err != nil {
		t.Errorf("repair did not write a manifest: %v", err)
	}
}

func TestListMarksARecordingWithNoManifestAsPartial(t *testing.T) {
	s := newTestStore(t)
	id := "20260831-142530"
	dir, err := s.Create(id)
	if err != nil {
		t.Fatal(err)
	}
	w, err := newWriter(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.write(1, 0, []byte("x"), 10, 10, "", 0); err != nil {
		t.Fatal(err)
	}
	if err := w.close(); err != nil {
		t.Fatal(err)
	}

	list, err := s.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || !list[0].Partial {
		t.Fatalf("want one partial recording, got %+v", list)
	}
	if list[0].Frames != 1 {
		t.Errorf("frames = %d, want 1", list[0].Frames)
	}
}

// Two recordings with one title in one second -- a script that starts and
// stops in a loop -- used to share a directory, and the second wrote over the
// first.
func TestTwoRecordingsInOneSecondGetTwoDirectories(t *testing.T) {
	s := newTestStore(t)
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.Local)
	seen := map[string]bool{}
	for i := 0; i < 3; i++ {
		id, dir, err := s.CreateNew(now, "Same title")
		if err != nil {
			t.Fatal(err)
		}
		if seen[id] {
			t.Fatalf("%s handed out twice", id)
		}
		seen[id] = true
		if !ValidID(id) {
			t.Errorf("%q is not a valid id", id)
		}
		if _, err := os.Stat(filepath.Join(dir, framesDir)); err != nil {
			t.Error(err)
		}
	}
	// A title as long as an id allows still leaves room for the suffix.
	long := strings.Repeat("x", 80)
	a, _, err := s.CreateNew(now, long)
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := s.CreateNew(now, long)
	if err != nil {
		t.Fatalf("the second long title: %v", err)
	}
	if a == b || !ValidID(b) {
		t.Errorf("long titles gave %q and %q", a, b)
	}
}

// The directory is the recording. A manifest that names another one -- an
// archive's, or a directory renamed by hand -- is read as this one's, so it
// lists under its own directory and a rename of it never reaches the other.
func TestTheDirectoryDecidesTheID(t *testing.T) {
	s := newTestStore(t)
	for _, id := range []string{"20260101-000000-innocent", "20260101-000000-victim"} {
		if _, err := s.Create(id); err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(Manifest{Version: 2, ID: "20260101-000000-victim", Title: id})
		if err := os.WriteFile(filepath.Join(s.Root(), id, manifestFile), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	m, err := s.Load("20260101-000000-innocent")
	if err != nil {
		t.Fatal(err)
	}
	if m.ID != "20260101-000000-innocent" {
		t.Errorf("loaded as %q", m.ID)
	}
	if err := s.Rename("20260101-000000-innocent", "renamed"); err != nil {
		t.Fatal(err)
	}
	if v, _ := s.Load("20260101-000000-victim"); v == nil || v.Title != "20260101-000000-victim" {
		t.Errorf("the rename reached the other recording: %+v", v)
	}
}

// A manifest that will not load still knows what the journals do not, and a
// repair keeps it.
func TestRepairKeepsWhatAManifestKnew(t *testing.T) {
	s := newTestStore(t)
	id, dir, err := s.CreateNew(time.Now(), "Keep me")
	if err != nil {
		t.Fatal(err)
	}
	w, err := newWriter(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.write(1, 0, []byte("x"), 320, 240, "", 0); err != nil {
		t.Fatal(err)
	}
	if err := w.close(); err != nil {
		t.Fatal(err)
	}
	broken, _ := json.Marshal(Manifest{Version: 2, ID: id, Title: "Keep me",
		Events: []Event{{AtMs: 5, T: "click", Reason: "Pay"}},
		Frames: []FrameRecord{{Seq: 1, File: "../not-a-frame"}}})
	if err := os.WriteFile(filepath.Join(dir, manifestFile), broken, 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := s.Repair(id)
	if err != nil {
		t.Fatal(err)
	}
	if m.Title != "Keep me" || len(m.Events) != 1 || m.Events[0].Reason != "Pay" {
		t.Errorf("the repair lost what the manifest knew: %+v", m)
	}
}

// One line too long to read is skipped, not the end of the read.
func TestAnOverlongJournalLineIsSkipped(t *testing.T) {
	var lines []string
	lines = append(lines, `{"seq":1,"file":"000001.jpg"}`)
	lines = append(lines, `{"seq":2,"file":"`+strings.Repeat("x", maxLine+10)+`"}`)
	lines = append(lines, `{"seq":3,"file":"000003.jpg"}`)
	path := filepath.Join(t.TempDir(), journalFile)
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	frames, err := readJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(frames) != 2 || frames[1].Seq != 3 {
		t.Errorf("read %+v, want frames 1 and 3", frames)
	}
}

// A crash leaves the live marker, which knows the title and the start; a
// repaired recording keeps both.
func TestRepairKeepsTheTitleTheMarkerKnows(t *testing.T) {
	s := newTestStore(t)
	started := time.Now().Add(-time.Minute).Truncate(time.Second)
	id, dir, err := s.CreateNew(started, "Checkout flow")
	if err != nil {
		t.Fatal(err)
	}
	w, err := newWriter(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.write(1, 0, []byte("x"), 320, 240, "", 0); err != nil {
		t.Fatal(err)
	}
	if err := w.close(); err != nil {
		t.Fatal(err)
	}
	writeLive(dir, Live{ID: id, Title: "Checkout flow", StartedAt: started})

	m, err := s.Repair(id)
	if err != nil {
		t.Fatal(err)
	}
	if m.Title != "Checkout flow" {
		t.Errorf("repaired title = %q", m.Title)
	}
	if !m.StartedAt.Equal(started) {
		t.Errorf("repaired start = %v, want %v", m.StartedAt, started)
	}
}
