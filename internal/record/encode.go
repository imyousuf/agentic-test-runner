package record

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Encode turns a recording into an MP4 next to its frames.
//
// The frames arrive at whatever rate the page produced them, so the concat
// demuxer carries an explicit duration per frame and ffmpeg writes a variable
// frame rate file. The frames also change size when the window is resized, so
// every one is scaled and padded into a single canvas.
// Encode exports with the defaults. Most callers want those.
func Encode(ctx context.Context, s *Store, id string) (string, error) {
	return EncodeWith(ctx, s, id, DefaultEncodeOptions())
}

// EncodeWith exports with the options given.
func EncodeWith(ctx context.Context, s *Store, id string, opts EncodeOptions) (string, error) {
	if c := checkFFmpeg(); !c.OK {
		return "", c.Err
	}

	m, err := s.Load(id)
	if err != nil {
		return "", err
	}
	if len(m.Frames) == 0 {
		return "", fmt.Errorf("%s has no frame to encode", id)
	}
	dir, err := s.Dir(id)
	if err != nil {
		return "", err
	}

	// Both files under names of their own, and the MP4 renamed into place
	// only once ffmpeg has finished it. An encode that is cancelled -- the
	// page that asked for it closes -- leaves a file with no index, and one
	// written in place would replace a good MP4 with it. Two encodes of one
	// recording would share both files.
	removeStaleEncodes(dir)
	list, err := os.CreateTemp(dir, ".concat-*.txt")
	if err != nil {
		return "", fmt.Errorf("failed to write the frame list: %w", err)
	}
	defer func() { _ = os.Remove(list.Name()) }()
	if _, err := list.Write(ConcatList(m, opts)); err != nil {
		_ = list.Close()
		return "", fmt.Errorf("failed to write %s: %w", list.Name(), err)
	}
	if err := list.Close(); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".encode-*.mp4")
	if err != nil {
		return "", err
	}
	_ = tmp.Close()
	defer func() { _ = os.Remove(tmp.Name()) }()

	w, h := canvasSize(m)
	filter := fmt.Sprintf(
		"scale=%d:%d:force_original_aspect_ratio=decrease,"+
			"pad=%d:%d:(ow-iw)/2:(oh-ih)/2,format=yuv420p", w, h, w, h)

	run := func(timing ...string) (string, error) {
		args := []string{
			"-hide_banner", "-loglevel", "error", "-y",
			// Safe mode, the default: every entry is a relative
			// frames/NNNNNN.jpg, and the demuxer refuses anything else -- an
			// absolute path, "..", a protocol -- should a manifest ever slip
			// one through.
			"-f", "concat", "-i", list.Name(),
			"-vf", filter,
		}
		args = append(args, timing...)
		args = append(args,
			"-c:v", "libx264", "-preset", "veryfast", "-crf", "28",
			"-movflags", "+faststart",
			"-f", "mp4", tmp.Name())
		cmd := exec.CommandContext(ctx, "ffmpeg", args...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		err := cmd.Run()
		return strings.TrimSpace(stderr.String()), err
	}
	msg, err := run("-fps_mode", "vfr")
	if err != nil && strings.Contains(msg, "fps_mode") {
		// ffmpeg before 5.1, which Ubuntu 22.04 and Debian 11 ship, has no
		// -fps_mode and spells it -vsync.
		msg, err = run("-vsync", "vfr")
	}
	if err != nil {
		return "", fmt.Errorf("ffmpeg failed to encode %s: %w\n%s", id, err, msg)
	}
	out := filepath.Join(dir, mp4File)
	// CreateTemp makes the file owner-only; the MP4 is as readable as the
	// frames beside it.
	_ = os.Chmod(tmp.Name(), 0o644)
	if err := os.Rename(tmp.Name(), out); err != nil {
		return "", fmt.Errorf("failed to put the MP4 in place: %w", err)
	}
	return out, nil
}

// removeStaleEncodes deletes what an encode killed outright left behind: its
// defers never ran. Only files older than any encode runs, so a concurrent
// one keeps its own.
func removeStaleEncodes(dir string) {
	for _, pattern := range []string{".concat-*.txt", ".encode-*.mp4"} {
		matches, _ := filepath.Glob(filepath.Join(dir, pattern))
		for _, m := range matches {
			if st, err := os.Stat(m); err == nil && time.Since(st.ModTime()) > 2*time.Hour {
				_ = os.Remove(m)
			}
		}
	}
}

/*
IdleShownMs is how long a still stretch is held in an exported MP4.

It is the web player's IDLE_SHOWN_MS, so a recording watched in the browser and
the same recording exported run at the same pace, and neither is a surprise
after the other.
*/
const IdleShownMs = 500

/*
EncodeOptions tune the export.

SkipIdle is on by default because a session recording is mostly waiting. A
frame's duration in the concat list is the gap to the next frame, so a page
that sat still for half a minute became half a minute of one motionless
picture, and an hour of work exported to an hour of video that nobody watches
to the end.
*/
type EncodeOptions struct {
	SkipIdle bool
}

// DefaultEncodeOptions is what "atr record encode" uses when asked for nothing.
func DefaultEncodeOptions() EncodeOptions { return EncodeOptions{SkipIdle: true} }

// ConcatList builds the body of concat.txt.
//
// The last file is listed twice, and the second entry carries no duration.
// The concat demuxer ends the stream at the start of the final entry, so
// without the repeat the last frame is dropped. The spike measured exactly
// that: six frames became five, and 15.96 s became 14.96 s.
func ConcatList(m *Manifest, opts EncodeOptions) []byte {
	var b strings.Builder
	b.WriteString("ffconcat version 1.0\n")

	frames := m.Frames
	for i, f := range frames {
		var d float64
		if i+1 < len(frames) {
			d = float64(frames[i+1].AtMs-f.AtMs) / 1000
		} else {
			d = 1.0 / 30
		}
		if d < 1.0/60 {
			d = 1.0 / 60
		}
		if opts.SkipIdle && idleAfter(m, i) {
			if max := float64(IdleShownMs) / 1000; d > max {
				d = max
			}
		}
		fmt.Fprintf(&b, "file '%s/%s'\n", framesDir, f.File)
		fmt.Fprintf(&b, "duration %.3f\n", d)
	}
	fmt.Fprintf(&b, "file '%s/%s'\n", framesDir, frames[len(frames)-1].File)
	return []byte(b.String())
}

/*
idleAfter reports whether nothing happened between frame i and the next one.

Read from the score, not from the length of the gap. A gap is only evidence of
stillness if the recorder had a reason to skip it, and a page that repaints
every two seconds produces the same gap as a page doing nothing -- capping by
length alone sped the first one up to match the second, which is the opposite
of the point.

A version 1 recording carries no scores. There the gap is the only evidence
there is, so the player's fallback applies: a pause longer than FallbackGapMs
counts as stillness.
*/
func idleAfter(m *Manifest, i int) bool {
	if i+1 >= len(m.Frames) {
		return false
	}
	next := m.Frames[i+1]
	if m.Version >= 2 && hasScores(m) {
		threshold := m.Options.ChangeThreshold
		if threshold <= 0 {
			threshold = DefaultThreshold
		}
		return next.Score < threshold
	}
	return next.AtMs-m.Frames[i].AtMs > FallbackGapMs
}

// FallbackGapMs is what counts as a pause in a recording with no scores. It is
// the web player's FALLBACK_GAP_MS.
const FallbackGapMs = 2000

func hasScores(m *Manifest) bool {
	for _, f := range m.Frames {
		if f.Score > 0 {
			return true
		}
	}
	return false
}

// canvasSize picks one size that holds every frame. H.264 needs even numbers.
func canvasSize(m *Manifest) (int, int) {
	var w, h float64
	for _, f := range m.Frames {
		w = math.Max(w, f.W)
		h = math.Max(h, f.H)
	}
	if w <= 0 || h <= 0 {
		w, h = 1280, 720
	}
	return even(w), even(h)
}

func even(v float64) int {
	n := int(math.Round(v))
	if n < 2 {
		n = 2
	}
	if n%2 == 1 {
		n++
	}
	return n
}
