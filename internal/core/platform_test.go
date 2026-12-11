package core

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/doctum-consilium/dbaas-agent/internal/cluster"
	"github.com/doctum-consilium/dbaas-agent/internal/quota"
)

// shared is the platform of a shared production cluster: one small server
// per instance, on one pool of nodes, below everything else in priority.
func shared(o *Options) {
	o.Platform = Platform{
		NodeSelector:          map[string]string{"node-pool": "apps-b"},
		PriorityClass:         "dbaas-instances",
		StorageClass:          "standard",
		MaxReplicas:           1,
		MaxCPU:                resource.MustParse("500m"),
		MaxMemory:             resource.MustParse("512Mi"),
		MaxStorage:            resource.MustParse("5Gi"),
		DefaultCPU:            resource.MustParse("250m"),
		DefaultMemory:         resource.MustParse("256Mi"),
		CPURequestFraction:    0.1,
		MemoryRequestFraction: 0.5,
		MaxConnections:        50,
	}
}

func TestPlatformPlacesEveryInstance(t *testing.T) {
	w := newWorld(t, shared)
	w.ok("create_instance", inst("storage", "1Gi"))
	o := w.get(cluster.KindCluster, "paiement-db")
	for path, want := range map[string]string{
		"spec.affinity.nodeSelector.node-pool":       "apps-b",
		"spec.priorityClassName":                     "dbaas-instances",
		"spec.storage.storageClass":                  "standard",
		"spec.resources.limits.cpu":                  "250m",
		"spec.resources.limits.memory":               "256Mi",
		"spec.resources.requests.cpu":                "25m",
		"spec.resources.requests.memory":             "128Mi",
		"spec.postgresql.parameters.max_connections": "32",
		"spec.postgresql.parameters.shared_buffers":  "64MB",
	} {
		if got := str(o, strings.Split(path, ".")...); got != want {
			t.Errorf("%s = %q, attendu %q", path, got, want)
		}
	}
	if n, _, _ := unstructured.NestedInt64(o, "spec", "instances"); n != 1 {
		t.Errorf("une création sans argument donne 1 serveur, obtenu %d", n)
	}

	// A restoration is placed and bounded like a creation.
	w.ok("backup_instance", inst())
	w.confirm(w.plan("restore_instance", map[string]any{"team": "paiement", "source_instance": "paiement-db", "instance": "copie"}).Plan.Token)
	copie := w.get(cluster.KindCluster, "copie")
	if str(copie, "spec", "affinity", "nodeSelector", "node-pool") != "apps-b" || str(copie, "spec", "priorityClassName") != "dbaas-instances" || str(copie, "spec", "resources", "requests", "cpu") != "25m" {
		t.Errorf("restauration hors des règles de la plateforme : %v", copie["spec"])
	}
}

// No argument of any tool reaches the placement: the schema refuses them
// before the code even runs.
func TestNoToolTakesAPlacementArgument(t *testing.T) {
	w := newWorld(t, shared)
	for _, name := range []string{"node_selector", "nodeSelector", "priority_class", "priorityClassName", "storage_class", "affinity", "tolerations", "max_connections", "parameters", "requests"} {
		w.refused(CodeInvalidArguments, "create_instance", inst("storage", "1Gi", name, "x"))
		w.refused(CodeInvalidArguments, "resize_instance", inst("cpu", "100m", name, "x"))
	}
	for _, spec := range w.svc.Tools() {
		for _, p := range spec.Params {
			for _, word := range []string{"node", "priority", "class", "affinity", "toleration", "request", "connection", "parameter"} {
				if strings.Contains(strings.ToLower(p.Name), word) {
					t.Errorf("%s expose l'argument « %s » : le placement est un réglage d'administrateur", spec.Name, p.Name)
				}
			}
		}
	}
}

func TestPerInstanceLimitsAreEnforced(t *testing.T) {
	w := newWorld(t, shared)
	for name, args := range map[string]map[string]any{
		"serveurs": inst("storage", "1Gi", "replicas", 2),
		"CPU":      inst("storage", "1Gi", "cpu", "600m"),
		"mémoire":  inst("storage", "1Gi", "memory", "1Gi"),
		"disque":   inst("storage", "6Gi"),
	} {
		e := w.refused(CodeLimitExceeded, "create_instance", args)
		if !strings.Contains(e.Message, "sur cette installation") {
			t.Errorf("%s : %s", name, e.Message)
		}
	}
	w.refused(CodeInvalidArguments, "create_instance", inst("storage", "1Gi", "memory", "64Mi"))
	if len(w.fake.Writes()) != 0 {
		t.Fatalf("un refus de plafond ne doit rien envoyer au cluster : %v", w.fake.Writes())
	}

	// At the limit exactly, it passes.
	w.ok("create_instance", inst("storage", "5Gi", "cpu", "500m", "memory", "512Mi", "replicas", 1))
	w.refused(CodeLimitExceeded, "resize_instance", inst("replicas", 2))
	w.refused(CodeLimitExceeded, "resize_instance", inst("memory", "600Mi"))
	w.refused(CodeLimitExceeded, "resize_instance", inst("cpu", "1"))
	w.ok("resize_instance", inst("cpu", "100m"))

	// Restoring does not open a way around either.
	w.ok("backup_instance", inst())
	w.refused(CodeLimitExceeded, "restore_instance", map[string]any{"team": "paiement", "source_instance": "paiement-db", "instance": "copie", "replicas": 3})
}

// An instance created before the limits were lowered stays manageable:
// what does not grow is not checked.
func TestLoweredLimitsDoNotLockOlderInstances(t *testing.T) {
	w := newWorld(t)
	w.ok("create_instance", inst("storage", "5Gi", "cpu", "1", "memory", "1Gi", "replicas", 2))
	shared(&w.svc.opts)
	w.ok("resize_instance", inst("cpu", "500m"))
	w.ok("resize_instance", inst("replicas", 1))
	w.refused(CodeLimitExceeded, "resize_instance", inst("replicas", 2))
	w.refused(CodeLimitExceeded, "resize_instance", inst("memory", "2Gi"))
}

func TestPostgresSettingsFollowTheMemory(t *testing.T) {
	p := DefaultPlatform()
	for memory, want := range map[string][2]string{
		"128Mi": {"20", "32MB"},
		"256Mi": {"32", "64MB"},
		"512Mi": {"64", "128MB"},
		"1Gi":   {"100", "256MB"},
		"2Gi":   {"100", "512MB"},
	} {
		got := p.postgresParameters(resource.MustParse(memory))
		if got["max_connections"] != want[0] || got["shared_buffers"] != want[1] {
			t.Errorf("%s : %v, attendu %v", memory, got, want)
		}
	}
	// A resize moves them, and keeps the settings someone else put there.
	w := newWorld(t)
	w.ok("create_instance", inst("storage", "5Gi"))
	o := w.get(cluster.KindCluster, "paiement-db")
	_ = unstructured.SetNestedField(o, "on", "spec", "postgresql", "parameters", "log_checkpoints")
	if _, err := w.fake.Update(ctx, cluster.KindCluster, "team-paiement", o, false); err != nil {
		t.Fatal(err)
	}
	res := w.ok("resize_instance", inst("memory", "1Gi"))
	o = w.get(cluster.KindCluster, "paiement-db")
	params, _, _ := unstructured.NestedStringMap(o, "spec", "postgresql", "parameters")
	if params["max_connections"] != "100" || params["shared_buffers"] != "256MB" || params["log_checkpoints"] != "on" || res.Data["max_connections"] != "100" {
		t.Fatalf("paramètres après redimensionnement : %v", params)
	}
}

func TestQuotaCountsTheLimitsNotTheRequests(t *testing.T) {
	w := newWorld(t, func(o *Options) { o.Platform.CPURequestFraction = 0.1; o.Platform.MemoryRequestFraction = 0.5 })
	w.ok("create_instance", inst("storage", "5Gi", "cpu", "1", "memory", "1Gi", "replicas", 2))
	used := w.ok("get_quota", map[string]any{"team": "paiement"}).Data["used"].(map[string]any)
	if used["cpu"] != "2" || used["memory"] != "2Gi" {
		t.Fatalf("le quota compte ce qu'une instance peut consommer : %v", used)
	}
	// 2 CPU are taken out of 2: one more server does not fit, whatever is reserved.
	w.refused(CodeQuotaExceeded, "create_instance", map[string]any{"team": "paiement", "instance": "autre", "storage": "1Gi", "cpu": "100m"})
}

func TestNamespaceWithoutResourceQuotaIsRefused(t *testing.T) {
	w := newWorld(t)
	w.fake.NoGuard = true
	e := w.refused(CodeNamespaceNotReady, "create_instance", inst("storage", "1Gi"))
	if !strings.Contains(e.Message, "ResourceQuota") || !strings.Contains(e.Message, "dbaas-agent teams") {
		t.Fatalf("le refus doit dire quoi faire : %s", e.Message)
	}
	if len(w.fake.Writes()) != 0 {
		t.Fatalf("rien ne doit être tenté, pas même un essai à blanc : %v", w.fake.Writes())
	}

	hard, _ := w.svc.opts.Quotas.Hard("paiement")
	set := func(change func(g *cluster.Guard)) {
		g := &cluster.Guard{LimitRange: true, Hard: map[string]string{}}
		for k, v := range hard {
			g.Hard[k] = v
		}
		change(g)
		w.fake.Guards = map[string]*cluster.Guard{"team-paiement": g}
	}
	set(func(g *cluster.Guard) { g.LimitRange = false })
	w.refused(CodeNamespaceNotReady, "create_instance", inst("storage", "1Gi"))
	set(func(g *cluster.Guard) { delete(g.Hard, quota.HardMemory) })
	w.refused(CodeNamespaceNotReady, "create_instance", inst("storage", "1Gi"))
	set(func(g *cluster.Guard) { g.Hard[quota.HardCPU] = "64" })
	if e := w.refused(CodeNamespaceNotReady, "create_instance", inst("storage", "1Gi")); !strings.Contains(e.Message, "plus que le quota") {
		t.Fatalf("un ResourceQuota plus large que le quota de l'équipe : %s", e.Message)
	}

	// The quota of the team, or a stricter one, opens the door.
	set(func(g *cluster.Guard) { g.Hard[quota.HardCPU] = "1" })
	w.ok("create_instance", inst("storage", "1Gi"))
	w.ok("backup_instance", inst())
	w.fake.NoGuard, w.fake.Guards = true, nil
	w.refused(CodeNamespaceNotReady, "restore_instance", map[string]any{"team": "paiement", "source_instance": "paiement-db", "instance": "copie"})
}

func TestTeamObjectsFollowTheQuota(t *testing.T) {
	w := newWorld(t, shared)
	objects, err := TeamObjects(w.svc.opts.Quotas, w.svc.opts.Platform, "data", "dbaas-agent")
	if err != nil {
		t.Fatal(err)
	}
	byKind := map[string]cluster.Object{}
	for _, o := range objects {
		byKind[o["kind"].(string)] = o
		if o["kind"] != "Namespace" && str(o, "metadata", "namespace") != "team-data" {
			t.Errorf("%s hors du namespace de l'équipe", o["kind"])
		}
	}
	if len(byKind) != 4 {
		t.Fatalf("Namespace, RoleBinding, ResourceQuota et LimitRange attendus : %v", byKind)
	}
	for key, want := range map[string]string{"limits.cpu": "2", "limits.memory": "4Gi", "requests.storage": "10Gi", "count/clusters.postgresql.cnpg.io": "1"} {
		if got := str(byKind["ResourceQuota"], "spec", "hard", key); got != want {
			t.Errorf("ResourceQuota %s = %q, attendu %q", key, got, want)
		}
	}
	limits, _, _ := unstructured.NestedSlice(byKind["LimitRange"], "spec", "limits")
	container, pvc := limits[0].(map[string]any), limits[1].(map[string]any)
	if str(container, "max", "cpu") != "500m" || str(container, "max", "memory") != "512Mi" || str(pvc, "max", "storage") != "5Gi" {
		t.Errorf("LimitRange : %v", limits)
	}
	// A default above the maximum would make Kubernetes refuse the LimitRange.
	if str(container, "default", "memory") != "256Mi" || str(container, "default", "cpu") != "250m" {
		t.Errorf("défauts du LimitRange : %v", container["default"])
	}
	if str(byKind["RoleBinding"], "roleRef", "name") != "dbaas-agent-team" {
		t.Errorf("RoleBinding : %v", byKind["RoleBinding"])
	}
	if _, err := TeamObjects(w.svc.opts.Quotas, w.svc.opts.Platform, "pirates", "dbaas-agent"); err == nil {
		t.Error("une équipe non déclarée n'a pas de manifeste")
	}
}

func TestUsersActOnlyForTheirTeams(t *testing.T) {
	w := newWorld(t)
	w.seed()
	w.svc.opts.Quotas.TeamMembers = map[string][]string{"alice": {"paiement"}, "ops": {quota.AllTeams}}

	w.ok("list_instances", map[string]any{"team": "paiement"})
	e := w.refused(CodeForbiddenTeam, "list_instances", map[string]any{"team": "data"})
	if !strings.Contains(e.Message, "alice") || !strings.Contains(e.Message, "data") {
		t.Fatalf("message : %s", e.Message)
	}
	w.refused(CodeForbiddenTeam, "create_instance", map[string]any{"team": "data", "instance": "x", "storage": "1Gi"})
	// The whole journal is for those who act across teams.
	w.refused(CodeForbiddenTeam, "read_audit_log", map[string]any{})
	w.ok("read_audit_log", map[string]any{"team": "paiement"})

	// A token does not carry its owner's rights to someone else.
	token := w.plan("delete_instance", inst()).Plan.Token
	mallory := WithActor(ctx, "mallory")
	if _, err := w.svc.Call(mallory, ConfirmTool, map[string]any{"token": token}); err == nil || asError(err).Code != CodeForbiddenTeam {
		t.Fatalf("un non-membre ne confirme pas : %v", err)
	}
	if !w.exists(cluster.KindCluster, "paiement-db") {
		t.Fatal("l'instance a été supprimée par un non-membre")
	}
	ops := WithActor(ctx, "ops")
	if _, err := w.svc.Call(ops, "read_audit_log", map[string]any{}); err != nil {
		t.Fatalf("ops lit tout le journal : %v", err)
	}
	if _, err := w.svc.Call(ops, "get_quota", map[string]any{"team": "data"}); err != nil {
		t.Fatalf("ops agit pour toute équipe : %v", err)
	}
	// The refusals are in the journal, with the name of who tried.
	if !strings.Contains(w.journal.String(), `"actor":"mallory"`) || !strings.Contains(w.journal.String(), CodeForbiddenTeam) {
		t.Fatal("le refus doit laisser une ligne d'audit au nom de l'appelant")
	}
}
