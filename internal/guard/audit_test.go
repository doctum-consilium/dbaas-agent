package guard

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestAuditWritesOneJSONLinePerEntry(t *testing.T) {
	var a, b bytes.Buffer
	audit := NewAudit(nil, &a, &b)
	id := audit.Record(Entry{Actor: "alice", Team: "paiement", Tool: "create_instance", Args: map[string]any{"team": "paiement"}, Outcome: OutcomeOK})
	audit.Record(Entry{Actor: "bob", Team: "data", Tool: "get_quota", Outcome: OutcomeOK})
	lines := strings.Split(strings.TrimSpace(a.String()), "\n")
	if len(lines) != 2 || a.String() != b.String() {
		t.Fatalf("attendu 2 lignes identiques dans chaque sortie : %q", a.String())
	}
	var e Entry
	if err := json.Unmarshal([]byte(lines[0]), &e); err != nil {
		t.Fatal(err)
	}
	if e.ID != id || e.Actor != "alice" || e.Team != "paiement" || e.Tool != "create_instance" || e.Outcome != OutcomeOK || e.Time == "" {
		t.Fatalf("ligne incomplète : %+v", e)
	}
	if got := audit.Last(10, "data"); len(got) != 1 || got[0].Actor != "bob" {
		t.Fatalf("filtre par équipe : %+v", got)
	}
	if got := audit.Last(1, ""); len(got) != 1 || got[0].Actor != "bob" {
		t.Fatalf("limite : %+v", got)
	}
}

func TestAuditRedactsSensitiveArguments(t *testing.T) {
	var out bytes.Buffer
	audit := NewAudit(nil, &out)
	audit.Record(Entry{Tool: "confirm_action", Args: map[string]any{
		"token": "f00d", "Password": "hunter2", "nested": map[string]any{"api_key": "sk-1"}, "team": "paiement",
	}})
	for _, leak := range []string{"f00d", "hunter2", "sk-1"} {
		if strings.Contains(out.String(), leak) {
			t.Fatalf("valeur sensible dans le journal : %s", out.String())
		}
	}
	if !strings.Contains(out.String(), `"team":"paiement"`) {
		t.Fatal("un argument ordinaire a disparu")
	}
}

func TestAuditKeepsOnlyTheLastEntries(t *testing.T) {
	audit := NewAudit(nil)
	audit.keep = 3
	for range 5 {
		audit.Record(Entry{Tool: "x"})
	}
	if len(audit.Last(0, "")) != 3 {
		t.Fatal("la mémoire du journal n'est pas bornée")
	}
}
