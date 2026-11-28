package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/imyousuf/agentic-test-runner/internal/record"
	"github.com/imyousuf/agentic-test-runner/internal/remote"
)

func newRecordCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "record",
		Short: "Record the browser session to disk",
		Long: `Record what the browser shows and write it to disk.

A recording is a directory of JPEG frames and a manifest. That is the format,
not a step towards one, so "atr remote" plays a recording back without any
video encoder installed. Export an MP4 later with "atr record encode <id>",
which is the only part that needs ffmpeg.

Recording attaches to the running browser as a second DevTools session, the
same way "atr remote" does, so you can watch and record at the same time.

Examples:
  # Start recording, and get the prompt back
  atr record start --title "Checkout flow"

  # See what is running
  atr record status

  # Stop the newest recording and wait until it is playable
  atr record stop`,
		// Without this an unknown subcommand becomes a positional argument that
		// the parent ignores, so "atr record stop" would start a recording.
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_ = cmd.Help()
			fmt.Fprintln(cmd.ErrOrStderr())
			return fmt.Errorf("say what to do: \"atr record start\" begins a recording")
		},
	}

	cmd.AddCommand(
		newRecordStartCmd(),
		newRecordStopCmd(),
		newRecordStatusCmd(),
		newRecordListCmd(),
		newRecordExportCmd(),
		newRecordImportCmd(),
		newRecordEncodeCmd(),
		newRecordRepairCmd(),
		newRecordRmCmd(),
		newRecordDoctorCmd(),
	)
	return cmd
}

func newRecordStartCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "start",
		Short: "Start recording the browser session",
		Long: `Start recording and give the prompt back.

The recording runs in the background until "atr record stop", until one of the
limits is reached, or until --max-duration expires. The command prints the id
it started, so a script has something to stop later.

Use --foreground to keep the recording attached to this terminal and stop it
with Ctrl+C instead.

Examples:
  # Start, work, stop
  atr record start --title "Checkout flow"
  atr record stop

  # Record one tab and never pull it to the front
  atr record start --title "Checkout flow" --policy pin

  # Hold this terminal, and stop with Ctrl+C
  atr record start --title "Checkout flow" --foreground

  # Keep the id for later
  ID=$(atr record start --title "Checkout flow" --quiet)`,
		Args: cobra.NoArgs,
		RunE: runRecordStart,
	}

	cmd.Flags().StringP("output", "o", "", "Recordings directory (default: ~/.atr/recordings)")
	cmd.Flags().String("title", "", "What this recording is for (required)")
	// Required, not defaulted. An untitled recording is a bare timestamp in
	// the library, and a model driving ATR skips an optional field every time.
	_ = cmd.MarkFlagRequired("title")
	cmd.Flags().String("attach", "", "CDP endpoint, such as cdp://127.0.0.1:9222")
	cmd.Flags().Int("quality", 60, "JPEG quality, 1 to 100")
	cmd.Flags().Int("max-width", 1600, "Largest frame width")
	cmd.Flags().Int("fps", 10, "Target frame rate")
	cmd.Flags().Duration("max-duration", 30*time.Minute, "Stop after this long; 0 means no limit")
	cmd.Flags().String("max-size", "1GB", "Stop at this size; 0 means no limit")
	cmd.Flags().Duration("keep-last", 0, "Keep only the last part of the recording")
	cmd.Flags().String("max-log-size", "20MB", "Cap the console and network log; 0 means no limit")
	cmd.Flags().Bool("redact-query", false,
		"Drop the query string and fragment from every URL a recording keeps")
	cmd.Flags().Duration("heartbeat", 5*time.Second, "Capture a frame after this much silence")
	cmd.Flags().String("policy", "follow", "What to do when another tab takes the foreground: follow, pin, or hold")
	cmd.Flags().String("encode", "none", "Encode when the recording stops: none or mp4")
	cmd.Flags().Bool("foreground", false, "Hold this terminal and stop on Ctrl+C")
	// "PID:" contains "ID:", so the friendly output is a trap for anything that
	// greps it. This prints the id and nothing else.
	cmd.Flags().BoolP("quiet", "q", false, "Print only the recording id")
	addChangeFlags(cmd)
	return cmd
}

// addChangeFlags declares the activity detector flags. Both "atr record" and
// "atr remote" record, so both need them.
func addChangeFlags(cmd *cobra.Command) {
	cmd.Flags().Float64("change-threshold", record.DefaultThreshold,
		"Activity score a player treats as movement, 0 to 1")
	cmd.Flags().Duration("keep-every", record.DefaultKeepEvery,
		"Write a frame of its own at least this often, even on a still page")
	cmd.Flags().Bool("keep-all", false,
		"Write every frame to its own file instead of sharing one for a still page")
}

// changeOptions reads the activity detector flags.
func changeOptions(cmd *cobra.Command) record.ChangeOptions {
	f := cmd.Flags()
	threshold, _ := f.GetFloat64("change-threshold")
	keepEvery, _ := f.GetDuration("keep-every")
	keepAll, _ := f.GetBool("keep-all")
	return record.ChangeOptions{
		Threshold: threshold,
		KeepEvery: keepEvery,
		KeepAll:   keepAll,
	}
}

// runRecordStart either records here or spawns the process that does.
func runRecordStart(cmd *cobra.Command, _ []string) error {
	if fg, _ := cmd.Flags().GetBool("foreground"); fg {
		return runRecord(cmd, nil)
	}
	return spawnRecorder(cmd)
}

func runRecord(cmd *cobra.Command, _ []string) (err error) {
	if detached() {
		defer func() {
			if err == nil {
				// On Windows this fails, as the file is still this
				// process's output, and the log stays.
				_ = os.Remove(os.Getenv(detachedLogEnv))
			}
		}()
	}
	f := cmd.Flags()
	output, _ := f.GetString("output")
	title, _ := f.GetString("title")
	attach, _ := f.GetString("attach")
	quality, _ := f.GetInt("quality")
	maxWidth, _ := f.GetInt("max-width")
	fps, _ := f.GetInt("fps")
	maxDuration, _ := f.GetDuration("max-duration")
	maxSizeText, _ := f.GetString("max-size")
	keepLast, _ := f.GetDuration("keep-last")
	maxLogText, _ := f.GetString("max-log-size")
	redactQuery, _ := f.GetBool("redact-query")
	heartbeat, _ := f.GetDuration("heartbeat")
	policy, _ := f.GetString("policy")
	encodeMode, _ := f.GetString("encode")

	switch policy {
	case "follow", "pin", "hold":
	default:
		return fmt.Errorf("--policy must be follow, pin, or hold, not %q", policy)
	}
	switch encodeMode {
	case "none", "mp4":
	default:
		return fmt.Errorf("--encode must be none or mp4, not %q", encodeMode)
	}
	maxSize, err := record.ParseSize(maxSizeText)
	if err != nil {
		return err
	}
	maxLog, err := record.ParseSize(maxLogText)
	if err != nil {
		return fmt.Errorf("--max-log-size: %w", err)
	}
	// The other limits read zero as "no limit". This one reads zero as "the
	// caller asked for no cap", which is a different value, because a log with
	// no cap is a disk waiting to fill.
	if maxLog == 0 {
		maxLog = record.NoMaxLog
	}

	store, err := record.NewStore(output)
	if err != nil {
		return err
	}

	cdpURL, err := remote.Discover(attach)
	if err != nil {
		return err
	}

	streamer := remote.NewStreamer(remote.Options{
		Quality: quality, MaxWidth: maxWidth, FPS: fps, ViewOnly: true,
	})
	if err := streamer.Attach(cdpURL); err != nil {
		return err
	}
	defer streamer.Close()
	streamer.SetPolicy(policy)
	// Set this before Select. Select starts the stream, and the tap that goes
	// with it reads the setting once.
	streamer.SetRedactQuery(redactQuery)

	pages, _ := streamer.Pages()

	// Preflight runs before capture, never after. An error that arrives twenty
	// minutes into a recording has already wasted the twenty minutes.
	pre := record.Preflight{Root: store.Root(), Encode: encodeMode == "mp4", Pages: len(pages)}
	checks := pre.Run()
	if err := record.FirstError(checks); err != nil {
		return err
	}

	if err := streamer.Select(""); err != nil {
		return err
	}

	session := remote.NewSession(store, streamer, record.Limits{
		MaxDuration: maxDuration, MaxSize: maxSize, KeepLast: keepLast,
		MaxLog: maxLog,
	}, encodeMode == "mp4")
	session.SetChangeOptions(changeOptions(cmd))
	session.SetSource("cli")

	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go streamer.Watch(ctx)
	go streamer.Heartbeat(ctx, heartbeat)

	id, err := session.Start(title)
	if err != nil {
		return err
	}
	// Publish enforces --max-duration and --max-size. Without it a recording
	// would ignore both limits when nobody is watching the live view.
	go session.Publish(ctx)

	fmt.Println("ATR recording")
	fmt.Printf("  ID:      %s\n", id)
	fmt.Printf("  Browser: %s  (attached, not owned)\n", streamer.Version())
	fmt.Printf("  Output:  %s\n", filepath.Join(store.Root(), id))
	fmt.Printf("  Policy:  %s\n", policy)
	fmt.Println("  Stop:    Ctrl+C, or \"atr record stop\"")
	fmt.Println()

	progress := time.NewTicker(time.Second)
	defer progress.Stop()

loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case <-progress.C:
			st := session.Status()
			if !st.Recording {
				// A limit or "atr record stop" stopped it, and Publish
				// already wrote the manifest.
				break loop
			}
			// A detached recorder writes to a log nobody watches, and a line
			// a second would only fill it.
			if !detached() {
				fmt.Printf("\r  %s  %d frames  %s  %d dropped   ",
					elapsed(st.ElapsedMs), st.Frames, humanBytes(st.Bytes), st.Dropped)
			}
		}
	}
	fmt.Println()

	m, err := session.Stop()
	if err != nil {
		// Publish already stopped it when a limit was reached.
		if m, err = store.Load(id); err != nil {
			return err
		}
	}
	fmt.Printf("Recorded %d frames over %s into %s\n",
		len(m.Frames), elapsed(m.DurationMs), filepath.Join(store.Root(), m.ID))
	if m.Dropped > 0 {
		fmt.Printf("Dropped %d frames because the disk could not keep up.\n", m.Dropped)
	}

	if encodeMode == "mp4" {
		fmt.Print("Encoding the MP4 ... ")
		path, err := record.Encode(context.Background(), store, m.ID)
		if err != nil {
			fmt.Println("failed")
			return err
		}
		fmt.Println(path)
	} else {
		fmt.Printf("Play it with \"atr remote\", or export an MP4 with \"atr record encode %s\".\n", m.ID)
	}
	return nil
}

func newRecordListCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List the recordings",
		RunE: func(cmd *cobra.Command, _ []string) error {
			output, _ := cmd.Flags().GetString("output")
			store, err := record.NewStore(output)
			if err != nil {
				return err
			}
			list, err := store.List()
			if err != nil {
				return err
			}
			if len(list) == 0 {
				fmt.Printf("No recording in %s.\n", store.Root())
				return nil
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "ID\tSTARTED\tLENGTH\tFRAMES\tSIZE\tMP4\tTITLE")
			for _, r := range list {
				mp4 := ""
				if r.HasMP4 {
					mp4 = "yes"
				}
				title := r.Title
				if r.Partial {
					title = "(partial; run \"atr record repair " + r.ID + "\") " + title
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\t%s\t%s\n",
					r.ID, r.StartedAt.Format("2006-01-02 15:04"), elapsed(r.DurationMs),
					r.Frames, humanBytes(r.Bytes), mp4, title)
			}
			return w.Flush()
		},
	}
	cmd.Flags().StringP("output", "o", "", "Recordings directory (default: ~/.atr/recordings)")
	return cmd
}

func newRecordEncodeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "encode <id>",
		Short: "Export a recording as an MP4",
		Long: `Export a recording as an MP4.

The still stretches are cut, the same way the player cuts them, because a
session recording is mostly waiting and an hour of work exports to an hour of
video nobody watches to the end. Pass --skip-idle=false for real time.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			output, _ := cmd.Flags().GetString("output")
			skipIdle, _ := cmd.Flags().GetBool("skip-idle")
			store, err := record.NewStore(output)
			if err != nil {
				return err
			}
			path, err := record.EncodeWith(cmd.Context(), store, args[0],
				record.EncodeOptions{SkipIdle: skipIdle})
			if err != nil {
				return err
			}
			fmt.Println(path)
			return nil
		},
	}
	cmd.Flags().StringP("output", "o", "", "Recordings directory (default: ~/.atr/recordings)")
	cmd.Flags().Bool("skip-idle", true, "Cut the stretches where the page did not change")
	return cmd
}

func newRecordRepairCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "repair <id>",
		Short: "Rebuild the manifest of an interrupted recording",
		Long: `Rebuild the manifest of a recording that was interrupted.

A recording writes each frame to frames.jsonl as it goes, and writes
manifest.json only when it stops. So a recording killed part way through has
every frame on the disk but no manifest. This command builds the manifest from
the journal and drops any frame the journal lists but the disk does not have.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			output, _ := cmd.Flags().GetString("output")
			store, err := record.NewStore(output)
			if err != nil {
				return err
			}
			m, err := store.Repair(args[0])
			if err != nil {
				return err
			}
			fmt.Printf("Recovered %d frames over %s.\n", len(m.Frames), elapsed(m.DurationMs))
			return nil
		},
	}
	cmd.Flags().StringP("output", "o", "", "Recordings directory (default: ~/.atr/recordings)")
	return cmd
}

func newRecordRmCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "rm <id>...",
		Short: "Delete recordings",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			output, _ := cmd.Flags().GetString("output")
			store, err := record.NewStore(output)
			if err != nil {
				return err
			}
			for _, id := range args {
				if err := store.Delete(id); err != nil {
					return err
				}
				fmt.Printf("Deleted %s\n", id)
			}
			return nil
		},
	}
	cmd.Flags().StringP("output", "o", "", "Recordings directory (default: ~/.atr/recordings)")
	return cmd
}

func newRecordDoctorCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check that recording will work here",
		Long: `Check every dependency that recording needs, and say how to fix each one.

The command exits 0 when recording will work and 1 when it will not. A warning
does not fail the check.

Recording needs no ffmpeg: only an MP4 does. So a missing ffmpeg is a warning,
unless --encode mp4 asks for the check a recording started that way would make.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			output, _ := cmd.Flags().GetString("output")
			attach, _ := cmd.Flags().GetString("attach")
			encodeMode, _ := cmd.Flags().GetString("encode")
			switch encodeMode {
			case "none", "mp4":
			default:
				return fmt.Errorf("--encode must be none or mp4, not %q", encodeMode)
			}

			store, err := record.NewStore(output)
			if err != nil {
				return err
			}

			pages := -1
			cdpURL, derr := remote.Discover(attach)
			if derr == nil {
				streamer := remote.NewStreamer(remote.Options{})
				if aerr := streamer.Attach(cdpURL); aerr == nil {
					if list, perr := streamer.Pages(); perr == nil {
						pages = len(list)
					}
					streamer.Close()
				}
			}

			checks := record.Preflight{
				Root: store.Root(), Encode: encodeMode == "mp4", Pages: pages,
			}.Run()
			if encodeMode != "mp4" {
				checks = append(checks, ffmpegNotice())
			}

			if derr != nil {
				fmt.Printf("  ✗  %-20s %v\n", "browser", derr)
			} else {
				fmt.Printf("  ✓  %-20s %s\n", "browser", cdpURL)
			}

			failed := derr != nil
			for _, c := range checks {
				switch {
				case c.OK:
					fmt.Printf("  ✓  %-20s %s\n", c.Name, c.Detail)
				case c.Warn:
					fmt.Printf("  !  %-20s %s\n", c.Name, c.Detail)
				default:
					fmt.Printf("  ✗  %-20s %s\n", c.Name, c.Detail)
					if c.Err != nil {
						fmt.Printf("\n%s\n\n", c.Err)
					}
					failed = true
				}
			}
			if failed {
				return fmt.Errorf("recording will not work here yet")
			}
			fmt.Println("\nRecording will work here.")
			return nil
		},
	}
	cmd.Flags().StringP("output", "o", "", "Recordings directory (default: ~/.atr/recordings)")
	cmd.Flags().String("attach", "", "CDP endpoint, such as cdp://127.0.0.1:9222")
	cmd.Flags().String("encode", "none", "Check for what this encoding needs too: none or mp4")
	return cmd
}

// ffmpegNotice says whether an MP4 can be made here, as a warning at most:
// nothing about recording needs one.
func ffmpegNotice() record.Check {
	if path, err := exec.LookPath("ffmpeg"); err == nil {
		return record.Check{Name: "ffmpeg", OK: true, Detail: path}
	}
	return record.Check{
		Name: "ffmpeg", Warn: true,
		Detail: "not on PATH; needed only for an MP4 (--encode mp4, \"atr record encode\")",
	}
}

// sessionRecorder records one browser, one test at a time.
//
// "atr run --behavior --record" uses it. It attaches to the browser that the
// run already launched, exactly as "atr record" would, so a run can be
// recorded without a second browser and without changing how the run works.
type sessionRecorder struct {
	store    *record.Store
	streamer *remote.Streamer
	session  *remote.Session
	cancel   context.CancelFunc
	// id is the recording the last start began, or empty when it failed.
	id string
}

func newSessionRecorder(cdpEndpoint string) (*sessionRecorder, error) {
	if cdpEndpoint == "" {
		return nil, fmt.Errorf("--record needs a CDP endpoint, and this browser exposes none")
	}
	store, err := record.NewStore("")
	if err != nil {
		return nil, err
	}

	streamer := remote.NewStreamer(remote.Options{Quality: 60, MaxWidth: 1600, FPS: 10, ViewOnly: true})
	if err := streamer.Attach(cdpEndpoint); err != nil {
		return nil, err
	}

	pages, _ := streamer.Pages()
	if err := record.FirstError((record.Preflight{Root: store.Root(), Pages: len(pages)}).Run()); err != nil {
		streamer.Close()
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	go streamer.Watch(ctx)
	go streamer.Heartbeat(ctx, 5*time.Second)

	session := remote.NewSession(store, streamer, record.Limits{MaxDuration: 30 * time.Minute}, false)
	session.SetSource("run")
	// Publish is what answers "atr record stop" and enforces the limit.
	go session.Publish(ctx)

	return &sessionRecorder{
		store:    store,
		streamer: streamer,
		session:  session,
		cancel:   cancel,
	}, nil
}

// start begins a recording of the tab with this target id, which is the one
// the test drives. With none it takes the tab in front.
//
// Named rather than guessed where it can be: "in front" is whichever tab
// reports itself visible, and when ATR opens each page in a window of its own,
// more than one does.
func (s *sessionRecorder) start(title, targetID string) (string, error) {
	s.id = ""
	if err := s.streamer.Select(targetID); err != nil {
		return "", err
	}
	id, err := s.session.Start(title)
	if err == nil {
		s.id = id
	}
	return id, err
}

// stop ends the recording, or returns the manifest of one that has ended
// already: a limit, or "atr record stop", stops it from under the test.
func (s *sessionRecorder) stop() (*record.Manifest, error) {
	m, err := s.session.Stop()
	if err != nil && s.id != "" {
		if loaded, lerr := s.store.Load(s.id); lerr == nil {
			return loaded, nil
		}
	}
	return m, err
}

func (s *sessionRecorder) dir(id string) string {
	return filepath.Join(s.store.Root(), id)
}

func (s *sessionRecorder) Close() {
	if s.session.Active() {
		_, _ = s.session.Stop()
	}
	s.cancel()
	s.streamer.Close()
}

func elapsed(ms int64) string {
	d := time.Duration(ms) * time.Millisecond
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit && exp < 3; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGT"[exp])
}
