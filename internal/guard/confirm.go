// Package guard holds two guardrails that do not depend on Kubernetes:
// the confirmation tokens and the audit log.
package guard

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"
	"time"
)

// Errors returned when a token cannot be redeemed.
var (
	ErrTokenUnknown = errors.New("jeton inconnu ou déjà utilisé")
	ErrTokenExpired = errors.New("jeton expiré")
)

// Pending is an action waiting for a human confirmation.
// It is kept on the server: the token only points to it.
type Pending struct {
	Tool        string
	Args        map[string]any
	Actor       string
	Fingerprint string
	Expires     time.Time
}

// Confirmations stores pending actions. A token is random, redeemable
// once, and valid for a limited time. Only its SHA-256 is kept, so a dump
// of the store does not reveal a usable token.
type Confirmations struct {
	mu      sync.Mutex
	ttl     time.Duration
	now     func() time.Time
	pending map[string]Pending
}

// NewConfirmations builds a store. now may be nil (real clock).
func NewConfirmations(ttl time.Duration, now func() time.Time) *Confirmations {
	if now == nil {
		now = time.Now
	}
	return &Confirmations{ttl: ttl, now: now, pending: map[string]Pending{}}
}

// Fingerprint is a short, stable digest of an action and its arguments.
// It is shown in the plan and written in the audit log, so a human can
// match a confirmation to the plan it executes.
func Fingerprint(tool string, args map[string]any) string {
	raw, _ := json.Marshal(struct {
		Tool string         `json:"tool"`
		Args map[string]any `json:"args"`
	}{tool, args})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

func digest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Issue stores an action and returns the token that will release it.
func (c *Confirmations) Issue(tool string, args map[string]any, actor string) (token string, p Pending, err error) {
	raw := make([]byte, 32)
	if _, err = rand.Read(raw); err != nil {
		return "", Pending{}, err
	}
	token = hex.EncodeToString(raw)
	p = Pending{
		Tool:        tool,
		Args:        copyArgs(args),
		Actor:       actor,
		Fingerprint: Fingerprint(tool, args),
		Expires:     c.now().Add(c.ttl),
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sweep()
	c.pending[digest(token)] = p
	return token, p, nil
}

// Redeem returns the stored action and forgets the token, whatever the
// outcome: a token never works twice.
func (c *Confirmations) Redeem(token string) (Pending, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	k := digest(token)
	p, ok := c.pending[k]
	if !ok {
		return Pending{}, ErrTokenUnknown
	}
	delete(c.pending, k)
	if !c.now().Before(p.Expires) {
		return Pending{}, ErrTokenExpired
	}
	return p, nil
}

// Count returns the number of actions still waiting.
func (c *Confirmations) Count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sweep()
	return len(c.pending)
}

// TTL returns the lifetime of a token.
func (c *Confirmations) TTL() time.Duration { return c.ttl }

// sweep drops tokens expired for more than one lifetime. An expired token
// is kept a little while so that its user gets "expired", not "unknown".
func (c *Confirmations) sweep() {
	limit := c.now().Add(-c.ttl)
	for k, p := range c.pending {
		if p.Expires.Before(limit) {
			delete(c.pending, k)
		}
	}
}

func copyArgs(args map[string]any) map[string]any {
	out := make(map[string]any, len(args))
	for k, v := range args {
		out[k] = v
	}
	return out
}
