package core

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/doctum-consilium/dbaas-agent/internal/cluster"
	"github.com/doctum-consilium/dbaas-agent/internal/quota"
)

const (
	// ManagedLabel marks the objects created by the service. It refuses to
	// touch a Cluster that does not carry it.
	ManagedLabel = "app.kubernetes.io/managed-by"
	ManagedValue = "dbaas-agent"
	TeamLabel    = "dbaas-agent/team"
	// InstanceLabel links a Database or a Secret to its instance.
	InstanceLabel = "dbaas-agent/instance"
	// ArchiveLabel links a Backup to the archive it was written to. Backup
	// objects outlive their instance: without it, a new instance would
	// list the backups of a deleted instance of the same name.
	ArchiveLabel = "dbaas-agent/archive"

	// BootstrapName is the technical database and role the operator creates
	// at first start. Teams get their own through create_user and
	// create_database, so the name is reserved.
	BootstrapName = "dbaas_admin"

	phaseHealthy = "Cluster in healthy state"
)

// Namespace returns the namespace of a team.
func Namespace(team string) string { return "team-" + team }

// sizing is the resources of one instance.
type sizing struct {
	replicas int64
	storage  resource.Quantity
	cpu      resource.Quantity
	memory   resource.Quantity
}

func (z sizing) usage() quota.Usage {
	u := quota.Usage{Instances: 1, Storage: z.storage.DeepCopy(), CPU: z.cpu.DeepCopy(), Memory: z.memory.DeepCopy()}
	u.Storage.Mul(z.replicas)
	u.CPU.Mul(z.replicas)
	u.Memory.Mul(z.replicas)
	return u
}

func (z sizing) asMap() map[string]any {
	return map[string]any{
		"replicas": z.replicas,
		"storage":  z.storage.String(),
		"cpu":      z.cpu.String(),
		"memory":   z.memory.String(),
	}
}

func str(o cluster.Object, path ...string) string {
	v, _, _ := unstructured.NestedString(o, path...)
	return v
}

func quantity(o cluster.Object, path ...string) resource.Quantity {
	q, err := resource.ParseQuantity(str(o, path...))
	if err != nil {
		return resource.Quantity{}
	}
	return q
}

// sizingOf reads the size of an instance. CPU and memory are the limits:
// what a server can consume, and so what the quota counts. A Cluster
// written by hand with requests only is counted by its requests.
func sizingOf(o cluster.Object) sizing {
	n, _, _ := unstructured.NestedInt64(o, "spec", "instances")
	z := sizing{
		replicas: n,
		storage:  quantity(o, "spec", "storage", "size"),
		cpu:      quantity(o, "spec", "resources", "limits", "cpu"),
		memory:   quantity(o, "spec", "resources", "limits", "memory"),
	}
	if z.cpu.IsZero() {
		z.cpu = quantity(o, "spec", "resources", "requests", "cpu")
	}
	if z.memory.IsZero() {
		z.memory = quantity(o, "spec", "resources", "requests", "memory")
	}
	return z
}

// setSizing writes the size of an instance, and the PostgreSQL settings
// that follow from its memory.
func (s *Service) setSizing(o cluster.Object, z sizing) {
	p := s.opts.Platform
	_ = unstructured.SetNestedField(o, z.replicas, "spec", "instances")
	_ = unstructured.SetNestedField(o, z.storage.String(), "spec", "storage", "size")
	_ = unstructured.SetNestedMap(o, p.resources(z), "spec", "resources")
	params, _, _ := unstructured.NestedStringMap(o, "spec", "postgresql", "parameters")
	if params == nil {
		params = map[string]string{}
	}
	for k, v := range p.postgresParameters(z.memory) {
		params[k] = v
	}
	_ = unstructured.SetNestedStringMap(o, params, "spec", "postgresql", "parameters")
}

// describe renders an instance for an answer. No field can hold a password.
func describe(o cluster.Object) map[string]any {
	z := sizingOf(o)
	ready, _, _ := unstructured.NestedInt64(o, "status", "readyInstances")
	phase := str(o, "status", "phase")
	if phase == "" {
		phase = "en cours de création"
	}
	_, backups, _ := unstructured.NestedMap(o, "spec", "backup", "barmanObjectStore")
	name := str(o, "metadata", "name")
	ns := str(o, "metadata", "namespace")
	out := z.asMap()
	out["name"] = name
	out["namespace"] = ns
	out["ready_replicas"] = ready
	out["ready"] = phase == phaseHealthy && ready == z.replicas
	out["phase"] = phase
	out["backups_enabled"] = backups
	if backups {
		out["archive"] = archiveOf(o)
	}
	if params, _, _ := unstructured.NestedStringMap(o, "spec", "postgresql", "parameters"); params["max_connections"] != "" {
		out["max_connections"] = params["max_connections"]
	}
	out["host"] = fmt.Sprintf("%s-rw.%s.svc", name, ns)
	out["port"] = int64(5432)
	return out
}

// archiveOf returns the name of the archive an instance writes its backups
// and its journal to, in the object store.
func archiveOf(o cluster.Object) string {
	if name := str(o, "spec", "backup", "barmanObjectStore", "serverName"); name != "" {
		return name
	}
	return str(o, "metadata", "name")
}

func managed(o cluster.Object) bool {
	labels, _, _ := unstructured.NestedStringMap(o, "metadata", "labels")
	return labels[ManagedLabel] == ManagedValue
}

// instance returns a Cluster created by the service, or a clear refusal.
func (s *Service) instance(ctx context.Context, team, name string) (cluster.Object, error) {
	o, err := s.gw.Get(ctx, cluster.KindCluster, Namespace(team), name)
	if errors.Is(err, cluster.ErrNotFound) {
		return nil, refuse(CodeNotFound, "l'instance « %s » n'existe pas pour l'équipe « %s »", name, team)
	}
	if err != nil {
		return nil, err
	}
	if !managed(o) {
		return nil, refuse(CodeNotManaged, "l'instance « %s » n'a pas été créée par ce service : il n'y touche pas", name)
	}
	return o, nil
}

// usage sums what the team's Clusters request. Every Cluster of the
// namespace counts, even one the service did not create.
func (s *Service) usage(ctx context.Context, team string) (quota.Usage, error) {
	list, err := s.gw.List(ctx, cluster.KindCluster, Namespace(team))
	if err != nil {
		return quota.Usage{}, err
	}
	var total quota.Usage
	for _, o := range list {
		total = total.Add(sizingOf(o).usage())
	}
	return total, nil
}

// TeamUsage is the consumption of one team, for the metrics.
type TeamUsage struct {
	Team  string
	Usage quota.Usage
}

// Usages returns the consumption of every declared team.
func (s *Service) Usages(ctx context.Context) ([]TeamUsage, error) {
	var out []TeamUsage
	for _, team := range s.opts.Quotas.TeamNames() {
		u, err := s.usage(ctx, team)
		if err != nil {
			return nil, err
		}
		out = append(out, TeamUsage{team, u})
	}
	return out, nil
}

// roles returns spec.managed.roles as a list of maps.
func roles(o cluster.Object) []map[string]any {
	raw, _, _ := unstructured.NestedSlice(o, "spec", "managed", "roles")
	out := make([]map[string]any, 0, len(raw))
	for _, r := range raw {
		if m, ok := r.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func setRoles(o cluster.Object, list []map[string]any) {
	raw := make([]any, 0, len(list))
	for _, r := range list {
		raw = append(raw, r)
	}
	_ = unstructured.SetNestedSlice(o, raw, "spec", "managed", "roles")
}

// presentRole returns the role when it exists and is not being removed.
func presentRole(o cluster.Object, user string) (map[string]any, bool) {
	for _, r := range roles(o) {
		if r["name"] == user && r["ensure"] != "absent" {
			return r, true
		}
	}
	return nil, false
}

// describeUsers lists the users with the name of their Secret and what
// the operator reports about them.
func describeUsers(o cluster.Object) []any {
	state := map[string]string{}
	byStatus, _, _ := unstructured.NestedMap(o, "status", "managedRolesStatus", "byStatus")
	for status, names := range byStatus {
		list, _ := names.([]any)
		for _, n := range list {
			if name, ok := n.(string); ok {
				state[name] = status
			}
		}
	}
	failures, _, _ := unstructured.NestedMap(o, "status", "managedRolesStatus", "cannotReconcile")
	out := []any{}
	for _, r := range roles(o) {
		name, _ := r["name"].(string)
		if r["ensure"] == "absent" {
			continue
		}
		u := map[string]any{"user": name, "secret": str(r, "passwordSecret", "name")}
		if st, ok := state[name]; ok {
			u["state"] = st
		} else {
			u["state"] = "en attente"
		}
		if f, ok := failures[name]; ok {
			u["errors"] = f
		}
		out = append(out, u)
	}
	return out
}

// databasesOf returns the Database objects of one instance, sorted.
func (s *Service) databasesOf(ctx context.Context, team, instance string) ([]cluster.Object, error) {
	ok, err := s.gw.Supports(ctx, cluster.KindDatabase)
	if err != nil || !ok {
		return nil, err
	}
	list, err := s.gw.List(ctx, cluster.KindDatabase, Namespace(team))
	if err != nil {
		return nil, err
	}
	var out []cluster.Object
	for _, d := range list {
		if str(d, "spec", "cluster", "name") == instance {
			out = append(out, d)
		}
	}
	sort.Slice(out, func(i, j int) bool { return str(out[i], "spec", "name") < str(out[j], "spec", "name") })
	return out, nil
}

func describeDatabases(list []cluster.Object) []any {
	out := []any{}
	for _, d := range list {
		entry := map[string]any{"database": str(d, "spec", "name"), "owner": str(d, "spec", "owner")}
		if applied, found, _ := unstructured.NestedBool(d, "status", "applied"); found {
			entry["applied"] = applied
		}
		if msg := str(d, "status", "message"); msg != "" {
			entry["message"] = msg
		}
		out = append(out, entry)
	}
	return out
}

// backupsOf returns the Backup objects of one instance, oldest first.
func (s *Service) backupsOf(ctx context.Context, team string, o cluster.Object) ([]cluster.Object, error) {
	instance, archive := str(o, "metadata", "name"), archiveOf(o)
	list, err := s.gw.List(ctx, cluster.KindBackup, Namespace(team))
	if err != nil {
		return nil, err
	}
	var out []cluster.Object
	for _, b := range list {
		if str(b, "spec", "cluster", "name") == instance && str(b, "metadata", "labels", ArchiveLabel) == archive {
			out = append(out, b)
		}
	}
	sort.Slice(out, func(i, j int) bool { return str(out[i], "metadata", "name") < str(out[j], "metadata", "name") })
	return out, nil
}

func describeBackups(list []cluster.Object) []any {
	out := []any{}
	for _, b := range list {
		phase := str(b, "status", "phase")
		if phase == "" {
			phase = "en attente"
		}
		entry := map[string]any{"backup": str(b, "metadata", "name"), "phase": phase}
		if t := str(b, "status", "stoppedAt"); t != "" {
			entry["finished_at"] = t
		}
		if e := str(b, "status", "error"); e != "" {
			entry["error"] = e
		}
		out = append(out, entry)
	}
	return out
}

// lastCompletedBackup returns the name of the most recent finished backup.
func lastCompletedBackup(list []cluster.Object) string {
	last := ""
	for _, b := range list {
		if str(b, "status", "phase") == "completed" {
			last = str(b, "metadata", "name")
		}
	}
	return last
}
