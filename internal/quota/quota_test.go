package quota

import (
	"errors"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
)

const sample = `
defaults: {instances: 2, storage: 20Gi, cpu: "2", memory: 4Gi}
teams:
  paiement: {}
  data: {instances: 1, storage: 10Gi}
`

func use(instances int, storage, cpu, memory string) Usage {
	return Usage{instances, resource.MustParse(storage), resource.MustParse(cpu), resource.MustParse(memory)}
}

func TestDefaultsFillMissingFields(t *testing.T) {
	c, err := Parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	l, _ := c.LimitsOf("data")
	if l.Instances != 1 || l.Storage.String() != "10Gi" || l.CPU.String() != "2" || l.Memory.String() != "4Gi" {
		t.Fatalf("limites inattendues : %+v", l.Map())
	}
	if got := c.TeamNames(); len(got) != 2 || got[0] != "data" {
		t.Fatalf("équipes : %v", got)
	}
}

func TestCheckRefusesEachResource(t *testing.T) {
	c, _ := Parse([]byte(sample))
	used := use(1, "5Gi", "500m", "512Mi")
	cases := map[string]Usage{
		"instances": use(3, "6Gi", "1", "1Gi"),
		"storage":   use(2, "21Gi", "1", "1Gi"),
		"cpu":       use(2, "6Gi", "2500m", "1Gi"),
		"memory":    use(2, "6Gi", "1", "5Gi"),
	}
	for want, wanted := range cases {
		err := c.Check("paiement", used, wanted)
		var e *Exceeded
		if !errors.As(err, &e) || e.Resource != want {
			t.Errorf("%s : attendu un refus sur cette ressource, obtenu %v", want, err)
			continue
		}
		if !strings.Contains(e.Error(), "paiement") || !strings.Contains(e.Error(), e.Limit) {
			t.Errorf("%s : le message doit nommer l'équipe et la limite : %s", want, e.Error())
		}
	}
	if err := c.Check("paiement", used, use(2, "20Gi", "2", "4Gi")); err != nil {
		t.Fatalf("exactement à la limite doit passer : %v", err)
	}
}

func TestShrinkingIsAllowedEvenOverTheLimit(t *testing.T) {
	c, _ := Parse([]byte(sample))
	over := use(2, "40Gi", "2", "4Gi")
	if err := c.Check("paiement", over, use(2, "30Gi", "2", "4Gi")); err != nil {
		t.Fatalf("réduire ne doit jamais être refusé : %v", err)
	}
}

func TestUnknownTeamIsRefused(t *testing.T) {
	c, _ := Parse([]byte(sample))
	if c.Has("inconnue") {
		t.Fatal("équipe non déclarée acceptée")
	}
	if _, err := c.LimitsOf("inconnue"); err == nil {
		t.Fatal("LimitsOf doit refuser une équipe non déclarée")
	}
	if err := c.Check("inconnue", Usage{}, Usage{}); err == nil {
		t.Fatal("Check doit refuser une équipe non déclarée")
	}
}

func TestInvalidFilesAreRefused(t *testing.T) {
	for name, doc := range map[string]string{
		"aucune équipe":    `defaults: {instances: 1, storage: 1Gi, cpu: "1", memory: 1Gi}`,
		"champ inconnu":    "teams:\n  a: {instances: 1, storage: 1Gi, cpu: '1', memory: 1Gi, stockage: 5Gi}",
		"quantité fausse":  "teams:\n  a: {instances: 1, storage: beaucoup, cpu: '1', memory: 1Gi}",
		"limite manquante": "teams:\n  a: {instances: 1, storage: 1Gi}",
		"nom invalide":     "teams:\n  Paiement_1: {instances: 1, storage: 1Gi, cpu: '1', memory: 1Gi}",
		"zéro instance":    "teams:\n  a: {storage: 1Gi, cpu: '1', memory: 1Gi}",
	} {
		if _, err := Parse([]byte(doc)); err == nil {
			t.Errorf("%s : le fichier aurait dû être refusé", name)
		}
	}
	if _, err := Load("/nonexistent/quotas.yaml"); err == nil {
		t.Error("fichier absent accepté")
	}
}

func TestAddAndSub(t *testing.T) {
	a, b := use(1, "5Gi", "500m", "1Gi"), use(1, "3Gi", "250m", "512Mi")
	sum := a.Add(b)
	if sum.Instances != 2 || sum.Storage.String() != "8Gi" || sum.CPU.String() != "750m" {
		t.Fatalf("somme : %v", sum.Map())
	}
	back := sum.Sub(b)
	if back.Storage.Cmp(a.Storage) != 0 || back.Instances != 1 || a.Storage.String() != "5Gi" {
		t.Fatalf("différence : %v", back.Map())
	}
}
