package guard

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"time"
)

// Outcomes written in the audit log.
const (
	OutcomeOK      = "ok"      // done
	OutcomePlan    = "plan"    // plan returned, waiting for a confirmation
	OutcomeDryRun  = "dry_run" // validated, not written (DRY_RUN=true)
	OutcomeRefused = "refused" // stopped by a guardrail, a quota or a validation
	OutcomeError   = "error"   // the cluster or the service failed
)

// Entry is one line of the audit log.
type Entry struct {
	ID          string         `json:"id"`
	Time        string         `json:"time"`
	Actor       string         `json:"actor"`
	Team        string         `json:"team,omitempty"`
	Tool        string         `json:"tool"`
	Args        map[string]any `json:"args"`
	Outcome     string         `json:"outcome"`
	Code        string         `json:"code,omitempty"`
	Error       string         `json:"error,omitempty"`
	Confirmed   bool           `json:"confirmed,omitempty"`
	Fingerprint string         `json:"fingerprint,omitempty"`
	// Before is the state read just before a write.
	Before     map[string]any `json:"before,omitempty"`
	DurationMs int64          `json:"duration_ms"`
}

// Audit writes one JSON line per action and keeps the last ones in memory.
type Audit struct {
	mu   sync.Mutex
	outs []io.Writer
	last []Entry
	keep int
	now  func() time.Time
}

// NewAudit builds a log that writes to every given writer.
func NewAudit(now func() time.Time, outs ...io.Writer) *Audit {
	if now == nil {
		now = time.Now
	}
	return &Audit{outs: outs, keep: 500, now: now}
}

// sensitive lists the argument names whose value never reaches the log.
var sensitive = []string{"token", "password", "passwd", "secret_value", "api_key"}

// Redact returns a copy of the arguments without any sensitive value.
// The service generates passwords itself and never takes one as argument,
// so this is a second barrier, not the first.
func Redact(args map[string]any) map[string]any {
	out := make(map[string]any, len(args))
	for k, v := range args {
		lower := strings.ToLower(k)
		hidden := false
		for _, s := range sensitive {
			if strings.Contains(lower, s) {
				hidden = true
			}
		}
		if hidden {
			out[k] = "[masqué]"
			continue
		}
		if nested, ok := v.(map[string]any); ok {
			out[k] = Redact(nested)
			continue
		}
		out[k] = v
	}
	return out
}

// Record stamps, redacts, writes and returns the entry identifier.
func (a *Audit) Record(e Entry) string {
	raw := make([]byte, 6)
	_, _ = rand.Read(raw)
	e.ID = hex.EncodeToString(raw)
	e.Time = a.now().UTC().Format(time.RFC3339)
	e.Args = Redact(e.Args)

	line, err := json.Marshal(e)
	a.mu.Lock()
	defer a.mu.Unlock()
	if err == nil {
		line = append(line, '\n')
		for _, w := range a.outs {
			_, _ = w.Write(line)
		}
	}
	a.last = append(a.last, e)
	if len(a.last) > a.keep {
		a.last = a.last[len(a.last)-a.keep:]
	}
	return e.ID
}

// Last returns up to limit entries, oldest first. An empty team means all.
func (a *Audit) Last(limit int, team string) []Entry {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []Entry
	for _, e := range a.last {
		if team == "" || e.Team == team {
			out = append(out, e)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}
