package record

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// idPattern is the only shape an id may take: a timestamp, and an optional
// slug taken from the title.
//
// The server turns an id straight into a path, so this is a security boundary
// and not a cosmetic rule. The pattern admits no dot and no separator, so
// "..", "../etc/passwd" and an absolute path all fail before any file is
// opened.
var idPattern = regexp.MustCompile(`^\d{8}-\d{6}(-[a-z0-9-]{1,40})?$`)

// framePattern is the only shape a frame file name may take.
//
// Six digits or more: the writer pads to six, and a long recording numbers
// past 999999. A name that stopped matching there would stop being served,
// exported or deleted, and the size limits would stop bounding the disk.
var framePattern = regexp.MustCompile(`^\d{6,9}\.jpg$`)

// ValidID reports whether an id is safe to join to the recordings root.
func ValidID(id string) bool { return idPattern.MatchString(id) }

// ValidFrameName reports whether a frame file name is safe to serve.
func ValidFrameName(name string) bool { return framePattern.MatchString(name) }

const (
	manifestFile = "manifest.json"
	journalFile  = "frames.jsonl"
	mp4File      = "recording.mp4"
	framesDir    = "frames"
)

// DefaultRoot is where recordings live when no other directory is given.
func DefaultRoot() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to find the home directory: %w", err)
	}
	return filepath.Join(home, ".atr", "recordings"), nil
}

// Store reads and writes the recordings under one root directory.
type Store struct {
	root string
}

// NewStore opens the store at root. An empty root means the default.
func NewStore(root string) (*Store, error) {
	if root == "" {
		var err error
		if root, err = DefaultRoot(); err != nil {
			return nil, err
		}
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve %s: %w", root, err)
	}
	return &Store{root: abs}, nil
}

// Root is the directory that holds every recording.
func (s *Store) Root() string { return s.root }

// Dir is the directory of one recording.
func (s *Store) Dir(id string) (string, error) {
	if !ValidID(id) {
		return "", fmt.Errorf("%q is not a recording id", id)
	}
	return filepath.Join(s.root, id), nil
}

// NewID builds an id from the clock and an optional title.
func NewID(now time.Time, title string) string {
	id := now.Format("20060102-150405")
	if slug := Slug(title); slug != "" {
		id += "-" + slug
	}
	return id
}

// Slug reduces a title to the characters an id allows. It returns an empty
// string when nothing usable survives.
func Slug(title string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(title) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		default:
			if !dash && b.Len() > 0 {
				b.WriteByte('-')
				dash = true
			}
		}
		if b.Len() >= 40 {
			break
		}
	}
	return strings.Trim(b.String(), "-")
}

// CreateNew makes the directory of a recording that starts now and returns its
// id and path.
//
// The id is the second it started and the title, so two recordings with one
// title in one second -- a script that starts and stops in a loop, or two
// browsers recorded at once -- would get the same one. The directory is made
// with Mkdir, which fails when it exists, and a later one takes a suffix: the
// second would otherwise write over the first's frames and journals.
func (s *Store) CreateNew(now time.Time, title string) (string, string, error) {
	if err := os.MkdirAll(s.root, 0o755); err != nil {
		return "", "", fmt.Errorf("failed to create %s: %w", s.root, err)
	}
	stamp, slug := now.Format("20060102-150405"), Slug(title)
	for n := 1; n <= 100; n++ {
		id := stamp
		suffix := ""
		if n > 1 {
			suffix = fmt.Sprintf("-%d", n)
		}
		if s := strings.Trim(truncate(slug, 40-len(suffix)), "-"); s != "" {
			id += "-" + s
		}
		if suffix != "" {
			id += suffix
		}
		if !ValidID(id) {
			return "", "", fmt.Errorf("%q is not a recording id", id)
		}
		dir := filepath.Join(s.root, id)
		err := os.Mkdir(dir, 0o755)
		if os.IsExist(err) {
			continue
		}
		if err != nil {
			return "", "", fmt.Errorf("failed to create %s: %w", dir, err)
		}
		if err := os.Mkdir(filepath.Join(dir, framesDir), 0o755); err != nil {
			return "", "", fmt.Errorf("failed to create %s: %w", dir, err)
		}
		return id, dir, nil
	}
	return "", "", fmt.Errorf("a hundred recordings called %q started in the same second", title)
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// Create makes the directory for a recording with this id, reusing it if it
// exists, and returns its path. A new recording takes CreateNew instead.
func (s *Store) Create(id string) (string, error) {
	dir, err := s.Dir(id)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Join(dir, framesDir), 0o755); err != nil {
		return "", fmt.Errorf("failed to create %s: %w", dir, err)
	}
	return dir, nil
}

// List returns every recording, newest first.
//
// A directory with no manifest is still listed, marked partial, and described
// from its journal. A recording that was interrupted is the one a person most
// wants to find, so hiding it would be the wrong answer.
func (s *Store) List() ([]Summary, error) {
	entries, err := os.ReadDir(s.root)
	if os.IsNotExist(err) {
		return []Summary{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", s.root, err)
	}

	out := make([]Summary, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() || !ValidID(e.Name()) {
			continue
		}
		sum, err := s.summary(e.Name())
		if err != nil {
			continue
		}
		out = append(out, sum)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	return out, nil
}

func (s *Store) summary(id string) (Summary, error) {
	dir := filepath.Join(s.root, id)
	_, mp4Err := os.Stat(filepath.Join(dir, mp4File))
	live, running := readLive(dir)

	m, err := s.Load(id)
	if err == nil {
		return Summary{
			ID: m.ID, Title: m.Title, StartedAt: m.StartedAt,
			DurationMs: m.DurationMs, Frames: len(m.Frames),
			Bytes: m.Bytes, HasMP4: mp4Err == nil,
			Live: running, Source: live.Source,
			Errors: manifestErrors(m),
		}, nil
	}

	// No manifest. Describe it from the journal so the library can offer a
	// repair instead of an empty row.
	frames, jerr := readJournal(filepath.Join(dir, journalFile))
	if jerr != nil {
		return Summary{}, err
	}
	// A running recording has no manifest either, but it needs no repair. Only
	// a directory whose marker has gone stale is really interrupted.
	//
	// The error count stays at zero here. Counting it means reading the whole
	// log journal, and this row is polled every two seconds while a recording
	// runs. A repair fills the count in.
	sum := Summary{
		ID: id, Frames: len(frames), HasMP4: mp4Err == nil,
		Partial: !running, Live: running, Source: live.Source,
	}
	if t, terr := time.ParseInLocation("20060102-150405", id[:15], time.Local); terr == nil {
		sum.StartedAt = t
	}
	if n := len(frames); n > 0 {
		sum.DurationMs = frames[n-1].AtMs
	}
	sum.Bytes = dirBytes(filepath.Join(dir, framesDir))
	if running {
		sum.Title = live.Title
		sum.StartedAt = live.StartedAt
	}
	return sum, nil
}

// Load reads the manifest of one recording.
func (s *Store) Load(id string) (*Manifest, error) {
	dir, err := s.Dir(id)
	if err != nil {
		return nil, err
	}
	return loadManifest(dir, id)
}

// loadManifest reads the manifest in dir, which must be recording id's.
func loadManifest(dir, id string) (*Manifest, error) {
	path := filepath.Join(dir, manifestFile)
	if st, err := os.Stat(path); err == nil && st.Size() > maxManifestBytes {
		// The library reads every manifest on every listing, and an imported
		// one is somebody else's.
		return nil, fmt.Errorf("the manifest of %s is %d bytes, more than a recording writes", id, st.Size())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read the manifest of %s: %w", id, err)
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("the manifest of %s is not valid JSON: %w", id, err)
	}
	// The directory is the recording, whatever its manifest says. One that
	// names another recording -- an archive's, or a directory renamed by
	// hand -- would otherwise list as that one, and a rename of this one
	// would write over it.
	m.ID = id
	if err := m.checkFrames(); err != nil {
		return nil, fmt.Errorf("the manifest of %s %w", id, err)
	}
	return &m, nil
}

// maxManifestBytes caps a manifest. A frame costs about 200 bytes of it, so
// this is some ten million frames -- days of a busy page -- and still bounds
// what an archive built to exhaust the memory of whoever lists the library
// can ask for.
const maxManifestBytes = 2 << 30

/*
checkFrames refuses a manifest that names a frame file it could not have
written.

A manifest is not always ours: "atr record import" takes one out of an archive
somebody sent. Its frame names go into a URL the player fetches and into the
list ffmpeg reads, so "../../anything" would have the player call any route of
the live view, and the encoder put any file the user can read into the MP4.
The recorder only ever writes the one shape, so nothing else is accepted.
*/
func (m *Manifest) checkFrames() error {
	for _, f := range m.Frames {
		if !ValidFrameName(f.File) {
			return fmt.Errorf("names a frame %q, which is not a frame file", f.File)
		}
	}
	return nil
}

// Save writes the manifest of one recording.
func (s *Store) Save(m *Manifest) error {
	dir, err := s.Dir(m.ID)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to encode the manifest: %w", err)
	}
	return writeAtomic(filepath.Join(dir, manifestFile), data)
}

// Rename changes the title of a recording. The id never changes, because the
// player and the web page hold it in a URL.
func (s *Store) Rename(id, title string) error {
	m, err := s.Load(id)
	if err != nil {
		return err
	}
	m.Title = title
	return s.Save(m)
}

// Delete removes a whole recording.
func (s *Store) Delete(id string) error {
	dir, err := s.Dir(id)
	if err != nil {
		return err
	}
	if _, err := os.Stat(dir); err != nil {
		return fmt.Errorf("no recording %s", id)
	}
	// Deleting the directory under a running recorder would leave it writing
	// frames into a path that no longer exists.
	if _, running := readLive(dir); running {
		return fmt.Errorf("%s is being recorded right now; stop it first", id)
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("failed to delete %s: %w", id, err)
	}
	return nil
}

// Repair rebuilds a manifest from frames.jsonl, for a recording that was
// interrupted before it could write one.
func (s *Store) Repair(id string) (*Manifest, error) {
	dir, err := s.Dir(id)
	if err != nil {
		return nil, err
	}
	frames, err := readJournal(filepath.Join(dir, journalFile))
	if err != nil {
		return nil, err
	}
	if len(frames) == 0 {
		return nil, fmt.Errorf("%s has no frame to recover", id)
	}

	// Drop any tail entry whose file never reached the disk, and any that
	// names something other than a frame file.
	kept := frames[:0]
	for _, f := range frames {
		if !ValidFrameName(f.File) {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, framesDir, f.File)); err == nil {
			kept = append(kept, f)
		}
	}
	if len(kept) == 0 {
		return nil, fmt.Errorf("%s lists frames, but none of them is on disk", id)
	}

	// The id was stamped from the local clock, so it is read back in local
	// time. The marker, which a crash leaves behind, knows better still: the
	// exact start, and the title the recording was given.
	started := time.Time{}
	if t, terr := time.ParseInLocation("20060102-150405", id[:15], time.Local); terr == nil {
		started = t
	}
	live, _ := readLive(dir)
	if !live.StartedAt.IsZero() {
		started = live.StartedAt
	}
	// Frames may share a file, so the number of files is not the number of
	// frames.
	files := map[string]bool{}
	for _, f := range kept {
		files[f.File] = true
	}
	events, dt := recoverLog(dir)
	// Timed as finish does: from the first frame kept, which the ring may
	// have moved past the start, to the last thing that happened.
	origin := kept[0].AtMs
	end := kept[len(kept)-1].AtMs
	for _, e := range events {
		end = max(end, e.AtMs)
	}
	m := &Manifest{
		Version:    Version,
		ID:         id,
		Title:      live.Title,
		StartedAt:  started.Add(time.Duration(origin) * time.Millisecond),
		StoppedAt:  started.Add(time.Duration(end) * time.Millisecond),
		DurationMs: end - origin,
		Frames:     kept,
		Events:     events,
		Shared:     len(kept) - len(files),
		Bytes:      dirBytes(filepath.Join(dir, framesDir)),
		DevTools:   dt,
	}
	// A manifest that is there but would not load -- frames that are not
	// frame files, one too large -- still knows what the journals do not: the
	// title, the marks, the settings it was recorded with. Those are kept.
	if old, ok := readManifestLoosely(dir); ok {
		if old.Title != "" {
			m.Title = old.Title
		}
		if len(old.Events) > 0 {
			m.Events = old.Events
		}
		m.Options, m.Browser = old.Options, old.Browser
		if old.DevTools != nil {
			m.DevTools = old.DevTools
		}
	}
	if err := s.Save(m); err != nil {
		return nil, err
	}
	// A stop asked for while the recorder was dying is answered now.
	_ = os.Remove(filepath.Join(dir, stopFile))
	return m, nil
}

// readManifestLoosely reads whatever manifest is in dir, without the checks
// Load makes, for Repair to keep what it knew.
func readManifestLoosely(dir string) (*Manifest, bool) {
	data, err := os.ReadFile(filepath.Join(dir, manifestFile))
	if err != nil {
		return nil, false
	}
	var m Manifest
	if json.Unmarshal(data, &m) != nil {
		return nil, false
	}
	return &m, true
}

// readJournal reads frames.jsonl. A truncated last line is expected after a
// crash, so it is skipped instead of failing the whole read.
func readJournal(path string) ([]FrameRecord, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	var out []FrameRecord
	err = eachLine(f, func(line []byte) {
		var fr FrameRecord
		if json.Unmarshal(line, &fr) == nil {
			out = append(out, fr)
		}
	})
	return out, err
}

// maxLine is the longest journal line read. A longer one is skipped, not the
// end of the read: bufio.Scanner stops at the first, and a repair then lost
// every line after it.
const maxLine = 1 << 20

// eachLine calls fn with every non-empty line of r no longer than maxLine.
func eachLine(r io.Reader, fn func([]byte)) error {
	br := bufio.NewReaderSize(r, 64*1024)
	var line []byte
	long := false
	for {
		chunk, isPrefix, err := br.ReadLine()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if !long {
			line = append(line, chunk...)
			if len(line) > maxLine {
				long, line = true, line[:0]
			}
		}
		if isPrefix {
			continue
		}
		if !long && len(line) > 0 {
			fn(line)
		}
		line, long = line[:0], false
	}
}

func dirBytes(dir string) int64 {
	var total int64
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			continue
		}
		total += info.Size()
	}
	return total
}

// writeAtomic writes through a temporary file, so a reader never sees a half
// written manifest.
func writeAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return fmt.Errorf("failed to write %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("failed to replace %s: %w", path, err)
	}
	return nil
}
