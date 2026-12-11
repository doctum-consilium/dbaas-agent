// Package quota holds the limits of each team and checks a request
// against them. A team that is not declared here does not exist for the
// service: the quota file is also the list of teams it may serve.
package quota

import (
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"
	"sigs.k8s.io/yaml"
)

// Limits is what one team may consume in total.
// Quantities use the Kubernetes notation: "20Gi", "500m", "4".
type Limits struct {
	Instances int    `json:"instances"`
	Storage   string `json:"storage"`
	CPU       string `json:"cpu"`
	Memory    string `json:"memory"`
}

// Config is the content of the quota file.
type Config struct {
	// Defaults fills the fields a team leaves empty.
	Defaults Limits            `json:"defaults"`
	Teams    map[string]Limits `json:"teams"`
	// TeamMembers maps a user to the teams they may act for. "*" means
	// every team. Empty: the service does not restrict users to teams.
	TeamMembers map[string][]string `json:"team_members"`
}

// AllTeams is the wildcard of TeamMembers.
const AllTeams = "*"

// Usage is a consumption, current or requested.
type Usage struct {
	Instances int
	Storage   resource.Quantity
	CPU       resource.Quantity
	Memory    resource.Quantity
}

// Add returns the sum of two usages.
func (u Usage) Add(o Usage) Usage {
	out := Usage{Instances: u.Instances + o.Instances, Storage: u.Storage.DeepCopy(), CPU: u.CPU.DeepCopy(), Memory: u.Memory.DeepCopy()}
	out.Storage.Add(o.Storage)
	out.CPU.Add(o.CPU)
	out.Memory.Add(o.Memory)
	return out
}

// Sub returns u minus o.
func (u Usage) Sub(o Usage) Usage {
	out := Usage{Instances: u.Instances - o.Instances, Storage: u.Storage.DeepCopy(), CPU: u.CPU.DeepCopy(), Memory: u.Memory.DeepCopy()}
	out.Storage.Sub(o.Storage)
	out.CPU.Sub(o.CPU)
	out.Memory.Sub(o.Memory)
	return out
}

// Map renders a usage for a JSON answer.
func (u Usage) Map() map[string]any {
	return map[string]any{
		"instances": int64(u.Instances),
		"storage":   u.Storage.String(),
		"cpu":       u.CPU.String(),
		"memory":    u.Memory.String(),
	}
}

// Exceeded is the refusal returned when a request goes over a limit.
type Exceeded struct {
	Team     string
	Resource string // instances, storage, cpu or memory
	Limit    string
	Used     string
	Asked    string
}

func (e *Exceeded) Error() string {
	return fmt.Sprintf("quota dépassé pour l'équipe « %s » : %s demandé %s, déjà utilisé %s, limite %s",
		e.Team, label[e.Resource], e.Asked, e.Used, e.Limit)
}

var label = map[string]string{
	"instances": "nombre d'instances",
	"storage":   "stockage",
	"cpu":       "CPU",
	"memory":    "mémoire",
}

var teamName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,39}$`)

// Load reads and validates a quota file.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("fichier de quotas illisible : %w", err)
	}
	return Parse(raw)
}

// Parse validates a quota document. Unknown fields are refused, so a typo
// cannot silently remove a limit.
func Parse(raw []byte) (*Config, error) {
	var c Config
	if err := yaml.UnmarshalStrict(raw, &c); err != nil {
		return nil, fmt.Errorf("quotas invalides : %w", err)
	}
	if len(c.Teams) == 0 {
		return nil, fmt.Errorf("quotas invalides : aucune équipe déclarée")
	}
	for name := range c.Teams {
		if !teamName.MatchString(name) {
			return nil, fmt.Errorf("quotas invalides : nom d'équipe « %s » (minuscules, chiffres, tirets)", name)
		}
		if _, err := c.limits(name); err != nil {
			return nil, err
		}
	}
	members := make(map[string][]string, len(c.TeamMembers))
	for user, teams := range c.TeamMembers {
		key := strings.ToLower(strings.TrimSpace(user))
		if key == "" || len(teams) == 0 {
			return nil, fmt.Errorf("quotas invalides : team_members, utilisateur « %s » sans nom ou sans équipe", user)
		}
		if _, twice := members[key]; twice {
			return nil, fmt.Errorf("quotas invalides : team_members, utilisateur « %s » déclaré deux fois", key)
		}
		for _, team := range teams {
			if team != AllTeams && !c.Has(team) {
				return nil, fmt.Errorf("quotas invalides : team_members, « %s » cite l'équipe non déclarée « %s »", user, team)
			}
		}
		members[key] = teams
	}
	c.TeamMembers = members
	return &c, nil
}

// Restricted tells whether users are bound to teams.
func (c *Config) Restricted() bool { return len(c.TeamMembers) > 0 }

// Allows tells whether the user may act for the team. Pass AllTeams to ask
// whether the user may act across teams. Without team_members, everyone may.
func (c *Config) Allows(user, team string) bool {
	if !c.Restricted() {
		return true
	}
	for _, t := range c.TeamMembers[strings.ToLower(strings.TrimSpace(user))] {
		if t == AllTeams || t == team {
			return true
		}
	}
	return false
}

// Kubernetes names of the limits a team namespace must carry.
const (
	HardCPU       = "limits.cpu"
	HardMemory    = "limits.memory"
	HardStorage   = "requests.storage"
	HardInstances = "count/clusters.postgresql.cnpg.io"
)

// Hard renders the limits of a team as the "hard" section of a Kubernetes
// ResourceQuota. With it in the team namespace, the limit holds even
// against someone who goes around the service.
func (c *Config) Hard(team string) (map[string]string, error) {
	l, err := c.LimitsOf(team)
	if err != nil {
		return nil, err
	}
	return map[string]string{
		HardCPU:       l.CPU.String(),
		HardMemory:    l.Memory.String(),
		HardStorage:   l.Storage.String(),
		HardInstances: fmt.Sprint(l.Instances),
	}, nil
}

// TeamNames returns the declared teams, sorted.
func (c *Config) TeamNames() []string {
	names := make([]string, 0, len(c.Teams))
	for n := range c.Teams {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Has tells whether the team is declared.
func (c *Config) Has(team string) bool {
	_, ok := c.Teams[team]
	return ok
}

// LimitsOf returns the limits of a team, defaults applied.
func (c *Config) LimitsOf(team string) (Usage, error) {
	if !c.Has(team) {
		return Usage{}, fmt.Errorf("équipe inconnue : %s", team)
	}
	return c.limits(team)
}

func (c *Config) limits(team string) (Usage, error) {
	l := c.Teams[team]
	if l.Instances == 0 {
		l.Instances = c.Defaults.Instances
	}
	if l.Storage == "" {
		l.Storage = c.Defaults.Storage
	}
	if l.CPU == "" {
		l.CPU = c.Defaults.CPU
	}
	if l.Memory == "" {
		l.Memory = c.Defaults.Memory
	}
	if l.Instances <= 0 {
		return Usage{}, fmt.Errorf("quotas invalides : équipe « %s » sans limite d'instances", team)
	}
	u := Usage{Instances: l.Instances}
	for _, f := range []struct {
		name  string
		value string
		into  *resource.Quantity
	}{{"storage", l.Storage, &u.Storage}, {"cpu", l.CPU, &u.CPU}, {"memory", l.Memory, &u.Memory}} {
		if f.value == "" {
			return Usage{}, fmt.Errorf("quotas invalides : équipe « %s » sans limite « %s »", team, f.name)
		}
		q, err := resource.ParseQuantity(f.value)
		if err != nil || q.Sign() <= 0 {
			return Usage{}, fmt.Errorf("quotas invalides : équipe « %s », %s = « %s »", team, f.name, f.value)
		}
		*f.into = q
	}
	return u, nil
}

// Check refuses when the usage after the request would exceed a limit.
// used is the current consumption, wanted is the consumption after the
// request. Only a resource that grows is checked: shrinking is always
// allowed, even for a team already over its limit.
func (c *Config) Check(team string, used, wanted Usage) error {
	limit, err := c.LimitsOf(team)
	if err != nil {
		return err
	}
	if wanted.Instances > used.Instances && wanted.Instances > limit.Instances {
		return &Exceeded{team, "instances", fmt.Sprint(limit.Instances), fmt.Sprint(used.Instances), fmt.Sprint(wanted.Instances - used.Instances)}
	}
	for _, f := range []struct {
		name                string
		limit, used, wanted resource.Quantity
	}{
		{"storage", limit.Storage, used.Storage, wanted.Storage},
		{"cpu", limit.CPU, used.CPU, wanted.CPU},
		{"memory", limit.Memory, used.Memory, wanted.Memory},
	} {
		if f.wanted.Cmp(f.used) > 0 && f.wanted.Cmp(f.limit) > 0 {
			asked := f.wanted.DeepCopy()
			asked.Sub(f.used)
			return &Exceeded{team, f.name, f.limit.String(), f.used.String(), asked.String()}
		}
	}
	return nil
}
