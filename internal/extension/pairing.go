// Package extension connects the ATR browser extension, running in the
// person's own Chrome (or Edge, or Brave), to the browser daemon.
//
// The extension holds a loopback WebSocket to /api/v1/extension/ws. Its first
// message authenticates: either "hello" with the per-profile token it was
// given at pairing, or "pair" with the one-time code `atr extension pair`
// printed. The connection is accepted only from an allowed extension Origin,
// and a token only from the Origin it was paired from. Tokens are stored as
// SHA-256 hashes in a 0600 file under ~/.atr, and can be revoked.
package extension

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"
)

const (
	// CodeLength is the length of a pairing code.
	CodeLength = 8
	// CodeTTL is how long a pairing code is valid.
	CodeTTL = 5 * time.Minute
	// MaxCodeAttempts is how many wrong codes end the current code.
	MaxCodeAttempts = 5
	// IssueWindow and MaxIssues bound how often codes are issued.
	IssueWindow = 10 * time.Minute
	MaxIssues   = 5
	// AttemptWindow and MaxAttemptsPerWindow bound redemption attempts,
	// right or wrong, across codes.
	AttemptWindow        = time.Minute
	MaxAttemptsPerWindow = 10
)

// codeAlphabet leaves out 0/O and 1/I/L, which people misread.
const codeAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"

var (
	ErrNoCode       = errors.New("no pairing code is pending; run `atr extension pair`")
	ErrCodeExpired  = errors.New("the pairing code has expired; run `atr extension pair` again")
	ErrWrongCode    = errors.New("wrong pairing code")
	ErrRateLimited  = errors.New("too many pairing attempts; wait a minute")
	ErrIssueLimited = errors.New("too many pairing codes issued recently; wait a few minutes")
)

// Pairing holds at most one pending code.
type Pairing struct {
	mu       sync.Mutex
	now      func() time.Time
	code     string
	expires  time.Time
	failures int
	issued   []time.Time
	attempts []time.Time
}

// NewPairing returns a pairing with no pending code.
func NewPairing() *Pairing { return &Pairing{now: time.Now} }

// Issue creates a new code, replacing any pending one.
func (p *Pairing) Issue() (string, time.Time, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	p.issued = within(p.issued, now, IssueWindow)
	if len(p.issued) >= MaxIssues {
		return "", time.Time{}, ErrIssueLimited
	}
	code, err := randomCode()
	if err != nil {
		return "", time.Time{}, err
	}
	p.issued = append(p.issued, now)
	p.code = code
	p.expires = now.Add(CodeTTL)
	p.failures = 0
	return code, p.expires, nil
}

// Redeem consumes the pending code if code matches. A code is single use;
// MaxCodeAttempts wrong guesses discard it.
func (p *Pairing) Redeem(code string) error {
	given := normalizeCode(code)
	_, err := p.redeem(func(pending string) bool {
		return subtle.ConstantTimeCompare([]byte(given), []byte(pending)) == 1
	})
	return err
}

// RedeemProof consumes the pending code if proof is the extension's proof of
// it for this handshake (see the handshake in hub.go), and returns the code,
// which the daemon's own proof is made with. The code itself never travels,
// so whatever answers on a mistyped port learns nothing it could use.
func (p *Pairing) RedeemProof(daemonNonce, extNonce, proof string) (string, error) {
	return p.redeem(func(pending string) bool {
		return hmac.Equal([]byte(proof), []byte(pairProof(pending, "client", daemonNonce, extNonce)))
	})
}

func pairProof(code, side, daemonNonce, extNonce string) string {
	m := hmac.New(sha256.New, []byte(code))
	m.Write([]byte("atr-pair-" + side + "|" + daemonNonce + "|" + extNonce))
	return hex.EncodeToString(m.Sum(nil))
}

func (p *Pairing) redeem(matches func(pending string) bool) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	p.attempts = within(p.attempts, now, AttemptWindow)
	if len(p.attempts) >= MaxAttemptsPerWindow {
		return "", ErrRateLimited
	}
	p.attempts = append(p.attempts, now)
	if p.code == "" {
		return "", ErrNoCode
	}
	if !now.Before(p.expires) {
		p.code = ""
		return "", ErrCodeExpired
	}
	if !matches(p.code) {
		p.failures++
		if p.failures >= MaxCodeAttempts {
			p.code = ""
		}
		return "", ErrWrongCode
	}
	code := p.code
	p.code = ""
	return code, nil
}

// Pending reports whether a code is waiting and when it expires.
func (p *Pairing) Pending() (bool, time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.code != "" && p.now().Before(p.expires), p.expires
}

func normalizeCode(code string) string {
	code = strings.ToUpper(code)
	code = strings.NewReplacer("-", "", " ", "").Replace(code)
	return code
}

func randomCode() (string, error) {
	// Rejection sampling keeps the alphabet uniform.
	out := make([]byte, 0, CodeLength)
	buf := make([]byte, 32)
	limit := byte(256 - 256%len(codeAlphabet))
	for len(out) < CodeLength {
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		for _, b := range buf {
			if b < limit && len(out) < CodeLength {
				out = append(out, codeAlphabet[int(b)%len(codeAlphabet)])
			}
		}
	}
	return string(out), nil
}

func within(ts []time.Time, now time.Time, window time.Duration) []time.Time {
	kept := ts[:0]
	for _, t := range ts {
		if now.Sub(t) < window {
			kept = append(kept, t)
		}
	}
	return kept
}
