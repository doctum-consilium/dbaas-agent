package agent

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/doctum-consilium/dbaas-agent/internal/core"
)

// Mock is a fake language model. It picks tools with fixed rules on French
// keywords: the same request always gives the same plan. It makes the
// tests deterministic and lets the demo run without a GPU. It does not
// reason: a request outside its rules is refused, not guessed.
type Mock struct{}

var (
	teamRe     = regexp.MustCompile(`[ée]quipe\s+([a-z][a-z0-9-]*)`)
	instanceRe = regexp.MustCompile(`instance\s+([a-z][a-z0-9-]*)`)
	userRe     = regexp.MustCompile(`utilisateur\s+([a-z_][a-z0-9_]*)`)
	databaseRe = regexp.MustCompile(`base\s+(?:nommée|appelée|de données)\s+([a-z_][a-z0-9_]*)`)
	memoryRe   = regexp.MustCompile(`(\d+)\s*(go|gi|mo|mi)\s+de\s+(?:m[ée]moire|ram)`)
	storageRe  = regexp.MustCompile(`(\d+)\s*(?:go|gi|gb)\b`)
	cpuRe      = regexp.MustCompile(`(\d+(?:[.,]\d+)?)\s*(?:v?cpu|c[œo]urs?)`)
	replicasRe = regexp.MustCompile(`(\d+)\s*(?:serveurs?|r[ée]plicas?)`)
	archiveRe  = regexp.MustCompile(`archive\s+([a-z][a-z0-9-]*)`)
	targetRe   = regexp.MustCompile(`(?:vers|dans|sous le nom)\s+(?:l'instance\s+|une instance\s+)?([a-z][a-z0-9-]*)`)
)

// stopwords are words that follow "instance" or "utilisateur" without
// being a name.
var stopwords = map[string]bool{"de": true, "du": true, "des": true, "pour": true, "et": true, "avec": true, "en": true, "postgres": true, "postgresql": true, "a": true, "est": true}

func find(re *regexp.Regexp, q string) string {
	for _, m := range re.FindAllStringSubmatch(q, -1) {
		if !stopwords[m[1]] {
			return m[1]
		}
	}
	return ""
}

func hasAny(q string, words ...string) bool {
	for _, w := range words {
		if strings.Contains(q, w) {
			return true
		}
	}
	return false
}

// Plan implements Planner.
func (Mock) Plan(_ context.Context, request string, _ []core.ToolSpec) (*Plan, error) {
	q := strings.ToLower(request)

	team := find(teamRe, q)
	user := find(userRe, q)
	database := find(databaseRe, q)
	instance := find(instanceRe, q)
	explicitInstance := instance != ""

	// Memory first, then removed from the text: "2 Go de mémoire" must
	// not be read as a disk size.
	sizing := map[string]any{}
	if m := memoryRe.FindStringSubmatch(q); m != nil {
		unit := map[string]string{"go": "Gi", "gi": "Gi", "mo": "Mi", "mi": "Mi"}[m[2]]
		sizing["memory"] = m[1] + unit
		q = strings.Replace(q, m[0], " ", 1)
	}
	if m := storageRe.FindStringSubmatch(q); m != nil {
		sizing["storage"] = m[1] + "Gi"
	}
	if m := cpuRe.FindStringSubmatch(q); m != nil {
		sizing["cpu"] = strings.Replace(m[1], ",", ".", 1)
	}
	if m := replicasRe.FindStringSubmatch(q); m != nil {
		var n int
		fmt.Sscan(m[1], &n)
		sizing["replicas"] = float64(n)
	}

	if hasAny(q, "journal", "audit") {
		args := map[string]any{}
		if team != "" {
			args["team"] = team
		}
		return one("read_audit_log", args, "Lire les dernières actions tracées."), nil
	}
	if team == "" {
		return nil, fmt.Errorf("demande incomplète : précisez l'équipe, par exemple « pour l'équipe paiement »")
	}
	if instance == "" {
		// Convention of the demo: an unnamed instance is "<team>-db".
		instance = team + "-db"
	}
	on := func(extra map[string]any) map[string]any {
		args := map[string]any{"team": team, "instance": instance}
		for k, v := range extra {
			args[k] = v
		}
		return args
	}

	switch {
	case hasAny(q, "supprim", "efface", "détrui"):
		switch {
		case user != "":
			return one("delete_user", on(map[string]any{"user": user}), "Supprimer l'utilisateur demandé."), nil
		case database != "":
			return one("delete_database", on(map[string]any{"database": database}), "Supprimer la base demandée."), nil
		default:
			return one("delete_instance", on(nil), "Supprimer l'instance demandée."), nil
		}

	case hasAny(q, "restaur"):
		target := find(targetRe, q)
		if target == "" || target == instance {
			target = instance + "-restauree"
		}
		args := map[string]any{"team": team, "source_instance": instance, "instance": target}
		if v, ok := sizing["storage"]; ok {
			args["storage"] = v
		}
		if archive := find(archiveRe, q); archive != "" {
			args["source_archive"] = archive
		}
		return one("restore_instance", args, "Restaurer la dernière sauvegarde dans une nouvelle instance."), nil

	case hasAny(q, "sauvegarde", "backup"):
		if hasAny(q, "liste", "quelles", "montre", "état", "etat") {
			return one("list_backups", on(nil), "Lister les sauvegardes de l'instance."), nil
		}
		return one("backup_instance", on(nil), "Lancer une sauvegarde de l'instance."), nil

	case hasAny(q, "agrandi", "redimensionn", "augmente", "réduis", "reduis", "passe "):
		if len(sizing) == 0 {
			return nil, fmt.Errorf("demande incomplète : précisez la ressource à changer, par exemple « 10 Go », « 2 serveurs » ou « 1 cpu »")
		}
		return one("resize_instance", on(sizing), "Changer les ressources de l'instance."), nil

	case hasAny(q, "quota"):
		return one("get_quota", map[string]any{"team": team}, "Lire le quota et la consommation de l'équipe."), nil

	case hasAny(q, "état", "etat", "statut", "décris", "decris", "détail") || (explicitInstance && hasAny(q, "montre", "affiche")):
		return one("get_instance", on(nil), "Décrire l'instance."), nil

	case hasAny(q, "liste", "quelles", "montre", "affiche"):
		return one("list_instances", map[string]any{"team": team}, "Lister les instances de l'équipe."), nil

	case hasAny(q, "crée", "créer", "cree", "creer", "ajoute", "je veux", "il me faut", "une base", "nouvelle"):
		plan := &Plan{}
		// "ajoute un utilisateur à l'instance X": no new instance.
		newInstance := !(explicitInstance && sizing["storage"] == nil && (user != "" || database != ""))
		if newInstance {
			if sizing["storage"] == nil {
				sizing["storage"] = "1Gi"
			}
			plan.Steps = append(plan.Steps, Step{"create_instance", on(sizing), "Créer l'instance PostgreSQL de l'équipe."})
		}
		if user != "" {
			plan.Steps = append(plan.Steps, Step{"create_user", on(map[string]any{"user": user}), "Créer l'utilisateur ; son mot de passe ira dans un Secret."})
		}
		if database == "" && user != "" && newInstance {
			// A new instance with a user gets a database named after
			// the team, owned by that user.
			database = strings.ReplaceAll(team, "-", "_")
		}
		if database != "" {
			if user == "" {
				return nil, fmt.Errorf("demande incomplète : une base a besoin d'un propriétaire, par exemple « avec un utilisateur app »")
			}
			plan.Steps = append(plan.Steps, Step{"create_database", on(map[string]any{"database": database, "owner": user}), "Créer la base, possédée par cet utilisateur."})
		}
		return plan, nil
	}
	return nil, fmt.Errorf("demande non comprise par le faux LLM (LLM_MODE=mock). Exemples : « une base Postgres de 5 Go pour l'équipe paiement avec un utilisateur app », « supprime l'instance paiement-db de l'équipe paiement », « quel est le quota de l'équipe data ? »")
}

func one(tool string, args map[string]any, why string) *Plan {
	return &Plan{Steps: []Step{{Tool: tool, Args: args, Why: why}}}
}
