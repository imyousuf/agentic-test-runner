package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/imyousuf/agentic-test-runner/internal/record"
)

// startWait is how long "start" waits for the background recorder to say it is
// running. It covers attaching to the browser and the preflight checks, both of
// which talk to Chrome.
const startWait = 20 * time.Second

// stopWait is how long "stop" waits for a recording to write its manifest.
// Stopping flushes whatever is buffered and encodes nothing, so this is
// generous rather than tight.
const stopWait = 30 * time.Second

// poll is the gap between checks while waiting for either of the above.
const poll = 200 * time.Millisecond

// detachedEnv tells the recorder that spawnRecorder started it. Nobody reads
// its terminal, because it has none: its output goes to a log.
const detachedEnv = "ATR_RECORD_DETACHED"

// detached reports whether this process is a recorder that spawnRecorder
// started.
func detached() bool { return os.Getenv(detachedEnv) == "1" }

// detachedLogEnv names the log a detached recorder writes to, so that it can
// remove it once it has stopped cleanly: a log is worth keeping only when
// something went wrong, and one per recording would otherwise pile up.
const detachedLogEnv = "ATR_RECORD_LOG"

/*
spawnRecorder runs this same binary again, detached, and waits until it says it
is recording.

Re-running the binary is what makes "start" and "stop" a pair. A recording
holds a CDP session and a file handle for as long as it lasts, so something has
to stay alive; without this the caller would have to keep that process, which
is the "nohup ... &" every script was writing by hand and getting wrong.

The child is told --foreground, which is what it means from the child's point
of view: it is the process that holds the recording.
*/
func spawnRecorder(cmd *cobra.Command) error {
	output, _ := cmd.Flags().GetString("output")
	store, err := record.NewStore(output)
	if err != nil {
		return err
	}

	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("finding this binary: %w", err)
	}

	// The child's output is the whole error message when it fails to start,
	// and after that it is the only place a failure on the way out -- an
	// encode, a manifest that would not write -- is reported. So the log is
	// kept, and the banner says where it is. It is closed here, which only
	// closes this process's copy: the child holds its own.
	logf, err := os.CreateTemp("", "atr-record-*.log")
	if err != nil {
		return fmt.Errorf("making a log for the recorder: %w", err)
	}
	defer func() { _ = logf.Close() }()

	// Copied rather than appended in place: append can write into os.Args'
	// backing array when it has spare capacity.
	argv := make([]string, 0, len(os.Args))
	argv = append(argv, os.Args[1:]...)
	argv = append(argv, "--foreground")

	child := exec.Command(exe, argv...)
	child.Stdout = logf
	child.Stderr = logf
	child.Stdin = nil
	child.Env = append(os.Environ(), detachedEnv+"=1", detachedLogEnv+"="+logf.Name())
	child.SysProcAttr = detachAttr()
	if err := child.Start(); err != nil {
		return fmt.Errorf("starting the recorder: %w", err)
	}

	// Reaped here so the child never becomes a zombie of this process. It
	// outlives us either way: the wait ends when this command returns.
	gone := make(chan error, 1)
	go func() { gone <- child.Wait() }()

	quiet, _ := cmd.Flags().GetBool("quiet")
	stopHint := "atr record stop"
	if output != "" {
		stopHint += " -o " + output
	}

	deadline := time.Now().Add(startWait)
	for {
		if l, ok := startedBy(store, child.Process.Pid); ok {
			if quiet {
				fmt.Println(l.ID)
				return nil
			}
			fmt.Println("ATR recording")
			fmt.Printf("  ID:     %s\n", l.ID)
			if l.Title != "" {
				fmt.Printf("  Title:  %s\n", l.Title)
			}
			fmt.Printf("  Output: %s\n", filepath.Join(store.Root(), l.ID))
			fmt.Printf("  PID:    %d\n", l.PID)
			fmt.Printf("  Log:    %s  (kept if the recorder fails)\n", logf.Name())
			fmt.Printf("  Stop:   %s\n", stopHint)
			return nil
		}
		select {
		case <-gone:
			// It died before it ever recorded, so its output is the reason,
			// and once read there is nothing left in the log to keep.
			out, _ := os.ReadFile(logf.Name())
			_ = logf.Close()
			_ = os.Remove(logf.Name())
			if reason := childReason(out); reason != "" {
				return fmt.Errorf("%s", reason)
			}
			return fmt.Errorf("the recorder stopped before it started recording")
		case <-time.After(poll):
		}
		if time.Now().After(deadline) {
			_ = child.Process.Kill()
			return fmt.Errorf("the recorder did not start within %s; its output is in %s",
				startWait, logf.Name())
		}
	}
}

/*
childReason turns what the failed recorder printed into one error message.

The child is this same binary, so it has already written "Error: " in front of
its own failure. Passing that through unchanged gets it printed twice, because
the caller prints the same prefix again.
*/
func childReason(out []byte) string {
	text := strings.TrimSpace(string(out))
	if text == "" {
		return ""
	}
	// The last line is the failure; anything above it is progress output the
	// child managed to write first.
	lines := strings.Split(text, "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	return strings.TrimPrefix(last, "Error: ")
}

// startedBy returns the running recording that process pid is writing. Two
// "atr record start" calls can race, and each has to print its own id, so the
// child is matched by its pid and not by which recording is new.
func startedBy(store *record.Store, pid int) (record.Live, bool) {
	running, err := store.Running()
	if err != nil {
		return record.Live{}, false
	}
	for _, l := range running {
		if l.PID == pid {
			return l, true
		}
	}
	return record.Live{}, false
}

func newRecordStopCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "stop [id]",
		Short: "Stop a running recording",
		Long: `Stop a recording and wait until it can be played.

With no id it stops the newest running recording, which is the one "atr record
start" just began. Pass an id to stop a particular one, or --all to stop every
recording this machine is writing.

It returns once the manifest is on disk. A recording without a manifest is not
playable, so a script that stops and then reads would otherwise have to guess
how long to sleep.`,
		Args: cobra.MaximumNArgs(1),
		RunE: runRecordStop,
	}
	cmd.Flags().StringP("output", "o", "", "Recordings directory (default: ~/.atr/recordings)")
	cmd.Flags().Bool("all", false, "Stop every running recording")
	cmd.Flags().Duration("timeout", stopWait, "How long to wait for the manifest")
	return cmd
}

func runRecordStop(cmd *cobra.Command, args []string) error {
	f := cmd.Flags()
	output, _ := f.GetString("output")
	all, _ := f.GetBool("all")
	timeout, _ := f.GetDuration("timeout")

	store, err := record.NewStore(output)
	if err != nil {
		return err
	}
	running, err := store.Running()
	if err != nil {
		return err
	}
	if len(running) == 0 {
		return fmt.Errorf("nothing is recording")
	}

	targets := running[:0:0]
	switch {
	case all:
		targets = running
	case len(args) == 1:
		for _, l := range running {
			if l.ID == args[0] {
				targets = append(targets, l)
			}
		}
		if len(targets) == 0 {
			return fmt.Errorf("%s is not recording; \"atr record status\" lists what is", args[0])
		}
	default:
		// Running is newest first, so this is the one that was just started.
		targets = running[:1]
		if len(running) > 1 {
			fmt.Fprintf(cmd.ErrOrStderr(),
				"%d recordings are running. Stopping the newest; use --all for every one.\n",
				len(running))
		}
	}

	var failed error
	for _, l := range targets {
		if err := stopOne(store, l, timeout); err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "%s: %v\n", l.ID, err)
			failed = fmt.Errorf("could not stop every recording")
			continue
		}
	}
	return failed
}

// stopOne asks for a recording to stop and waits for the manifest its owner
// writes on the way out.
//
// It asks through the recording's directory, and never signals the process in
// the marker: that process may be "atr remote" or "atr run", which would end
// along with the recording, and on Windows there is no interrupt to send.
func stopOne(store *record.Store, l record.Live, timeout time.Duration) error {
	if err := store.RequestStop(l.ID); err != nil {
		return fmt.Errorf("asking it to stop: %w", err)
	}

	deadline := time.Now().Add(timeout)
	for {
		if m, err := store.Load(l.ID); err == nil {
			fmt.Printf("Stopped %s: %d frames over %s\n",
				m.ID, len(m.Frames), elapsed(m.DurationMs))
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf(
				"asked it to stop, but no manifest after %s. If process %d is gone, "+
					"run \"atr record repair %s\"; if it is still running, it predates "+
					"stop requests: interrupt it (kill -INT %d)", timeout, l.PID, l.ID, l.PID)
		}
		time.Sleep(poll)
	}
}

func newRecordStatusCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show what is recording right now",
		Long: `List the recordings that are being written right now.

It exits 0 when something is recording and 1 when nothing is, so a script can
branch on it without reading the output.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			output, _ := cmd.Flags().GetString("output")
			store, err := record.NewStore(output)
			if err != nil {
				return err
			}
			running, err := store.Running()
			if err != nil {
				return err
			}
			if len(running) == 0 {
				fmt.Println("Nothing is recording.")
				// Exited here rather than returned as an error, because
				// "nothing is recording" is an answer and not a failure. A
				// returned error would print "Error:" in front of it and read
				// as though the query itself had gone wrong.
				os.Exit(1)
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "ID\tELAPSED\tPID\tSOURCE\tTITLE")
			for _, l := range running {
				fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\n",
					l.ID, elapsed(l.ElapsedMs()), l.PID, l.Source, l.Title)
			}
			return w.Flush()
		},
	}
	cmd.Flags().StringP("output", "o", "", "Recordings directory (default: ~/.atr/recordings)")
	return cmd
}

func newRecordExportCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "export <id>",
		Short: "Write a recording to a .zip",
		Long: `Write one recording to a single file, so it can be sent somewhere.

Everything that makes the recording what it is goes in: the frames, the
manifest that carries the timeline, and the console and network journal. What
comes back from "atr record import" plays exactly as the original did.

The MP4 is left out unless --mp4 asks for it. It is derived from the frames, so
including it roughly doubles the file for nothing the player needs.

Examples:
  atr record export 20260101-120000-checkout
  atr record export 20260101-120000-checkout -f /tmp/bug-1234.zip --mp4`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			f := cmd.Flags()
			output, _ := f.GetString("output")
			out, _ := f.GetString("file")
			withMP4, _ := f.GetBool("mp4")

			store, err := record.NewStore(output)
			if err != nil {
				return err
			}
			if out == "" {
				out = args[0] + ".zip"
			}
			// Written beside the target and renamed, so an interrupted export
			// leaves no half a zip looking like a whole one.
			tmp, err := os.CreateTemp(filepath.Dir(out), ".export-*")
			if err != nil {
				return err
			}
			defer func() { _ = os.Remove(tmp.Name()) }()

			if err := record.Export(store, args[0], tmp, withMP4); err != nil {
				_ = tmp.Close()
				return err
			}
			if err := tmp.Close(); err != nil {
				return err
			}
			if err := os.Rename(tmp.Name(), out); err != nil {
				return err
			}
			st, _ := os.Stat(out)
			fmt.Printf("Wrote %s", out)
			if st != nil {
				fmt.Printf("  (%s)", humanBytes(st.Size()))
			}
			fmt.Println()
			return nil
		},
	}
	cmd.Flags().StringP("output", "o", "", "Recordings directory (default: ~/.atr/recordings)")
	cmd.Flags().StringP("file", "f", "", "Where to write the zip (default: <id>.zip)")
	cmd.Flags().Bool("mp4", false, "Include the exported MP4, if one exists")
	return cmd
}

func newRecordImportCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "import <file.zip>",
		Short: "Read a recording out of a .zip",
		Long: `Put a recording written by "atr record export" back into the library.

It arrives whole: the frames, the timeline, and the console and network
journal, so the player and its dock behave as they did where it was recorded.

The id comes from the manifest inside the archive, so an imported recording
keeps the identity it was recorded under. If that id is already here the import
stops rather than overwriting; --force replaces it.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			f := cmd.Flags()
			output, _ := f.GetString("output")
			force, _ := f.GetBool("force")

			store, err := record.NewStore(output)
			if err != nil {
				return err
			}
			file, err := os.Open(args[0])
			if err != nil {
				return err
			}
			defer func() { _ = file.Close() }()
			st, err := file.Stat()
			if err != nil {
				return err
			}

			res, err := record.Import(store, file, st.Size(), force)
			if err != nil {
				return err
			}
			fmt.Printf("Imported %s: %d frames, %s\n", res.ID, res.Frames, humanBytes(res.Bytes))
			if res.Skipped > 0 {
				// Never silent: an archive carrying entries that are not part
				// of a recording is worth knowing about.
				fmt.Fprintf(cmd.ErrOrStderr(),
					"Ignored %d entries that are not part of a recording.\n", res.Skipped)
			}
			fmt.Printf("Play it with \"atr remote\", at #/recordings/%s\n", res.ID)
			return nil
		},
	}
	cmd.Flags().StringP("output", "o", "", "Recordings directory (default: ~/.atr/recordings)")
	cmd.Flags().Bool("force", false, "Replace a recording that is already here")
	return cmd
}
