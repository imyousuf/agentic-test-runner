package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/imyousuf/agentic-test-runner/internal/api"
	"github.com/imyousuf/agentic-test-runner/internal/extension"
	"github.com/imyousuf/agentic-test-runner/internal/watcher"
)

// --- atr browser tabs --------------------------------------------------------

func newBrowserTabsCmd() *cobra.Command {
	var source string
	cmd := &cobra.Command{
		Use:   "tabs",
		Short: "List tabs of the ATR browser and of your own browser (through the extension)",
		Long: `List open tabs of both browsers the daemon knows: the one ATR drives
(source "rod") and your own Chrome, Edge or Brave, through the paired ATR
extension (source "extension"). Extension tabs say whether you shared them
for watching, and which watcher applies.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			path := "/tabs"
			if source != "" {
				path += "?source=" + url.QueryEscape(source)
			}
			res, err := apiRequestRaw("GET", path, nil)
			if err != nil {
				return err
			}
			if !res.Success {
				return fmt.Errorf("%s", res.Error)
			}
			if browserJSONOutput {
				return outputJSON(res.Data)
			}
			var data struct {
				Tabs []struct {
					Source, Ref, URL, Title, Watcher string
					Active, Shared                   bool
				} `json:"tabs"`
				Note string `json:"note"`
			}
			b, _ := json.Marshal(res.Data)
			_ = json.Unmarshal(b, &data)
			if data.Note != "" {
				fmt.Fprintf(os.Stderr, "Note: %s.\n", data.Note)
			}
			if len(data.Tabs) == 0 {
				fmt.Println("No tabs.")
				return nil
			}
			tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
			fmt.Fprintln(tw, "REF\tSOURCE\tSHARED\tWATCHER\tTITLE\tURL")
			for _, t := range data.Tabs {
				shared := ""
				if t.Source == "extension" {
					shared = "no"
					if t.Shared {
						shared = "yes"
					}
				}
				ref := t.Ref
				if t.Active {
					ref += " *"
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", ref, t.Source, shared, t.Watcher, clipText(t.Title, 40), clipText(t.URL, 70))
			}
			return tw.Flush()
		},
	}
	cmd.Flags().StringVar(&source, "source", "", "all (default), rod or extension")
	return cmd
}

func clipText(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// --- atr extension -----------------------------------------------------------

func newExtensionCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "extension",
		Short: "Pair and manage the ATR browser extension in your own browser",
		Long: `The ATR extension (extension/ in the ATR repository) lets the browser daemon see
your own browser's tabs and, for tabs or sites you share from its popup, run
approved watchers. It talks to the daemon over a loopback WebSocket, after
pairing with a one-time code.

  atr browser start          # the daemon the extension connects to
  atr extension pair         # prints a code; enter it in the extension's popup
  atr extension list         # paired browser profiles
  atr extension revoke NAME  # drop a profile's token; it must pair again`,
	}
	cmd.PersistentFlags().StringVar(&browserEndpoint, "endpoint", "", "Daemon endpoint URL (default: from state file)")
	cmd.AddCommand(newExtensionPairCmd(), newExtensionListCmd(), newExtensionRevokeCmd())
	return cmd
}

func newExtensionPairCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "pair",
		Short: "Print a one-time pairing code (valid 5 minutes)",
		RunE: func(cmd *cobra.Command, args []string) error {
			res, err := apiRequestRaw("POST", "/extension/pair", nil)
			if err != nil {
				return err
			}
			if !res.Success {
				return fmt.Errorf("%s", res.Error)
			}
			var pc api.PairCode
			b, _ := json.Marshal(res.Data)
			_ = json.Unmarshal(b, &pc)
			if len(pc.Code) != 8 {
				return fmt.Errorf("the daemon did not return a pairing code; is it a build with the extension?")
			}
			code := pc.Code[:4] + "-" + pc.Code[4:]
			if pc.Port != "" && pc.Port != "9333" {
				// The popup has one field; a daemon on another port rides
				// along with the code.
				code += ":" + pc.Port
			}
			fmt.Printf("Pairing code: %s\n", code)
			fmt.Printf("Valid until %s (5 minutes), once.\n\n", pc.ExpiresAt.Local().Format("15:04:05"))
			fmt.Println("Enter it in the ATR extension's popup. The extension then holds its own")
			fmt.Println("token for this browser profile, and this code is spent.")
			return nil
		},
	}
}

func newExtensionListCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List paired browser profiles",
		RunE: func(cmd *cobra.Command, args []string) error {
			var profiles []extension.ProfileStatus
			res, err := apiRequestRaw("GET", "/extension/profiles", nil)
			if err == nil && res.Success {
				var data struct {
					Profiles []extension.ProfileStatus `json:"profiles"`
				}
				b, _ := json.Marshal(res.Data)
				_ = json.Unmarshal(b, &data)
				profiles = data.Profiles
			} else {
				// No daemon: read the store directly; nothing is connected.
				path, perr := extension.DefaultTokensPath()
				if perr != nil {
					return perr
				}
				ps, lerr := extension.NewStore(path).List()
				if lerr != nil {
					return lerr
				}
				for _, p := range ps {
					profiles = append(profiles, extension.ProfileStatus{Profile: p})
				}
			}
			if asJSON {
				for i := range profiles {
					profiles[i].TokenHash = ""
				}
				return outputJSON(profiles)
			}
			if len(profiles) == 0 {
				fmt.Println("No paired profiles. Run `atr extension pair`.")
				return nil
			}
			tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
			fmt.Fprintln(tw, "PROFILE\tCONNECTED\tTABS\tORIGIN\tPAIRED\tLAST SEEN")
			for _, p := range profiles {
				last := ""
				if !p.LastSeen.IsZero() {
					last = p.LastSeen.Local().Format(time.DateTime)
				}
				fmt.Fprintf(tw, "%s\t%v\t%d\t%s\t%s\t%s\n", p.Name, p.Connected, p.Tabs, p.Origin, p.CreatedAt.Local().Format(time.DateTime), last)
			}
			return tw.Flush()
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output as JSON")
	return cmd
}

func newExtensionRevokeCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "revoke <profile>",
		Short: "Revoke a profile's token and disconnect it",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			res, err := apiRequestRaw("POST", "/extension/revoke", map[string]string{"profile": args[0]})
			if err == nil {
				if !res.Success {
					return fmt.Errorf("%s", res.Error)
				}
				fmt.Printf("Revoked %s; its connection was closed.\n", args[0])
				return nil
			}
			// No daemon running: revoke in the store, which the daemon
			// reads on every connection.
			path, perr := extension.DefaultTokensPath()
			if perr != nil {
				return perr
			}
			removed, rerr := extension.NewStore(path).Revoke(args[0])
			if rerr != nil {
				return rerr
			}
			if !removed {
				return fmt.Errorf("no paired profile named %s", args[0])
			}
			fmt.Printf("Revoked %s.\n", args[0])
			return nil
		},
	}
}

// --- atr watch ---------------------------------------------------------------

func watchStore() (*watcher.Store, error) {
	dir, err := watcher.DefaultDir()
	if err != nil {
		return nil, err
	}
	return watcher.NewStore(dir), nil
}

// reloadDaemon tells a running daemon to re-read watchers; it also re-reads
// them on its own every few seconds, so a failure here is not an error.
func reloadDaemon() {
	if _, err := getEndpoint(); err != nil {
		return
	}
	_, _ = apiRequestRaw("POST", "/watch/reload", nil)
}

func newWatchCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "watch",
		Short: "Manage browser watchers (recipes that raise events from shared tabs)",
		Long: `A watcher is a recipe: which tabs it applies to (URL and landmarks), what the
extension reads from the page (a declarative extract spec), and a pure
JavaScript detect(prev, snapshot) function that turns two readings into
events. Three are built in (gmail-inbox, linkedin-messages, google-messages);
more can be added from a file, by you or an agent.

No watcher runs until you approve it. Approval records the SHA-256 digest of
the whole recipe; any change to it stops it until it is approved again.`,
	}
	cmd.PersistentFlags().StringVar(&browserEndpoint, "endpoint", "", "Daemon endpoint URL (default: from state file)")
	cmd.AddCommand(newWatchListCmd(), newWatchShowCmd(), newWatchAddCmd(), newWatchApproveCmd(),
		newWatchRevokeCmd(), newWatchRemoveCmd(), newWatchStatusCmd())
	return cmd
}

func newWatchListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List watchers and whether each is approved",
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := watchStore()
			if err != nil {
				return err
			}
			recipes, errs := s.All()
			tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
			fmt.Fprintln(tw, "NAME\tKIND\tEVENT\tSTATE\tDIGEST\tMATCH")
			for _, r := range recipes {
				kind := "added"
				if r.Builtin {
					kind = "built-in"
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", r.Name, kind, r.Event, s.State(r), r.Digest()[:19], strings.Join(r.Match.Hosts, ","))
			}
			if err := tw.Flush(); err != nil {
				return err
			}
			for _, e := range errs {
				fmt.Fprintf(os.Stderr, "skipped: %v\n", e)
			}
			return nil
		},
	}
}

func printRecipe(r *watcher.Recipe, state watcher.ApprovalState) {
	kind := "added"
	if r.Builtin {
		kind = "built-in"
	}
	fmt.Printf("Watcher %s (%s), %s\nDigest: %s\n", r.Name, kind, state, r.Digest())
	fmt.Println(strings.Repeat("-", 72))
	fmt.Print(r.Source)
	if !strings.HasSuffix(r.Source, "\n") {
		fmt.Println()
	}
	fmt.Println(strings.Repeat("-", 72))
}

// printForApproval shows what a watcher will do, in the order a person
// needs it: where it runs, what it reads, the code that decides, and the
// digest the approval binds.
func printForApproval(w io.Writer, r *watcher.Recipe, state watcher.ApprovalState) {
	kind := "added"
	if r.Builtin {
		kind = "built-in"
	}
	fmt.Fprintf(w, "Watcher:  %s (%s, %s)\n", r.Name, kind, state)
	if r.Description != "" {
		fmt.Fprintf(w, "Raises:   %s, %s\n", r.Event, r.Description)
	} else {
		fmt.Fprintf(w, "Raises:   %s\n", r.Event)
	}
	interval, _ := r.IntervalDuration()
	fmt.Fprintf(w, "Every:    %s, on shared tabs only\n\n", interval)

	fmt.Fprintln(w, "Matches")
	fmt.Fprintf(w, "  hosts:          %s\n", strings.Join(r.Match.Hosts, ", "))
	if len(r.Match.PathPrefixes) > 0 {
		fmt.Fprintf(w, "  paths starting: %s\n", strings.Join(r.Match.PathPrefixes, ", "))
	}
	for _, l := range r.Match.Landmarks {
		fmt.Fprintf(w, "  page has:       %s\n", l)
	}

	fmt.Fprintln(w, "\nReads (and nothing else)")
	fmt.Fprintln(w, "  the tab's URL and title")
	describe := func(name string, f watcher.Field) string {
		target := "the item"
		if f.Selector != "" {
			target = f.Selector
		}
		switch {
		case f.Matches != "":
			return fmt.Sprintf("%s: whether %s matches %s", name, target, f.Matches)
		case f.Exists:
			return fmt.Sprintf("%s: whether %s exists", name, target)
		case f.Attr != "":
			return fmt.Sprintf("%s: attribute %s of %s", name, f.Attr, target)
		}
		max := f.Max
		if max == 0 {
			max = 200
		}
		return fmt.Sprintf("%s: text of %s (up to %d characters)", name, target, max)
	}
	for _, name := range sortedKeys(r.Extract.Fields) {
		fmt.Fprintf(w, "  %s\n", describe(name, r.Extract.Fields[name]))
	}
	if it := r.Extract.Items; it != nil {
		limit := it.Limit
		if limit == 0 {
			limit = 50
		}
		fmt.Fprintf(w, "  for each %s (up to %d):\n", it.Selector, limit)
		for _, name := range sortedKeys(it.Fields) {
			fmt.Fprintf(w, "    %s\n", describe(name, it.Fields[name]))
		}
	}

	fmt.Fprintln(w, "\nDetect code (runs in a sandbox: no page, network or files)")
	fmt.Fprintln(w, strings.Repeat("-", 72))
	fmt.Fprint(w, r.Detect)
	if !strings.HasSuffix(r.Detect, "\n") {
		fmt.Fprintln(w)
	}
	fmt.Fprintln(w, strings.Repeat("-", 72))
	fmt.Fprintf(w, "Digest: %s\n\n", r.Digest())
}

func sortedKeys(m map[string]watcher.Field) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func newWatchShowCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show <name>",
		Short: "Show a watcher's full recipe and digest",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := watchStore()
			if err != nil {
				return err
			}
			r, err := s.Get(args[0])
			if err != nil {
				return err
			}
			printRecipe(r, s.State(r))
			return nil
		},
	}
}

func newWatchAddCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "add <file>",
		Short: "Add (or replace) a watcher from a recipe file; it stays off until approved",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			data, err := os.ReadFile(args[0])
			if err != nil {
				return err
			}
			s, err := watchStore()
			if err != nil {
				return err
			}
			r, err := s.Add(data)
			if err != nil {
				return err
			}
			reloadDaemon()
			fmt.Printf("Added %s (%s), %s.\nIt will not run until approved: atr watch approve %s\n", r.Name, r.Digest(), s.State(r), r.Name)
			return nil
		},
	}
}

func newWatchApproveCmd() *cobra.Command {
	var digest string
	var yes bool
	cmd := &cobra.Command{
		Use:   "approve <name>",
		Short: "Show what a watcher reads and its code, and approve exactly that digest",
		Long: `Shows the watcher's match rules, the fields it reads, its full detect code
and its digest, then asks for confirmation. The approval binds that digest:
an edited watcher stops until approved again.

--yes skips the prompt, for scripts. --digest also skips it, but only
approves if it names the digest the watcher has now (atr watch show).`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := watchStore()
			if err != nil {
				return err
			}
			r, err := s.Get(args[0])
			if err != nil {
				return err
			}
			printForApproval(os.Stdout, r, s.State(r))
			switch {
			case digest != "":
			case yes:
				digest = r.Digest()
			default:
				fmt.Print("Approve this watcher? It will read the fields above on matching tabs you have shared. [y/N] ")
				ok, err := confirm(os.Stdin)
				if err != nil {
					return err
				}
				if !ok {
					return fmt.Errorf("not approved")
				}
				digest = r.Digest()
			}
			if err := s.Approve(r.Name, digest); err != nil {
				return err
			}
			reloadDaemon()
			fmt.Printf("Approved %s at %s.\n", r.Name, digest)
			return nil
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Approve without the prompt (for scripts)")
	cmd.Flags().StringVar(&digest, "digest", "", "Approve without the prompt, only if this is the watcher's current digest")
	return cmd
}

func confirm(in io.Reader) (bool, error) {
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && line == "" {
		return false, fmt.Errorf("no answer read; use --yes to approve without a prompt")
	}
	a := strings.ToLower(strings.TrimSpace(line))
	return a == "y" || a == "yes", nil
}

func newWatchRevokeCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "revoke <name>",
		Short: "Withdraw a watcher's approval; it stops at once",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := watchStore()
			if err != nil {
				return err
			}
			if _, err := s.Get(args[0]); err != nil {
				return err
			}
			if err := s.Revoke(args[0]); err != nil {
				return err
			}
			reloadDaemon()
			fmt.Printf("Approval of %s withdrawn.\n", args[0])
			return nil
		},
	}
}

func newWatchRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "remove <name>",
		Short: "Remove an added watcher (built-ins can only be revoked)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := watchStore()
			if err != nil {
				return err
			}
			if err := s.Remove(args[0]); err != nil {
				return err
			}
			reloadDaemon()
			fmt.Printf("Removed %s.\n", args[0])
			return nil
		},
	}
}

func newWatchStatusCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show what the daemon is watching in each shared tab",
		RunE: func(cmd *cobra.Command, args []string) error {
			res, err := apiRequestRaw("GET", "/watch/status", nil)
			if err != nil {
				return err
			}
			if !res.Success {
				return fmt.Errorf("%s", res.Error)
			}
			if asJSON {
				return outputJSON(res.Data)
			}
			var data struct {
				Tabs         []watcher.TabStatus `json:"tabs"`
				RecipeErrors []string            `json:"recipe_errors"`
			}
			b, _ := json.Marshal(res.Data)
			_ = json.Unmarshal(b, &data)
			if len(data.Tabs) == 0 {
				fmt.Println("No shared tabs. Share a tab or site from the extension's popup.")
			} else {
				tw := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
				fmt.Fprintln(tw, "TAB\tWATCHER\tSTATUS\tREADINGS\tEVENTS\tDETAIL")
				for _, t := range data.Tabs {
					detail := t.Detail
					if t.LastError != "" {
						detail = t.LastError
					}
					fmt.Fprintf(tw, "ext:%s:%d\t%s\t%s\t%d\t%d\t%s\n", t.Profile, t.TabID, t.Watcher, t.Status, t.Readings, t.Events, detail)
				}
				if err := tw.Flush(); err != nil {
					return err
				}
			}
			for _, e := range data.RecipeErrors {
				fmt.Fprintf(os.Stderr, "recipe skipped: %s\n", e)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output as JSON")
	return cmd
}

// --- atr events --------------------------------------------------------------

func newEventsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "events",
		Short: "Browser events over MCP (the Events extension), served by the browser daemon",
	}
	cmd.PersistentFlags().StringVar(&browserEndpoint, "endpoint", "", "Daemon endpoint URL (default: from state file)")
	cmd.AddCommand(&cobra.Command{
		Use:   "info",
		Short: "Print the MCP endpoint and where its bearer token is, for configuring a client",
		RunE: func(cmd *cobra.Command, args []string) error {
			endpoint, err := getEndpoint()
			if err != nil {
				return err
			}
			path, err := api.MCPTokenPath()
			if err != nil {
				return err
			}
			fmt.Printf("MCP endpoint:  %s%s  (Streamable HTTP, revision 2026-07-28, io.modelcontextprotocol/events)\n", endpoint, api.MCPPath)
			fmt.Printf("Bearer token:  in %s (mode 0600); send it as Authorization: Bearer <token>\n\n", path)
			fmt.Println("battosai (~/.battosai config):")
			fmt.Printf("  mcp_servers:\n    atr-browser:\n      url: %s%s\n      headers:\n        Authorization: {env: ATR_MCP_AUTH}   # \"Bearer \" + the token\n", endpoint, api.MCPPath)
			return nil
		},
	})
	return cmd
}
