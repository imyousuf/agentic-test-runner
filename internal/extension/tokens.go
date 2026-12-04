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
type Store struct {
	mu   sync.Mutex
	path string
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
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("writing token store: %w", err)
	}
	// WriteFile keeps the mode of an existing file; insist on 0600.
	if err := os.Chmod(tmp, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// List returns the paired profiles, by name.
func (s *Store) List() ([]Profile, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ps, err := s.load()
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
func (s *Store) Add(label, origin string) (Profile, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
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
	s.mu.Lock()
	defer s.mu.Unlock()
	ps, err := s.load()
	if err != nil {
		return Profile{}, err
	}
	h := hashToken(token)
	for i, p := range ps {
		if subtle.ConstantTimeCompare([]byte(p.TokenHash), []byte(h)) == 1 {
			if p.Origin != origin {
				return Profile{}, ErrBadToken
			}
			ps[i].LastSeen = time.Now().UTC()
			_ = s.save(ps)
			return ps[i], nil
		}
	}
	return Profile{}, ErrBadToken
}

// Revoke removes a profile. It reports whether one was removed.
func (s *Store) Revoke(name string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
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
