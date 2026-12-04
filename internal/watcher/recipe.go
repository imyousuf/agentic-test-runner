// Package watcher runs browser watchers: recipes that say which tabs they
// apply to, what to read from the page, and a pure detect function that turns
// two readings into events.
//
// The reading (the extract spec) is declarative and is carried out by fixed
// code in the extension, in an isolated world. The detect function is
// JavaScript run in a goja runtime that has nothing but a small read-only
// watch.* library (see sandbox.go): no page, no network, no files, and none
// of testscript's atr.* library. A watcher runs only while the SHA-256 digest
// of its whole recipe is approved (see store.go).
package watcher

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"golang.org/x/net/publicsuffix"
	"net/url"
	"regexp"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

const (
	// DefaultInterval is a watcher's interval when its recipe names none.
	DefaultInterval = 30 * time.Second
	// MinInterval is the floor: a recipe asking for less gets this.
	MinInterval = 10 * time.Second
	// MaxBackoff caps the wait after repeated failures.
	MaxBackoff = 15 * time.Minute

	maxFields     = 32
	maxItemLimit  = 200
	maxSelector   = 500
	maxDetectSize = 64 << 10
	maxTextLen    = 2000
)

// Recipe is one watcher definition. Built-in recipes and agent-written
// watchers share this format.
type Recipe struct {
	Name        string  `yaml:"name" json:"name"`
	Version     int     `yaml:"version,omitempty" json:"version,omitempty"`
	Description string  `yaml:"description,omitempty" json:"description,omitempty"`
	Event       string  `yaml:"event" json:"event"`
	Match       Match   `yaml:"match" json:"match"`
	Interval    string  `yaml:"interval,omitempty" json:"interval,omitempty"`
	Extract     Extract `yaml:"extract" json:"extract"`
	Detect      string  `yaml:"detect" json:"detect"`

	// Builtin marks a recipe shipped inside ATR. It is not part of the
	// digest: approval binds the content, not where it came from.
	Builtin bool `yaml:"-" json:"-"`
	// Source is the recipe text as written, shown at approval.
	Source string `yaml:"-" json:"-"`
}

// Match selects tabs by URL, then by landmarks present in the page.
type Match struct {
	// Hosts are exact hosts, or "*.example.com" for any subdomain.
	Hosts []string `yaml:"hosts" json:"hosts"`
	// PathPrefixes narrow the path; empty means any path.
	PathPrefixes []string `yaml:"path_prefixes,omitempty" json:"path_prefixes,omitempty"`
	// Landmarks are CSS selectors that must all be present. They break ties
	// between recipes matching the same URL, and their absence on a tab
	// the recipe matched is reported as drift.
	Landmarks []string `yaml:"landmarks,omitempty" json:"landmarks,omitempty"`
}

// Extract is what the extension reads from a page.
type Extract struct {
	// Fields are read once per page.
	Fields map[string]Field `yaml:"fields,omitempty" json:"fields,omitempty"`
	// Items are read once per element matching Items.Selector.
	Items *Items `yaml:"items,omitempty" json:"items,omitempty"`
}

// Items reads a list.
type Items struct {
	Selector string           `yaml:"selector" json:"selector"`
	Limit    int              `yaml:"limit,omitempty" json:"limit,omitempty"`
	Fields   map[string]Field `yaml:"fields" json:"fields"`
}

// Field reads one value. With no Selector it reads the item itself.
// Matches makes it a boolean: does the element itself match that selector.
// Exists makes it a boolean: is there such an element. Attr reads an
// attribute (an href is made absolute); otherwise it reads the element's
// text, whitespace collapsed and cut to Max characters (default 200).
type Field struct {
	Selector string `yaml:"selector,omitempty" json:"selector,omitempty"`
	Matches  string `yaml:"matches,omitempty" json:"matches,omitempty"`
	Attr     string `yaml:"attr,omitempty" json:"attr,omitempty"`
	Exists   bool   `yaml:"exists,omitempty" json:"exists,omitempty"`
	Max      int    `yaml:"max,omitempty" json:"max,omitempty"`
}

var (
	namePattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)
	eventPattern = regexp.MustCompile(`^[a-z0-9]+(\.[a-z0-9_]+)+$`)
	attrPattern  = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_:-]{0,63}$`)
	fieldPattern = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]{0,63}$`)
)

// Parse reads a recipe from YAML (JSON is YAML too) and validates it.
func Parse(data []byte) (*Recipe, error) {
	var r Recipe
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	if err := dec.Decode(&r); err != nil {
		return nil, fmt.Errorf("parsing recipe: %w", err)
	}
	if err := r.Validate(); err != nil {
		return nil, err
	}
	r.Source = string(data)
	return &r, nil
}

// Validate checks a recipe's shape and bounds.
func (r *Recipe) Validate() error {
	if !namePattern.MatchString(r.Name) {
		return fmt.Errorf("recipe name %q: use lowercase letters, digits, '.', '_' or '-'", r.Name)
	}
	if !eventPattern.MatchString(r.Event) || !strings.HasPrefix(r.Event, "browser.") {
		return fmt.Errorf("recipe %s: event %q must look like browser.<site>.<what>", r.Name, r.Event)
	}
	if r.Event == "browser.all" {
		return fmt.Errorf("recipe %s: browser.all is reserved", r.Name)
	}
	if len(r.Match.Hosts) == 0 {
		return fmt.Errorf("recipe %s: match.hosts is required", r.Name)
	}
	for _, h := range r.Match.Hosts {
		if h == "" || strings.ContainsAny(h, "/:") || strings.Count(h, "*") > 1 || (strings.Contains(h, "*") && !strings.HasPrefix(h, "*.")) {
			return fmt.Errorf("recipe %s: bad host %q", r.Name, h)
		}
		// A wildcard must stay inside one site: *.google.com, never *.com
		// or *.co.uk, which would match every site under a public suffix.
		if rest, ok := strings.CutPrefix(h, "*."); ok {
			if ps, _ := publicsuffix.PublicSuffix(rest); ps == rest {
				return fmt.Errorf("recipe %s: host %q matches every site under %s; name the site", r.Name, h, rest)
			}
		}
	}
	for _, p := range r.Match.PathPrefixes {
		if !strings.HasPrefix(p, "/") {
			return fmt.Errorf("recipe %s: path prefix %q must start with /", r.Name, p)
		}
	}
	for _, l := range r.Match.Landmarks {
		if err := checkSelector(l); err != nil {
			return fmt.Errorf("recipe %s: landmark: %w", r.Name, err)
		}
	}
	if _, err := r.IntervalDuration(); err != nil {
		return fmt.Errorf("recipe %s: %w", r.Name, err)
	}
	if err := checkFields(r.Extract.Fields, false); err != nil {
		return fmt.Errorf("recipe %s: extract.fields: %w", r.Name, err)
	}
	if it := r.Extract.Items; it != nil {
		if err := checkSelector(it.Selector); err != nil || it.Selector == "" {
			return fmt.Errorf("recipe %s: extract.items.selector is required and must be a CSS selector", r.Name)
		}
		if it.Limit < 0 || it.Limit > maxItemLimit {
			return fmt.Errorf("recipe %s: extract.items.limit must be 0..%d", r.Name, maxItemLimit)
		}
		if err := checkFields(it.Fields, true); err != nil {
			return fmt.Errorf("recipe %s: extract.items.fields: %w", r.Name, err)
		}
	}
	if len(r.Extract.Fields) == 0 && r.Extract.Items == nil {
		return fmt.Errorf("recipe %s: extract reads nothing", r.Name)
	}
	if strings.TrimSpace(r.Detect) == "" || len(r.Detect) > maxDetectSize {
		return fmt.Errorf("recipe %s: detect must define function detect(prev, snapshot), under 64 KiB", r.Name)
	}
	return nil
}

func checkSelector(s string) error {
	if len(s) > maxSelector {
		return fmt.Errorf("selector longer than %d characters", maxSelector)
	}
	return nil
}

func checkFields(fields map[string]Field, inItem bool) error {
	if len(fields) > maxFields {
		return fmt.Errorf("more than %d fields", maxFields)
	}
	for name, f := range fields {
		if !fieldPattern.MatchString(name) {
			return fmt.Errorf("bad field name %q", name)
		}
		if err := checkSelector(f.Selector); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if err := checkSelector(f.Matches); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if f.Selector == "" && !inItem {
			return fmt.Errorf("%s: a page field needs a selector", name)
		}
		if f.Attr != "" && !attrPattern.MatchString(f.Attr) {
			return fmt.Errorf("%s: bad attribute %q", name, f.Attr)
		}
		if f.Max < 0 || f.Max > maxTextLen {
			return fmt.Errorf("%s: max must be 0..%d", name, maxTextLen)
		}
	}
	return nil
}

// IntervalDuration returns the recipe's interval, raised to MinInterval.
func (r *Recipe) IntervalDuration() (time.Duration, error) {
	if r.Interval == "" {
		return DefaultInterval, nil
	}
	d, err := time.ParseDuration(r.Interval)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("interval %q is not a duration", r.Interval)
	}
	return max(d, MinInterval), nil
}

// Digest is the SHA-256 of the recipe's canonical JSON: every field that
// decides what is read and what is raised. Any edit changes it.
func (r *Recipe) Digest() string {
	b, _ := json.Marshal(r) // map keys marshal sorted: canonical
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Spec is the extract request sent to the extension.
func (r *Recipe) Spec() json.RawMessage {
	b, _ := json.Marshal(struct {
		Landmarks []string         `json:"landmarks,omitempty"`
		Fields    map[string]Field `json:"fields,omitempty"`
		Items     *Items           `json:"items,omitempty"`
	}{r.Match.Landmarks, r.Extract.Fields, r.Extract.Items})
	return b
}

// LandmarkSpec asks the extension for landmarks only.
func LandmarkSpec(landmarks []string) json.RawMessage {
	b, _ := json.Marshal(map[string]any{"landmarks": landmarks})
	return b
}

// URLScore says how well the recipe's URL rules match u: 0 is no match, and
// a higher score is a more specific match (an exact host beats a wildcard,
// a longer path prefix beats a shorter one).
func (r *Recipe) URLScore(raw string) int {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return 0
	}
	host := strings.ToLower(u.Hostname())
	hostScore := 0
	for _, h := range r.Match.Hosts {
		h = strings.ToLower(h)
		switch {
		case h == host:
			hostScore = max(hostScore, 2)
		case strings.HasPrefix(h, "*.") && (strings.HasSuffix(host, h[1:]) || host == h[2:]):
			hostScore = max(hostScore, 1)
		}
	}
	if hostScore == 0 {
		return 0
	}
	if len(r.Match.PathPrefixes) == 0 {
		return hostScore * 1000
	}
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	best := -1
	for _, p := range r.Match.PathPrefixes {
		if strings.HasPrefix(path, p) && len(p) > best {
			best = len(p)
		}
	}
	if best < 0 {
		return 0
	}
	return hostScore*1000 + 1 + best
}
