package watcher

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/imyousuf/agentic-test-runner/internal/events"
	"github.com/imyousuf/agentic-test-runner/internal/extension"
)

// TabSource is where tabs and readings come from: the extension hub.
type TabSource interface {
	Tabs() []extension.Tab
	Extract(ctx context.Context, profile string, tabID int, spec json.RawMessage) (json.RawMessage, error)
}

// TieBreaker chooses between recipes that match a tab equally well, by URL
// and landmarks. battosai supplies one backed by its local decision model;
// ATR never calls a model itself. It returns nil to abstain.
type TieBreaker interface {
	Choose(ctx context.Context, tab extension.Tab, candidates []*Recipe) (*Recipe, error)
}

// Status values for a watched tab.
const (
	StatusNoRecipe  = "no recipe"
	StatusRefused   = "refused"
	StatusWatching  = "watching"
	StatusBackoff   = "backing off"
	StatusDrift     = "landmarks missing"
	StatusAmbiguous = "ambiguous"
)

// TabStatus is what `atr watch status` shows for one shared tab.
type TabStatus struct {
	Profile   string    `json:"profile"`
	TabID     int       `json:"tab_id"`
	URL       string    `json:"url"`
	Watcher   string    `json:"watcher,omitempty"`
	Digest    string    `json:"digest,omitempty"`
	Status    string    `json:"status"`
	Detail    string    `json:"detail,omitempty"`
	LastRun   time.Time `json:"last_run,omitempty"`
	NextRun   time.Time `json:"next_run,omitempty"`
	Failures  int       `json:"failures,omitempty"`
	Events    int       `json:"events"`
	Readings  int       `json:"readings"`
	LastError string    `json:"last_error,omitempty"`
	Logs      []string  `json:"logs,omitempty"`
}

type tabKey struct {
	profile string
	tab     int
}

type tabState struct {
	TabStatus
	recipe   *Recipe
	selected string // URL (without fragment) the recipe was chosen for
	prev     json.RawMessage
	running  bool
}

// Engine schedules watchers over shared extension tabs.
type Engine struct {
	Store      *Store
	Tabs       TabSource
	Log        *events.Log
	TieBreaker TieBreaker
	// Floor overrides MinInterval (tests).
	Floor   time.Duration
	Limits  Limits
	Timeout time.Duration // per extract; default 20s

	mu      sync.Mutex
	recipes []*Recipe
	loadErr []string
	// fingerprint is every recipe's name, digest and approval state, so a
	// reload that changes nothing leaves the schedule alone.
	fingerprint string
	tabs        map[tabKey]*tabState
	now         func() time.Time
	kick        chan struct{}
	onTypes     func()
}

// NewEngine returns an engine; call Run to start it.
func NewEngine(store *Store, tabs TabSource, log *events.Log) *Engine {
	return &Engine{Store: store, Tabs: tabs, Log: log, tabs: map[tabKey]*tabState{}, now: time.Now, kick: make(chan struct{}, 1)}
}

// OnTypesChanged sets a callback for when the set of event types changes.
func (e *Engine) OnTypesChanged(fn func()) { e.onTypes = fn }

// Reload re-reads the recipes and approvals. If either changed, every tab
// chooses its recipe again on the next pass, at once; otherwise each keeps
// its schedule (Run reloads every few seconds, and that must not override a
// recipe's interval).
func (e *Engine) Reload() {
	recipes, errs := e.Store.All()
	msgs := make([]string, 0, len(errs))
	for _, err := range errs {
		msgs = append(msgs, err.Error())
	}
	var fp strings.Builder
	for _, r := range recipes {
		fp.WriteString(r.Name + "=" + r.Digest() + ":" + string(e.Store.State(r)) + "\n")
	}
	e.mu.Lock()
	before := typeNames(e.recipes)
	changed := fp.String() != e.fingerprint
	e.fingerprint = fp.String()
	e.recipes = recipes
	e.loadErr = msgs
	if changed {
		for _, st := range e.tabs {
			st.selected = "" // choose again, now
			st.NextRun = time.Time{}
		}
	}
	after := typeNames(recipes)
	e.mu.Unlock()
	if before != after && e.onTypes != nil {
		e.onTypes()
	}
	e.Kick()
}

func typeNames(rs []*Recipe) string {
	names := make([]string, 0, len(rs))
	for _, r := range rs {
		names = append(names, r.Event)
	}
	sort.Strings(names)
	return strings.Join(names, ",")
}

// Kick asks for a scheduling pass now (a tab list changed, say).
func (e *Engine) Kick() {
	select {
	case e.kick <- struct{}{}:
	default:
	}
}

// EventTypes lists the event types the known recipes raise.
func (e *Engine) EventTypes() []struct{ Name, Description string } {
	e.mu.Lock()
	defer e.mu.Unlock()
	seen := map[string]bool{}
	var out []struct{ Name, Description string }
	for _, r := range e.recipes {
		if !seen[r.Event] {
			seen[r.Event] = true
			out = append(out, struct{ Name, Description string }{r.Event, r.Description})
		}
	}
	return out
}

// LoadErrors returns recipe files that did not load.
func (e *Engine) LoadErrors() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.loadErr...)
}

// Run schedules until ctx ends. Recipes and approvals are re-read every
// reloadEvery, so a change made with `atr watch` while the daemon runs takes
// effect even if the reload request is missed.
func (e *Engine) Run(ctx context.Context) {
	const reloadEvery = 10 * time.Second
	e.Reload()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	lastReload := e.now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-e.kick:
		}
		if e.now().Sub(lastReload) >= reloadEvery {
			e.Reload()
			lastReload = e.now()
		}
		e.pass(ctx)
	}
}

// pass starts every due run. It never waits for one.
func (e *Engine) pass(ctx context.Context) {
	tabs := e.Tabs.Tabs()
	now := e.now()
	live := map[tabKey]bool{}
	var due []*tabState
	e.mu.Lock()
	for _, t := range tabs {
		if !t.Shared || t.Discarded {
			continue // nothing is watched without the person's consent
		}
		k := tabKey{t.Profile, t.TabID}
		live[k] = true
		st := e.tabs[k]
		if st == nil {
			st = &tabState{TabStatus: TabStatus{Profile: t.Profile, TabID: t.TabID}}
			e.tabs[k] = st
		}
		st.URL = t.URL
		if st.running || !runsNow(st, t.URL, now) {
			continue
		}
		st.running = true
		due = append(due, st)
	}
	for k := range e.tabs {
		if !live[k] {
			delete(e.tabs, k)
		}
	}
	recipes := e.recipes
	e.mu.Unlock()

	for _, st := range due {
		tab := findTab(tabs, st.Profile, st.TabID)
		go e.run(ctx, st, tab, recipes)
	}
}

// runsNow reports whether a tab is due. A tab that moved to another URL is
// read again before its interval is up, so a new page is picked up promptly,
// but not while it is backing off and not more than once per MinInterval: a
// page that rewrites its URL in a loop must not get itself read every tick.
func runsNow(st *tabState, url string, now time.Time) bool {
	if !now.Before(st.NextRun) {
		return true
	}
	if st.selected == stripFragment(url) || st.Failures > 0 {
		return false
	}
	return !now.Before(st.LastRun.Add(MinInterval))
}

func findTab(tabs []extension.Tab, profile string, id int) extension.Tab {
	for _, t := range tabs {
		if t.Profile == profile && t.TabID == id {
			return t
		}
	}
	return extension.Tab{}
}

func stripFragment(u string) string {
	if i := strings.IndexByte(u, '#'); i >= 0 {
		return u[:i]
	}
	return u
}

func (e *Engine) interval(r *Recipe) time.Duration {
	d, _ := r.IntervalDuration()
	if e.Floor > 0 && r.Interval != "" {
		if raw, err := time.ParseDuration(r.Interval); err == nil {
			d = max(raw, e.Floor)
		}
	}
	return d
}

// run does one reading of one tab and records the outcome.
func (e *Engine) run(ctx context.Context, st *tabState, tab extension.Tab, recipes []*Recipe) {
	timeout := e.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	e.mu.Lock()
	// A refused watcher is chosen again each time, so approving another one
	// for the page takes effect without the page having to change.
	needSelect := st.selected != stripFragment(tab.URL) || st.recipe == nil || st.Status == StatusRefused
	e.mu.Unlock()

	var recipe *Recipe
	var status, detail string
	if needSelect {
		recipe, status, detail = e.choose(ctx, tab, recipes)
	} else {
		e.mu.Lock()
		recipe = st.recipe
		e.mu.Unlock()
	}

	finish := func(fn func()) {
		e.mu.Lock()
		defer e.mu.Unlock()
		st.running = false
		fn()
	}

	if recipe == nil {
		finish(func() {
			st.recipe, st.prev, st.Watcher, st.Digest = nil, nil, "", ""
			st.selected = stripFragment(tab.URL)
			st.Status, st.Detail = status, detail
			st.NextRun = e.now().Add(MinInterval)
		})
		return
	}
	if needSelect {
		e.mu.Lock()
		if st.recipe == nil || st.recipe.Name != recipe.Name || st.recipe.Digest() != recipe.Digest() {
			st.prev = nil // a different watcher starts from a new baseline
			st.Events, st.Readings, st.Failures = 0, 0, 0
		}
		st.recipe = recipe
		st.selected = stripFragment(tab.URL)
		st.Watcher, st.Digest = recipe.Name, recipe.Digest()
		e.mu.Unlock()
	}

	// Approval is checked on every run, against the digest of the recipe
	// about to run: an unapproved or edited watcher never reads the page.
	if state := e.Store.State(recipe); state != Approved {
		finish(func() {
			st.prev = nil
			st.Status = StatusRefused
			st.Detail = fmt.Sprintf("%s (%s); review it with `atr watch show %s`, then `atr watch approve %s`", state, recipe.Digest()[:19], recipe.Name, recipe.Name)
			st.NextRun = e.now().Add(MinInterval)
		})
		return
	}

	snapshot, err := e.Tabs.Extract(ctx, tab.Profile, tab.TabID, recipe.Spec())
	if err == nil {
		err = landmarksPresent(snapshot, recipe.Match.Landmarks)
	}
	var out Output
	if err == nil {
		e.mu.Lock()
		prev := st.prev
		e.mu.Unlock()
		out, err = Detect(ctx, recipe.Detect, prev, snapshot, e.Limits)
	}
	if err != nil {
		finish(func() {
			st.Failures++
			st.LastError = err.Error()
			st.Status = StatusBackoff
			if errors.Is(err, errLandmarks) {
				st.Status = StatusDrift
			}
			st.Detail = ""
			st.LastRun = e.now()
			st.NextRun = e.now().Add(backoff(e.interval(recipe), st.Failures))
		})
		return
	}

	source := "atr://browser/" + tab.Profile
	for _, em := range out.Events {
		subject := em.Subject
		if subject == "" {
			subject = tab.URL
		}
		id := ""
		if em.Key != "" {
			sum := sha256.Sum256([]byte(tab.Profile + "\x00" + recipe.Name + "\x00" + em.Key))
			id = hex.EncodeToString(sum[:16])
		}
		e.Log.Append(events.Event{
			ID:      id,
			Source:  source,
			Type:    recipe.Event,
			Subject: subject,
			Data:    em.Data,
			Watcher: recipe.Name,
		})
	}
	finish(func() {
		st.prev = snapshot
		st.Failures = 0
		st.LastError = ""
		if status == StatusAmbiguous {
			st.Status, st.Detail = StatusAmbiguous, detail
		} else {
			st.Status, st.Detail = StatusWatching, ""
		}
		st.Readings++
		st.Events += len(out.Events)
		st.Logs = out.Logs
		st.LastRun = e.now()
		st.NextRun = e.now().Add(e.interval(recipe))
	})
}

func backoff(interval time.Duration, failures int) time.Duration {
	d := interval
	for i := 0; i < failures && d < MaxBackoff; i++ {
		d *= 2
	}
	return min(d, MaxBackoff)
}

var errLandmarks = errors.New("the recipe's landmarks are not on the page (page changed, or not loaded)")

func landmarksPresent(snapshot json.RawMessage, landmarks []string) error {
	if len(landmarks) == 0 {
		return nil
	}
	var s struct {
		Landmarks map[string]bool `json:"landmarks"`
	}
	if err := json.Unmarshal(snapshot, &s); err != nil {
		return fmt.Errorf("unreadable snapshot: %w", err)
	}
	for _, l := range landmarks {
		if !s.Landmarks[l] {
			return errLandmarks
		}
	}
	return nil
}

// choose selects a recipe for a tab: the most specific URL match, then
// landmarks, then the tie-breaker, then the name. Selection is deterministic
// without a tie-breaker.
//
// Only approved recipes compete, and only they are ever checked against the
// page: an unapproved one can neither take a tab from an approved one nor get
// a landmark read for it. With no approved match, the first unapproved one by
// name is returned, unread, so the status can say what to approve.
func (e *Engine) choose(ctx context.Context, tab extension.Tab, recipes []*Recipe) (*Recipe, string, string) {
	var approved []*Recipe
	for _, r := range recipes {
		if e.Store.State(r) == Approved {
			approved = append(approved, r)
		}
	}
	cands := Choose(approved, tab.URL)
	if len(cands) == 0 {
		if unapproved := Choose(recipes, tab.URL); len(unapproved) > 0 {
			sort.Slice(unapproved, func(i, j int) bool { return unapproved[i].Name < unapproved[j].Name })
			return unapproved[0], "", ""
		}
		return nil, StatusNoRecipe, ""
	}
	if len(cands) == 1 {
		return cands[0], "", ""
	}

	// Several match the URL equally: keep those whose landmarks are all on
	// the page. This reads only whether selectors match, nothing else.
	var all []string
	for _, r := range cands {
		all = append(all, r.Match.Landmarks...)
	}
	if len(all) > 0 {
		if snap, err := e.Tabs.Extract(ctx, tab.Profile, tab.TabID, LandmarkSpec(all)); err == nil {
			var kept []*Recipe
			for _, r := range cands {
				if landmarksPresent(snap, r.Match.Landmarks) == nil {
					kept = append(kept, r)
				}
			}
			if len(kept) > 0 {
				cands = kept
			}
		}
	}
	if len(cands) == 1 {
		return cands[0], "", ""
	}
	if e.TieBreaker != nil {
		if r, err := e.TieBreaker.Choose(ctx, tab, cands); err == nil && r != nil {
			return r, "", ""
		}
	}
	names := make([]string, len(cands))
	for i, r := range cands {
		names[i] = r.Name
	}
	sort.Strings(names)
	for _, r := range cands {
		if r.Name == names[0] {
			return r, StatusAmbiguous, "also matched: " + strings.Join(names[1:], ", ")
		}
	}
	return nil, StatusNoRecipe, ""
}

// Choose returns the recipes that match a URL most specifically: the
// deterministic first step of selection, before landmarks.
func Choose(recipes []*Recipe, rawURL string) []*Recipe {
	best := 0
	var cands []*Recipe
	for _, r := range recipes {
		score := r.URLScore(rawURL)
		switch {
		case score == 0:
		case score > best:
			best, cands = score, []*Recipe{r}
		case score == best:
			cands = append(cands, r)
		}
	}
	return cands
}

// Status returns every shared tab's state.
func (e *Engine) Status() []TabStatus {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]TabStatus, 0, len(e.tabs))
	for _, st := range e.tabs {
		out = append(out, st.TabStatus)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Profile != out[j].Profile {
			return out[i].Profile < out[j].Profile
		}
		return out[i].TabID < out[j].TabID
	})
	return out
}

// RecipeFor returns the watcher currently chosen for a tab, if any.
func (e *Engine) RecipeFor(profile string, tabID int) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if st := e.tabs[tabKey{profile, tabID}]; st != nil {
		return st.Watcher
	}
	return ""
}

// Recipes returns the recipes as last loaded.
func (e *Engine) Recipes() []*Recipe {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]*Recipe(nil), e.recipes...)
}
