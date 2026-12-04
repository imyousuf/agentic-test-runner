package watcher

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

//go:embed builtin/*.yaml
var builtinFS embed.FS

// Builtins returns the recipes shipped inside ATR.
func Builtins() ([]*Recipe, error) {
	entries, err := builtinFS.ReadDir("builtin")
	if err != nil {
		return nil, err
	}
	var out []*Recipe
	for _, e := range entries {
		data, err := builtinFS.ReadFile("builtin/" + e.Name())
		if err != nil {
			return nil, err
		}
		r, err := Parse(data)
		if err != nil {
			return nil, fmt.Errorf("built-in %s: %w", e.Name(), err)
		}
		r.Builtin = true
		out = append(out, r)
	}
	return out, nil
}

// approvalsFile records approved digests, by watcher name.
const approvalsFile = "approvals.json"

// Approval is one recorded approval.
type Approval struct {
	Digest     string    `json:"digest"`
	ApprovedAt time.Time `json:"approved_at"`
}

// Store keeps agent- or owner-added watchers as <name>.yaml in Dir, and the
// approvals of every watcher (built-in or added) in Dir/approvals.json. Both
// are 0600 in a 0700 directory.
type Store struct {
	Dir string
	mu  sync.Mutex
}

// DefaultDir is ~/.atr/watchers.
func DefaultDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("finding home directory: %w", err)
	}
	return filepath.Join(home, ".atr", "watchers"), nil
}

// NewStore returns a store in dir.
func NewStore(dir string) *Store { return &Store{Dir: dir} }

// All returns built-in and added recipes by name. A file that does not parse
// is reported in errs and skipped.
func (s *Store) All() (recipes []*Recipe, errs []error) {
	b, err := Builtins()
	if err != nil {
		errs = append(errs, err)
	}
	recipes = append(recipes, b...)
	builtin := map[string]bool{}
	for _, r := range b {
		builtin[r.Name] = true
	}
	files, _ := filepath.Glob(filepath.Join(s.Dir, "*.yaml"))
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		r, err := Parse(data)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", filepath.Base(f), err))
			continue
		}
		if builtin[r.Name] || strings.TrimSuffix(filepath.Base(f), ".yaml") != r.Name {
			errs = append(errs, fmt.Errorf("%s: name %q does not match the file or shadows a built-in", filepath.Base(f), r.Name))
			continue
		}
		recipes = append(recipes, r)
	}
	sort.Slice(recipes, func(i, j int) bool { return recipes[i].Name < recipes[j].Name })
	return recipes, errs
}

// Get returns one recipe by name.
func (s *Store) Get(name string) (*Recipe, error) {
	all, _ := s.All()
	for _, r := range all {
		if r.Name == name {
			return r, nil
		}
	}
	return nil, fmt.Errorf("no watcher named %q", name)
}

// Add installs a recipe file. Replacing an existing watcher is allowed; its
// digest changes, so it stops running until approved again.
func (s *Store) Add(data []byte) (*Recipe, error) {
	r, err := Parse(data)
	if err != nil {
		return nil, err
	}
	b, err := Builtins()
	if err != nil {
		return nil, err
	}
	for _, br := range b {
		if br.Name == r.Name {
			return nil, fmt.Errorf("%q is a built-in recipe; give the watcher another name", r.Name)
		}
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(s.Dir, r.Name+".yaml")
	if err := writePrivate(path, data); err != nil {
		return nil, err
	}
	return r, nil
}

// Remove deletes an added watcher and its approval.
func (s *Store) Remove(name string) error {
	if !namePattern.MatchString(name) {
		return fmt.Errorf("bad watcher name %q", name)
	}
	b, _ := Builtins()
	for _, br := range b {
		if br.Name == name {
			return fmt.Errorf("%q is built in and cannot be removed; `atr watch revoke %s` stops it", name, name)
		}
	}
	err := os.Remove(filepath.Join(s.Dir, name+".yaml"))
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("no added watcher named %q", name)
	}
	if err != nil {
		return err
	}
	return s.Revoke(name)
}

func (s *Store) approvals() (map[string]Approval, error) {
	data, err := os.ReadFile(filepath.Join(s.Dir, approvalsFile))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]Approval{}, nil
	}
	if err != nil {
		return nil, err
	}
	m := map[string]Approval{}
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", approvalsFile, err)
	}
	return m, nil
}

func (s *Store) saveApprovals(m map[string]Approval) error {
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return writePrivate(filepath.Join(s.Dir, approvalsFile), data)
}

// ErrDigestMismatch means the watcher changed after it was shown.
var ErrDigestMismatch = errors.New("the watcher's digest is not the one approved; show it again")

// Approve records digest for name. digest must be the watcher's current
// digest: an approval binds exactly the code that was shown.
func (s *Store) Approve(name, digest string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.Get(name)
	if err != nil {
		return err
	}
	if r.Digest() != digest {
		return ErrDigestMismatch
	}
	m, err := s.approvals()
	if err != nil {
		return err
	}
	m[name] = Approval{Digest: digest, ApprovedAt: time.Now().UTC()}
	return s.saveApprovals(m)
}

// Revoke withdraws an approval.
func (s *Store) Revoke(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.approvals()
	if err != nil {
		return err
	}
	if _, ok := m[name]; !ok {
		return nil
	}
	delete(m, name)
	return s.saveApprovals(m)
}

// ApprovalState is whether a watcher may run.
type ApprovalState string

const (
	Approved   ApprovalState = "approved"
	Unapproved ApprovalState = "not approved"
	Changed    ApprovalState = "changed since approval"
)

// State reports whether r may run: only when its current digest is the one
// approved.
func (s *Store) State(r *Recipe) ApprovalState {
	m, err := s.approvals()
	if err != nil {
		return Unapproved
	}
	a, ok := m[r.Name]
	switch {
	case !ok:
		return Unapproved
	case a.Digest != r.Digest():
		return Changed
	}
	return Approved
}

func writePrivate(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
