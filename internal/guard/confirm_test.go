package guard

import (
	"errors"
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func TestTokenIsSingleUse(t *testing.T) {
	c := NewConfirmations(5*time.Minute, nil)
	token, _, err := c.Issue("delete_instance", map[string]any{"team": "a"}, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Redeem(token); err != nil {
		t.Fatalf("premier usage : %v", err)
	}
	if _, err := c.Redeem(token); !errors.Is(err, ErrTokenUnknown) {
		t.Fatalf("second usage : attendu ErrTokenUnknown, obtenu %v", err)
	}
}

func TestTokenExpiresAfterTTL(t *testing.T) {
	ck := &clock{time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)}
	c := NewConfirmations(5*time.Minute, ck.now)
	token, p, _ := c.Issue("delete_instance", nil, "alice")
	if got := p.Expires.Sub(ck.t); got != 5*time.Minute {
		t.Fatalf("durée de vie : %v", got)
	}
	ck.t = ck.t.Add(5 * time.Minute)
	if _, err := c.Redeem(token); !errors.Is(err, ErrTokenExpired) {
		t.Fatalf("attendu ErrTokenExpired, obtenu %v", err)
	}
	if _, err := c.Redeem(token); !errors.Is(err, ErrTokenUnknown) {
		t.Fatalf("un jeton expiré ne doit pas resservir : %v", err)
	}
}

func TestTokenIsRandomAndNotStoredInClear(t *testing.T) {
	c := NewConfirmations(time.Minute, nil)
	seen := map[string]bool{}
	for range 50 {
		token, _, _ := c.Issue("x", nil, "a")
		if len(token) != 64 || seen[token] {
			t.Fatalf("jeton faible ou répété : %q", token)
		}
		seen[token] = true
		if _, clear := c.pending[token]; clear {
			t.Fatal("le jeton est gardé en clair")
		}
	}
	if c.Count() != 50 {
		t.Fatalf("en attente : %d", c.Count())
	}
}

func TestTokenIsBoundToStoredArguments(t *testing.T) {
	c := NewConfirmations(time.Minute, nil)
	args := map[string]any{"team": "paiement", "instance": "a"}
	token, _, _ := c.Issue("delete_instance", args, "alice")
	args["instance"] = "b" // the caller changes its mind after the plan
	p, _ := c.Redeem(token)
	if p.Args["instance"] != "a" || p.Tool != "delete_instance" || p.Actor != "alice" {
		t.Fatalf("le jeton doit rendre l'action d'origine : %+v", p)
	}
	if p.Fingerprint != Fingerprint("delete_instance", map[string]any{"team": "paiement", "instance": "a"}) {
		t.Fatal("empreinte instable")
	}
	if Fingerprint("delete_instance", args) == p.Fingerprint {
		t.Fatal("deux actions différentes ont la même empreinte")
	}
}

func TestExpiredTokensAreSwept(t *testing.T) {
	ck := &clock{time.Now()}
	c := NewConfirmations(time.Minute, ck.now)
	c.Issue("x", nil, "a")
	ck.t = ck.t.Add(3 * time.Minute)
	if c.Count() != 0 {
		t.Fatal("un jeton expiré depuis longtemps est encore compté")
	}
}
