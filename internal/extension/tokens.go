package extension

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// TokensFileName is the token store under ~/.atr.
const TokensFileName = "extension-tokens.json"

// Profile is one paired browser profile. The token itself is never stored,
// only its SHA-256.
type Profile struct {
	Name      string    `json:"name"`
	Origin    string    `json:"origin"`
	TokenHash string    `json:"token_sha256"`
	CreatedAt time.Time `json:"created_at"`
	LastSeen  time.Time `json:"last_seen,omitempty"`
}

// Store persists paired profiles at mode 0600.
//
// More than one process writes the file: every daemon (one per port) and the
// CLI when no daemon is running. Each change is a read, modify and write, so
// it is done under a lock on a sibling file that other processes honour too;
// without it a daemon recording a connection could write back a profile that
// another process had just revoked.
type Store struct {
	mu   sync.Mutex
	path string
}

// locked runs fn holding the store's lock in this process and across
// processes.
func (s *Store) locked(fn func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("creating state directory: %w", err)
	}
	f, err := os.OpenFile(s.path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("opening the token store lock: %w", err)
	}
	defer f.Close()
	if err := lockFile(f); err != nil {
		return fmt.Errorf("locking the token store: %w", err)
	}
	defer func() { _ = unlockFile(f) }()
	return fn()
}

// NewStore returns a store backed by path.
func NewStore(path string) *Store { return &Store{path: path} }

// DefaultTokensPath is ~/.atr/extension-tokens.json.
func DefaultTokensPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("finding home directory: %w", err)
	}
	return filepath.Join(home, ".atr", TokensFileName), nil
}

var ErrBadToken = errors.New("unknown or revoked token")

func (s *Store) load() ([]Profile, error) {
	data, err := os.ReadFile(s.path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", s.path, err)
	}
	var ps []Profile
	if err := json.Unmarshal(data, &ps); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", s.path, err)
	}
	return ps, nil
}

func (s *Store) save(ps []Profile) error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("creating state directory: %w", err)
	}
	data, err := json.MarshalIndent(ps, "", "  ")
	if err != nil {
		return err
	}
	// A temporary file of its own, so that a crash midway never leaves a
	// half-written store behind.
	tmp, err := os.CreateTemp(filepath.Dir(s.path), TokensFileName+".*.tmp")
	if err != nil {
		return fmt.Errorf("writing token store: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("writing token store: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("writing token store: %w", err)
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.path)
}

// List returns the paired profiles, by name.
func (s *Store) List() ([]Profile, error) {
	var ps []Profile
	err := s.locked(func() (err error) {
		ps, err = s.load()
		return err
	})
	sort.Slice(ps, func(i, j int) bool { return ps[i].Name < ps[j].Name })
	return ps, err
}

var nameUnsafe = regexp.MustCompile(`[^a-z0-9._-]+`)

// ProfileName turns a label into a profile name usable in atr://browser/<name>.
func ProfileName(label string) string {
	n := nameUnsafe.ReplaceAllString(strings.ToLower(strings.TrimSpace(label)), "-")
	n = strings.Trim(n, "-.")
	if len(n) > 40 {
		n = n[:40]
	}
	if n == "" {
		n = "default"
	}
	return n
}

// Add pairs a new profile and returns it with its token. A name already in
// use gets a numeric suffix.
func (s *Store) Add(label, origin string) (p Profile, token string, err error) {
	err = s.locked(func() error {
		p, token, err = s.add(label, origin)
		return err
	})
	return p, token, err
}

func (s *Store) add(label, origin string) (Profile, string, error) {
	ps, err := s.load()
	if err != nil {
		return Profile{}, "", err
	}
	base := ProfileName(label)
	name := base
	for i := 2; ; i++ {
		taken := false
		for _, p := range ps {
			if p.Name == name {
				taken = true
				break
			}
		}
		if !taken {
			break
		}
		name = fmt.Sprintf("%s-%d", base, i)
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return Profile{}, "", err
	}
	token := "atrx_" + base64.RawURLEncoding.EncodeToString(raw)
	p := Profile{Name: name, Origin: origin, TokenHash: hashToken(token), CreatedAt: time.Now().UTC()}
	if err := s.save(append(ps, p)); err != nil {
		return Profile{}, "", err
	}
	return p, token, nil
}

// Verify returns the profile a token belongs to, provided the connection
// comes from the Origin the token was paired from.
func (s *Store) Verify(token, origin string) (Profile, error) {
	return s.VerifyHash(hashToken(token), origin)
}

// VerifyHash is Verify for a token known only by its SHA-256, as the
// extension proves it (see the handshake in hub.go).
func (s *Store) VerifyHash(h, origin string) (found Profile, err error) {
	err = s.locked(func() error {
		ps, err := s.load()
		if err != nil {
			return err
		}
		for i, p := range ps {
			if subtle.ConstantTimeCompare([]byte(p.TokenHash), []byte(h)) == 1 {
				if p.Origin != origin {
					return ErrBadToken
				}
				ps[i].LastSeen = time.Now().UTC()
				_ = s.save(ps)
				found = ps[i]
				return nil
			}
		}
		return ErrBadToken
	})
	return found, err
}

// Lookup returns the token hash of a profile that is paired from origin, for
// the handshake. It reports false for anything else.
func (s *Store) Lookup(name, origin string) (string, bool) {
	ps, err := s.List()
	if err != nil {
		return "", false
	}
	for _, p := range ps {
		if p.Name == name && p.Origin == origin {
			return p.TokenHash, true
		}
	}
	return "", false
}

// Revoke removes a profile. It reports whether one was removed.
func (s *Store) Revoke(name string) (removed bool, err error) {
	err = s.locked(func() error {
		removed, err = s.revoke(name)
		return err
	})
	return removed, err
}

func (s *Store) revoke(name string) (bool, error) {
	ps, err := s.load()
	if err != nil {
		return false, err
	}
	kept := ps[:0]
	removed := false
	for _, p := range ps {
		if p.Name == name {
			removed = true
			continue
		}
		kept = append(kept, p)
	}
	if !removed {
		return false, nil
	}
	return true, s.save(kept)
}

func hashToken(t string) string {
	sum := sha256.Sum256([]byte(t))
	return hex.EncodeToString(sum[:])
}
