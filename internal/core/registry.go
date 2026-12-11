package core

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
)

// Level says what a tool may do to the cluster.
type Level string

const (
	// LevelRead tools never write.
	LevelRead Level = "lecture"
	// LevelWrite tools write after a server-side dry run.
	LevelWrite Level = "écriture"
	// LevelDestructive tools return a plan and a token; nothing is written
	// before the token comes back through confirm_action.
	LevelDestructive Level = "destructive"
	// LevelConfirm is the level of confirm_action itself.
	LevelConfirm Level = "confirmation"
)

// ConfirmTool is the name of the tool that redeems a confirmation token.
const ConfirmTool = "confirm_action"

// Format constrains the value of a parameter.
type Format string

const (
	FormatName       Format = "name"       // Kubernetes name: team, instance
	FormatIdentifier Format = "identifier" // PostgreSQL identifier: database, user
	FormatQuantity   Format = "quantity"   // Kubernetes quantity: 5Gi, 500m
	FormatTime       Format = "time"       // RFC 3339 instant
	FormatFree       Format = ""
)

// Param describes one argument of a tool.
type Param struct {
	Name        string `json:"name"`
	Type        string `json:"type"` // string, integer or boolean
	Format      Format `json:"format,omitempty"`
	Required    bool   `json:"required"`
	Description string `json:"description"`
}

// ToolSpec is the public description of a tool: what the API lists, what
// MCP exposes, and what the agent validates a plan against.
type ToolSpec struct {
	Name        string  `json:"name"`
	Description string  `json:"description"`
	Level       Level   `json:"level"`
	Params      []Param `json:"params"`
	// Unavailable says why this installation refuses the tool. Empty when
	// the tool works.
	Unavailable string `json:"unavailable,omitempty"`
}

// tool is a registry entry: a spec and the code behind it.
// Exactly one of read and prepare is set (confirm_action has neither).
type tool struct {
	ToolSpec
	// needsBackups marks the tools that need an object store.
	needsBackups bool
	read         func(ctx context.Context, s *Service, a Args) (map[string]any, error)
	prepare      func(ctx context.Context, s *Service, a Args) (*action, error)
}

// Args are validated arguments.
type Args map[string]any

// String returns a string argument, or "" when absent.
func (a Args) String(name string) string {
	v, _ := a[name].(string)
	return v
}

// Int returns an integer argument and whether it was given.
func (a Args) Int(name string) (int64, bool) {
	switch v := a[name].(type) {
	case int64:
		return v, true
	case int:
		return int64(v), true
	case float64:
		return int64(v), true
	}
	return 0, false
}

// Has tells whether the argument was given.
func (a Args) Has(name string) bool {
	_, ok := a[name]
	return ok
}

var (
	nameRe       = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)
	identifierRe = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)
)

// reserved names belong to PostgreSQL, to the operator or to the service.
var reserved = map[string]bool{
	"postgres": true, "template0": true, "template1": true,
	"streaming_replica": true, "cnpg_pooler_pgbouncer": true,
	BootstrapName: true,
}

// SchemaOf returns the JSON Schema of a tool's arguments.
// additionalProperties is false: an unknown argument is an error.
func SchemaOf(spec ToolSpec) map[string]any {
	props := map[string]any{}
	required := []string{}
	for _, p := range spec.Params {
		props[p.Name] = map[string]any{"type": p.Type, "description": p.Description}
		if p.Required {
			required = append(required, p.Name)
		}
	}
	return map[string]any{
		"type":                 "object",
		"properties":           props,
		"required":             required,
		"additionalProperties": false,
	}
}

// ValidateArgs checks raw arguments against a tool's parameters and
// returns them normalised. The server and the agent both call it: a plan
// written by a language model is held to the same rules as an API call.
func ValidateArgs(spec ToolSpec, raw map[string]any) (Args, error) {
	known := map[string]Param{}
	for _, p := range spec.Params {
		known[p.Name] = p
	}
	var unknown []string
	for name := range raw {
		if _, ok := known[name]; !ok {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return nil, refuse(CodeInvalidArguments, "argument inconnu pour %s : %s", spec.Name, strings.Join(unknown, ", "))
	}
	out := Args{}
	for _, p := range spec.Params {
		v, given := raw[p.Name]
		if !given || v == nil {
			if p.Required {
				return nil, refuse(CodeInvalidArguments, "argument manquant pour %s : %s", spec.Name, p.Name)
			}
			continue
		}
		clean, err := validateValue(p, v)
		if err != nil {
			return nil, refuse(CodeInvalidArguments, "argument « %s » invalide pour %s : %s", p.Name, spec.Name, err.Error())
		}
		out[p.Name] = clean
	}
	return out, nil
}

func validateValue(p Param, v any) (any, error) {
	switch p.Type {
	case "integer":
		var n float64
		switch x := v.(type) {
		case float64:
			n = x
		case int:
			n = float64(x)
		case int64:
			n = float64(x)
		default:
			return nil, fmt.Errorf("un entier est attendu")
		}
		if n != math.Trunc(n) || n < 0 || n > 1e6 {
			return nil, fmt.Errorf("un entier positif est attendu")
		}
		return int64(n), nil
	case "boolean":
		b, ok := v.(bool)
		if !ok {
			return nil, fmt.Errorf("true ou false est attendu")
		}
		return b, nil
	}
	s, ok := v.(string)
	if !ok {
		return nil, fmt.Errorf("une chaîne est attendue")
	}
	switch p.Format {
	case FormatName:
		if !nameRe.MatchString(s) {
			return nil, fmt.Errorf("minuscules, chiffres et tirets, 40 caractères au plus, une lettre en premier")
		}
	case FormatIdentifier:
		if !identifierRe.MatchString(s) {
			return nil, fmt.Errorf("minuscules, chiffres et soulignés, une lettre en premier")
		}
		if reserved[s] || strings.HasPrefix(s, "pg_") || strings.HasPrefix(s, "cnpg_") {
			return nil, fmt.Errorf("« %s » est un nom réservé", s)
		}
	case FormatQuantity:
		q, err := resource.ParseQuantity(s)
		if err != nil || q.Sign() <= 0 {
			return nil, fmt.Errorf("quantité Kubernetes attendue, par exemple 5Gi ou 500m")
		}
	case FormatTime:
		if _, err := time.Parse(time.RFC3339, s); err != nil {
			return nil, fmt.Errorf("date RFC 3339 attendue, par exemple 2026-12-10T08:00:00Z")
		}
	default:
		if len(s) > 512 {
			return nil, fmt.Errorf("512 caractères au plus")
		}
	}
	return s, nil
}

// Shared parameters.
var (
	pTeam     = Param{"team", "string", FormatName, true, "Nom de l'équipe. Son namespace est team-<nom>."}
	pInstance = Param{"instance", "string", FormatName, true, "Nom de l'instance PostgreSQL."}
)

// registry is the allowlist. A tool that is not in this list cannot be
// listed, exposed through MCP, routed by the HTTP API, planned by the
// agent, or executed. There is no other place to add one.
func registry() []tool {
	return []tool{
		{
			ToolSpec: ToolSpec{Name: "list_instances", Description: "Liste les instances PostgreSQL d'une équipe, avec leur état et leurs ressources.", Level: LevelRead,
				Params: []Param{pTeam}},
			read: listInstances,
		},
		{
			ToolSpec: ToolSpec{Name: "get_instance", Description: "Décrit une instance : état, ressources, bases, utilisateurs et nom des Secrets d'accès. Ne rend jamais un mot de passe.", Level: LevelRead,
				Params: []Param{pTeam, pInstance}},
			read: getInstance,
		},
		{
			ToolSpec: ToolSpec{Name: "get_quota", Description: "Rend le quota d'une équipe, sa consommation actuelle, et les plafonds d'une instance fixés par la plateforme.", Level: LevelRead,
				Params: []Param{pTeam}},
			read: getQuota,
		},
		{
			ToolSpec: ToolSpec{Name: "list_backups", Description: "Liste les sauvegardes d'une instance.", Level: LevelRead,
				Params: []Param{pTeam, pInstance}},
			read: listBackups, needsBackups: true,
		},
		{
			ToolSpec: ToolSpec{Name: "read_audit_log", Description: "Rend les dernières lignes du journal d'audit.", Level: LevelRead,
				Params: []Param{
					{"team", "string", FormatName, false, "Ne garder que les lignes de cette équipe."},
					{"limit", "integer", FormatFree, false, "Nombre de lignes, 20 par défaut, 200 au plus."},
				}},
			read: readAuditLog,
		},
		{
			ToolSpec: ToolSpec{Name: "create_instance", Description: "Crée une instance PostgreSQL pour une équipe, dans la limite de son quota.", Level: LevelWrite,
				Params: []Param{pTeam, pInstance,
					{"storage", "string", FormatQuantity, true, "Taille du disque de chaque serveur, par exemple 5Gi."},
					{"cpu", "string", FormatQuantity, false, "CPU de chaque serveur, par exemple 500m. Défaut et maximum : fixés par la plateforme, voir get_quota."},
					{"memory", "string", FormatQuantity, false, "Mémoire de chaque serveur, par exemple 512Mi. Défaut et maximum : fixés par la plateforme, voir get_quota."},
					{"replicas", "integer", FormatFree, false, "Nombre de serveurs PostgreSQL de l'instance (1 primaire + des secondaires). Défaut : 1. Maximum : fixé par la plateforme, voir get_quota."},
				}},
			prepare: createInstance,
		},
		{
			ToolSpec: ToolSpec{Name: "create_user", Description: "Crée un utilisateur PostgreSQL. Le mot de passe est généré et rangé dans un Secret Kubernetes : seul le nom du Secret est rendu.", Level: LevelWrite,
				Params: []Param{pTeam, pInstance,
					{"user", "string", FormatIdentifier, true, "Nom de l'utilisateur PostgreSQL."},
				}},
			prepare: createUser,
		},
		{
			ToolSpec: ToolSpec{Name: "create_database", Description: "Crée une base dans une instance, possédée par un utilisateur existant.", Level: LevelWrite,
				Params: []Param{pTeam, pInstance,
					{"database", "string", FormatIdentifier, true, "Nom de la base."},
					{"owner", "string", FormatIdentifier, true, "Utilisateur propriétaire, déjà créé par create_user."},
				}},
			prepare: createDatabase,
		},
		{
			ToolSpec: ToolSpec{Name: "backup_instance", Description: "Lance une sauvegarde de l'instance vers le stockage objet.", Level: LevelWrite,
				Params: []Param{pTeam, pInstance}},
			prepare: backupInstance, needsBackups: true,
		},
		{
			ToolSpec: ToolSpec{Name: "resize_instance", Description: "Change les ressources d'une instance : CPU, mémoire, nombre de serveurs, taille du disque. Agrandir le disque est irréversible et demande une confirmation.", Level: LevelWrite,
				Params: []Param{pTeam, pInstance,
					{"storage", "string", FormatQuantity, false, "Nouvelle taille du disque. Ne peut que grandir."},
					{"cpu", "string", FormatQuantity, false, "Nouveau CPU de chaque serveur."},
					{"memory", "string", FormatQuantity, false, "Nouvelle mémoire de chaque serveur."},
					{"replicas", "integer", FormatFree, false, "Nouveau nombre de serveurs PostgreSQL (1 primaire + des secondaires)."},
				}},
			prepare: resizeInstance,
		},
		{
			ToolSpec: ToolSpec{Name: "restore_instance", Description: "Restaure une sauvegarde dans une NOUVELLE instance. L'instance d'origine n'est pas modifiée. Demande une confirmation.", Level: LevelDestructive,
				Params: []Param{pTeam,
					{"source_instance", "string", FormatName, true, "Instance dont on restaure les sauvegardes. Elle peut avoir été supprimée."},
					{"instance", "string", FormatName, true, "Nom de la nouvelle instance."},
					{"source_archive", "string", FormatName, false, "Nom de l'archive à restaurer. Obligatoire si l'instance d'origine n'existe plus : le plan de suppression le donne, le journal d'audit le garde."},
					{"storage", "string", FormatQuantity, false, "Taille du disque. Obligatoire si l'instance d'origine n'existe plus."},
					{"cpu", "string", FormatQuantity, false, "CPU de chaque serveur."},
					{"memory", "string", FormatQuantity, false, "Mémoire de chaque serveur."},
					{"replicas", "integer", FormatFree, false, "Nombre de serveurs PostgreSQL."},
					{"target_time", "string", FormatTime, false, "Instant à retrouver (RFC 3339). Défaut : le plus récent possible."},
				}},
			prepare: restoreInstance, needsBackups: true,
		},
		{
			ToolSpec: ToolSpec{Name: "delete_database", Description: "Supprime une base et ses données. Demande une confirmation.", Level: LevelDestructive,
				Params: []Param{pTeam, pInstance,
					{"database", "string", FormatIdentifier, true, "Nom de la base."},
				}},
			prepare: deleteDatabase,
		},
		{
			ToolSpec: ToolSpec{Name: "delete_user", Description: "Supprime un utilisateur PostgreSQL. Demande une confirmation.", Level: LevelDestructive,
				Params: []Param{pTeam, pInstance,
					{"user", "string", FormatIdentifier, true, "Nom de l'utilisateur."},
				}},
			prepare: deleteUser,
		},
		{
			ToolSpec: ToolSpec{Name: "delete_instance", Description: "Supprime une instance, ses bases et ses disques. Ne s'annule que par la restauration d'une sauvegarde. Demande une confirmation.", Level: LevelDestructive,
				Params: []Param{pTeam, pInstance}},
			prepare: deleteInstance,
		},
		{
			ToolSpec: ToolSpec{Name: ConfirmTool, Description: "Exécute une action déjà montrée sous forme de plan. Réservé à l'humain : le jeton vient du plan qu'il a lu.", Level: LevelConfirm,
				Params: []Param{
					{"token", "string", FormatFree, true, "Jeton rendu avec le plan. Usage unique, valable 5 minutes."},
				}},
		},
	}
}
