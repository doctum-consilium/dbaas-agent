package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/doctum-consilium/dbaas-agent/internal/cluster"
	"github.com/doctum-consilium/dbaas-agent/internal/quota"
)

// Platform is what the administrator of the cluster imposes on every
// instance: where it runs and how big it may get. No tool takes any of it
// as an argument, so neither a caller nor a language model can change it.
type Platform struct {
	// NodeSelector pins the PostgreSQL pods to a pool of nodes.
	NodeSelector map[string]string
	// PriorityClass is the PriorityClass of the PostgreSQL pods.
	PriorityClass string
	// StorageClass is used for new instances. Empty: the cluster default.
	StorageClass string

	// MaxReplicas bounds the number of PostgreSQL servers of one instance.
	MaxReplicas int64
	// MaxCPU, MaxMemory and MaxStorage bound one server of an instance.
	MaxCPU     resource.Quantity
	MaxMemory  resource.Quantity
	MaxStorage resource.Quantity
	// DefaultCPU and DefaultMemory size an instance created without them.
	DefaultCPU    resource.Quantity
	DefaultMemory resource.Quantity

	// CPURequestFraction and MemoryRequestFraction set the requests of a
	// server as a share of its limits, in ]0, 1]. The limit is what a
	// server can consume and what the quota counts; the request is what
	// the scheduler reserves on the node.
	CPURequestFraction    float64
	MemoryRequestFraction float64

	// MaxConnections caps the max_connections derived from the memory.
	MaxConnections int64
}

// MinMemory is the smallest memory limit of a server: below it PostgreSQL
// and the operator's instance manager do not start reliably.
var MinMemory = resource.MustParse("128Mi")

const minConnections = 20

// DefaultPlatform returns the limits used when nothing is set.
func DefaultPlatform() Platform {
	return Platform{
		MaxReplicas:           3,
		MaxCPU:                resource.MustParse("2"),
		MaxMemory:             resource.MustParse("2Gi"),
		MaxStorage:            resource.MustParse("20Gi"),
		DefaultCPU:            resource.MustParse("500m"),
		DefaultMemory:         resource.MustParse("512Mi"),
		CPURequestFraction:    1,
		MemoryRequestFraction: 1,
		MaxConnections:        100,
	}
}

// withDefaults fills the fields left at zero.
func (p Platform) withDefaults() Platform {
	d := DefaultPlatform()
	if p.MaxReplicas == 0 {
		p.MaxReplicas = d.MaxReplicas
	}
	for _, f := range []struct{ value, fallback *resource.Quantity }{
		{&p.MaxCPU, &d.MaxCPU}, {&p.MaxMemory, &d.MaxMemory}, {&p.MaxStorage, &d.MaxStorage},
		{&p.DefaultCPU, &d.DefaultCPU}, {&p.DefaultMemory, &d.DefaultMemory},
	} {
		if f.value.IsZero() {
			*f.value = f.fallback.DeepCopy()
		}
	}
	// A default above the maximum would make every plain creation fail.
	if p.DefaultCPU.Cmp(p.MaxCPU) > 0 {
		p.DefaultCPU = p.MaxCPU.DeepCopy()
	}
	if p.DefaultMemory.Cmp(p.MaxMemory) > 0 {
		p.DefaultMemory = p.MaxMemory.DeepCopy()
	}
	if p.CPURequestFraction == 0 {
		p.CPURequestFraction = d.CPURequestFraction
	}
	if p.MemoryRequestFraction == 0 {
		p.MemoryRequestFraction = d.MemoryRequestFraction
	}
	if p.MaxConnections == 0 {
		p.MaxConnections = d.MaxConnections
	}
	return p
}

// Validate refuses limits that make no sense.
func (p Platform) Validate() error {
	if p.MaxReplicas < 1 {
		return errors.New("le nombre maximal de serveurs par instance doit valoir au moins 1")
	}
	for name, q := range map[string]resource.Quantity{"CPU maximal": p.MaxCPU, "mémoire maximale": p.MaxMemory, "stockage maximal": p.MaxStorage, "CPU par défaut": p.DefaultCPU, "mémoire par défaut": p.DefaultMemory} {
		if q.Sign() <= 0 {
			return fmt.Errorf("%s : une quantité positive est attendue", name)
		}
	}
	if p.MaxMemory.Cmp(MinMemory) < 0 || p.DefaultMemory.Cmp(MinMemory) < 0 {
		return fmt.Errorf("la mémoire maximale et la mémoire par défaut d'un serveur doivent valoir au moins %s", MinMemory.String())
	}
	for name, f := range map[string]float64{"CPU": p.CPURequestFraction, "mémoire": p.MemoryRequestFraction} {
		if !(f > 0 && f <= 1) {
			return fmt.Errorf("la part réservée (%s) doit être dans ]0, 1]", name)
		}
	}
	if p.MaxConnections < minConnections {
		return fmt.Errorf("le plafond de max_connections doit valoir au moins %d", minConnections)
	}
	return nil
}

// Map renders the limits for the answer of get_quota.
func (p Platform) Map() map[string]any {
	return map[string]any{
		"max_replicas": p.MaxReplicas,
		"max_cpu":      p.MaxCPU.String(),
		"max_memory":   p.MaxMemory.String(),
		"max_storage":  p.MaxStorage.String(),
	}
}

// check refuses a sizing over the limits of one instance. With old set,
// only what grows is checked: an instance created before the limits were
// lowered can still be resized downwards, or on another dimension.
func (p Platform) check(z sizing, old *sizing) error {
	grows := func(now, before resource.Quantity) bool { return old == nil || now.Cmp(before) > 0 }
	if z.replicas > p.MaxReplicas && (old == nil || z.replicas > old.replicas) {
		return refuse(CodeLimitExceeded, "une instance compte au plus %d serveur(s) PostgreSQL sur cette installation (demandé : %d)", p.MaxReplicas, z.replicas)
	}
	var o sizing
	if old != nil {
		o = *old
	}
	for _, f := range []struct {
		label       string
		now, before resource.Quantity
		limit       resource.Quantity
	}{
		{"de CPU", z.cpu, o.cpu, p.MaxCPU},
		{"de mémoire", z.memory, o.memory, p.MaxMemory},
		{"de disque", z.storage, o.storage, p.MaxStorage},
	} {
		if f.now.Cmp(f.limit) > 0 && grows(f.now, f.before) {
			return refuse(CodeLimitExceeded, "un serveur a au plus %s %s sur cette installation (demandé : %s)", f.limit.String(), f.label, f.now.String())
		}
	}
	if z.memory.Cmp(MinMemory) < 0 && (old == nil || z.memory.Cmp(old.memory) != 0) {
		return refuse(CodeInvalidArguments, "un serveur PostgreSQL demande au moins %s de mémoire", MinMemory.String())
	}
	return nil
}

// share returns a fraction of a quantity, never zero.
func share(q resource.Quantity, fraction float64, binary bool) string {
	if fraction >= 1 {
		return q.String()
	}
	if binary {
		const mi = 1 << 20
		v := int64(math.Round(float64(q.Value())*fraction/mi)) * mi
		if v < mi {
			v = mi
		}
		return resource.NewQuantity(v, resource.BinarySI).String()
	}
	v := int64(math.Round(float64(q.MilliValue()) * fraction))
	if v < 1 {
		v = 1
	}
	return resource.NewMilliQuantity(v, resource.DecimalSI).String()
}

// resources builds spec.resources: the limits are the sizing, the requests
// a share of it.
func (p Platform) resources(z sizing) map[string]any {
	return map[string]any{
		"limits": map[string]any{"cpu": z.cpu.String(), "memory": z.memory.String()},
		"requests": map[string]any{
			"cpu":    share(z.cpu, p.CPURequestFraction, false),
			"memory": share(z.memory, p.MemoryRequestFraction, true),
		},
	}
}

// postgresParameters derives the two settings that decide how much memory
// PostgreSQL takes: a quarter of the memory for shared_buffers, and one
// connection per 8 Mi, between 20 and the platform's cap. Left to their
// defaults (100 connections, whatever the memory), a small server would be
// killed by the kernel under load instead of refusing a connection.
func (p Platform) postgresParameters(memory resource.Quantity) map[string]string {
	mi := memory.Value() >> 20
	connections := mi / 8
	if connections > p.MaxConnections {
		connections = p.MaxConnections
	}
	if connections < minConnections {
		connections = minConnections
	}
	buffers := mi / 4
	if buffers < 16 {
		buffers = 16
	}
	return map[string]string{
		"max_connections": strconv.FormatInt(connections, 10),
		"shared_buffers":  strconv.FormatInt(buffers, 10) + "MB",
	}
}

// place writes where an instance runs. Called at creation and restoration.
func (p Platform) place(o cluster.Object) {
	if len(p.NodeSelector) > 0 {
		selector := map[string]any{}
		for k, v := range p.NodeSelector {
			selector[k] = v
		}
		_ = unstructured.SetNestedMap(o, selector, "spec", "affinity", "nodeSelector")
	}
	if p.PriorityClass != "" {
		_ = unstructured.SetNestedField(o, p.PriorityClass, "spec", "priorityClassName")
	}
	if p.StorageClass != "" {
		_ = unstructured.SetNestedField(o, p.StorageClass, "spec", "storage", "storageClass")
	}
}

// GuardName is the name of the ResourceQuota and of the LimitRange the
// administrator puts in every team namespace.
const GuardName = cluster.GuardName

// requireGuard refuses to create an instance in a namespace that Kubernetes
// itself does not bound. The service does not create the ResourceQuota: it
// has no right to, and must not be able to loosen its own limits.
func (s *Service) requireGuard(ctx context.Context, team string) error {
	ns := Namespace(team)
	fix := fmt.Sprintf("L'administrateur de la plateforme doit appliquer le manifeste rendu par « dbaas-agent teams » dans le namespace « %s ».", ns)
	guard, err := s.gw.Guard(ctx, ns)
	switch {
	case errors.Is(err, cluster.ErrNotFound):
		return refuse(CodeNamespaceNotReady, "le namespace « %s » n'a pas de ResourceQuota « %s » : aucune instance n'y est créée. %s", ns, GuardName, fix)
	case err != nil:
		return err
	}
	if !guard.LimitRange {
		return refuse(CodeNamespaceNotReady, "le namespace « %s » n'a pas de LimitRange « %s » : aucune instance n'y est créée. %s", ns, GuardName, fix)
	}
	want, err := s.opts.Quotas.Hard(team)
	if err != nil {
		return err
	}
	for _, key := range []string{quota.HardCPU, quota.HardMemory, quota.HardStorage, quota.HardInstances} {
		have, ok := guard.Hard[key]
		if !ok {
			return refuse(CodeNamespaceNotReady, "le ResourceQuota « %s » du namespace « %s » ne borne pas « %s ». %s", GuardName, ns, key, fix)
		}
		got, err1 := resource.ParseQuantity(have)
		limit, err2 := resource.ParseQuantity(want[key])
		if err1 != nil || err2 != nil || got.Cmp(limit) > 0 {
			return refuse(CodeNamespaceNotReady, "le ResourceQuota « %s » du namespace « %s » laisse passer plus que le quota de l'équipe (%s = %s, quota %s). %s", GuardName, ns, key, have, want[key], fix)
		}
	}
	return nil
}

// TeamObjects renders what the administrator applies for one team: the
// namespace, the RoleBinding that lets the service work in it, and the
// ResourceQuota and LimitRange that hold even without the service.
func TeamObjects(quotas *quota.Config, p Platform, team, serviceNamespace string) ([]cluster.Object, error) {
	p = p.withDefaults()
	hard, err := quotas.Hard(team)
	if err != nil {
		return nil, err
	}
	hardAny := map[string]any{}
	for k, v := range hard {
		hardAny[k] = v
	}
	ns := Namespace(team)
	meta := func(name string) map[string]any {
		return map[string]any{"name": name, "namespace": ns, "labels": map[string]any{ManagedLabel: ManagedValue, TeamLabel: team}}
	}
	smaller := func(a string, b resource.Quantity) string {
		if q := resource.MustParse(a); q.Cmp(b) < 0 {
			return a
		}
		return b.String()
	}
	return []cluster.Object{
		{
			"apiVersion": "v1", "kind": "Namespace",
			"metadata": map[string]any{"name": ns, "labels": map[string]any{TeamLabel: team}},
		},
		{
			"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "RoleBinding",
			"metadata": meta(GuardName),
			"roleRef":  map[string]any{"apiGroup": "rbac.authorization.k8s.io", "kind": "ClusterRole", "name": "dbaas-agent-team"},
			"subjects": []any{map[string]any{"kind": "ServiceAccount", "name": "dbaas-agent", "namespace": serviceNamespace}},
		},
		{
			"apiVersion": "v1", "kind": "ResourceQuota",
			"metadata": meta(GuardName),
			"spec":     map[string]any{"hard": hardAny},
		},
		{
			"apiVersion": "v1", "kind": "LimitRange",
			"metadata": meta(GuardName),
			"spec": map[string]any{"limits": []any{
				map[string]any{
					"type": "Container",
					// A pod written without resources still gets limits: the
					// ResourceQuota would refuse it otherwise.
					"default":        map[string]any{"cpu": smaller("250m", p.MaxCPU), "memory": smaller("256Mi", p.MaxMemory)},
					"defaultRequest": map[string]any{"cpu": smaller("25m", p.MaxCPU), "memory": smaller("64Mi", p.MaxMemory)},
					"max":            map[string]any{"cpu": p.MaxCPU.String(), "memory": p.MaxMemory.String()},
				},
				map[string]any{
					"type": "PersistentVolumeClaim",
					"max":  map[string]any{"storage": p.MaxStorage.String()},
				},
			}},
		},
	}, nil
}

// WriteTeamManifest writes the objects of the given teams as one YAML
// stream, ready for kubectl apply.
func WriteTeamManifest(out io.Writer, quotas *quota.Config, p Platform, teams []string, serviceNamespace string) error {
	fmt.Fprintln(out, "# Rendu par « dbaas-agent teams » à partir du fichier de quotas et des")
	fmt.Fprintln(out, "# plafonds INSTANCE_MAX_*. Ne pas modifier à la main : changer le quota,")
	fmt.Fprintln(out, "# puis rendre et appliquer de nouveau.")
	for _, team := range teams {
		objects, err := TeamObjects(quotas, p, team, serviceNamespace)
		if err != nil {
			return err
		}
		for _, o := range objects {
			raw, err := yaml.Marshal(o)
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "---\n%s", raw)
		}
	}
	return nil
}
