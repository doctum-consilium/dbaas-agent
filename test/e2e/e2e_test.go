//go:build e2e

// Package e2e proves the service on a real cluster: k3d, the CloudNativePG
// operator and an S3-compatible object store, all installed by
// scripts/demo-k3d.sh.
//
//	./scripts/demo-k3d.sh up
//	go test -tags e2e -count=1 -timeout 30m -v ./test/e2e/
//
// The test talks to the service through its HTTP API, like any client.
// It uses kubectl, with the administrator's kubeconfig of the demo
// cluster, only to check what the service did, and to do what the service
// must not be able to do: open a PostgreSQL session with a Secret.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	team     = "paiement"
	ns       = "team-paiement"
	instance = "e2e-db"
	restored = "e2e-db-restauree"
	account  = "system:serviceaccount:dbaas-agent:dbaas-agent"
)

var (
	baseURL    = env("DBAAS_URL", "http://localhost:18081")
	kubeconfig = env("KUBECONFIG", "")
)

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func TestMain(m *testing.M) {
	if kubeconfig == "" {
		// Never fall back to the user's own kubeconfig.
		root, _ := filepath.Abs("../..")
		kubeconfig = filepath.Join(root, ".kube", "demo.yaml")
	}
	if _, err := os.Stat(kubeconfig); err != nil {
		fmt.Fprintln(os.Stderr, "kubeconfig de démo introuvable : lancez ./scripts/demo-k3d.sh up")
		os.Exit(1)
	}
	// This test creates and deletes databases. It runs on the demo cluster
	// and nowhere else: any other context stops it before the first call.
	// Reading the current context is a local read of the kubeconfig file.
	if context, err := kubectl("", "config", "current-context"); err != nil || context != demoContext {
		fmt.Fprintf(os.Stderr, "refus : le contexte kubectl est « %s », seul « %s » est permis pour ces tests\n", context, demoContext)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// demoContext is the only cluster these tests may touch.
const demoContext = "k3d-dbaas-demo"

// The guard reads the context of the kubeconfig it is given, not of the
// user's own: pointed at another cluster, it sees another name.
func TestOnlyTheDemoClusterIsAllowed(t *testing.T) {
	other := filepath.Join(t.TempDir(), "autre.yaml")
	raw := "apiVersion: v1\nkind: Config\ncurrent-context: production\ncontexts:\n- name: production\n  context: {cluster: c, user: u}\n"
	if err := os.WriteFile(other, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	saved := kubeconfig
	kubeconfig = other
	defer func() { kubeconfig = saved }()
	if context, _ := kubectl("", "config", "current-context"); context != "production" {
		t.Fatalf("la garde doit lire le contexte du kubeconfig donné : %q", context)
	}
}

// kubectl runs a command on the demo cluster and returns its output.
func kubectl(stdin string, args ...string) (string, error) {
	cmd := exec.Command("kubectl", append([]string{"--kubeconfig", kubeconfig}, args...)...)
	cmd.Env = append(os.Environ(), "KUBECONFIG="+kubeconfig)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	if err != nil {
		return strings.TrimSpace(out.String()), fmt.Errorf("%w : %s", err, strings.TrimSpace(errOut.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

func mustKubectl(t *testing.T, args ...string) string {
	t.Helper()
	out, err := kubectl("", args...)
	if err != nil {
		t.Fatalf("kubectl %s : %v", strings.Join(args, " "), err)
	}
	return out
}

type answer struct {
	Status int
	Body   map[string]any
}

func (a answer) data() map[string]any {
	d, _ := a.Body["data"].(map[string]any)
	return d
}

func (a answer) code() string {
	e, _ := a.Body["error"].(map[string]any)
	c, _ := e["code"].(string)
	return c
}

func (a answer) token(t *testing.T) string {
	t.Helper()
	plan, _ := a.Body["plan"].(map[string]any)
	token, _ := plan["token"].(string)
	if a.Status != http.StatusAccepted || token == "" {
		t.Fatalf("un plan et un jeton étaient attendus (202), obtenu %d %v", a.Status, a.Body["error"])
	}
	return token
}

// api calls the service. body may be nil.
func api(t *testing.T, method, path string, body any) answer {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		reader = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, baseURL+path, reader)
	req.Header.Set("X-Actor", "e2e")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s : %v (le port-forward est-il ouvert ? ./scripts/demo-k3d.sh forward)", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	out := answer{Status: resp.StatusCode, Body: map[string]any{}}
	_ = json.Unmarshal(raw, &out.Body)
	return out
}

func mustOK(t *testing.T, a answer) answer {
	t.Helper()
	if a.Status != http.StatusOK {
		t.Fatalf("200 attendu, obtenu %d : %v", a.Status, a.Body)
	}
	return a
}

// eventually polls until check returns "" or the time is up.
func eventually(t *testing.T, what string, limit time.Duration, check func() string) {
	t.Helper()
	deadline := time.Now().Add(limit)
	last := ""
	for time.Now().Before(deadline) {
		if last = check(); last == "" {
			return
		}
		time.Sleep(3 * time.Second)
	}
	t.Fatalf("%s : toujours pas après %s (%s)", what, limit, last)
}

func waitReady(t *testing.T, name string, replicas float64) {
	t.Helper()
	eventually(t, "instance "+name+" prête", 6*time.Minute, func() string {
		d := api(t, "GET", "/v1/teams/"+team+"/instances/"+name, nil).data()
		if d["ready"] == true && d["ready_replicas"] == replicas {
			return ""
		}
		return fmt.Sprintf("phase=%v, prêts=%v", d["phase"], d["ready_replicas"])
	})
}

// psql opens a real PostgreSQL session from a pod of the team's namespace.
// The pod takes its credentials from the Secret, through secretKeyRef:
// the password never leaves the cluster and the test never sees it.
func psql(t *testing.T, name, secret, database, sql string) (string, error) {
	t.Helper()
	image := mustKubectl(t, "-n", ns, "get", "cluster", name, "-o", "jsonpath={.status.image}")
	pod := fmt.Sprintf("psql-%d", time.Now().UnixNano()%1e9)
	ref := func(key string) map[string]any {
		return map[string]any{"valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": secret, "key": key}}}
	}
	with := func(envName string, m map[string]any) map[string]any { m["name"] = envName; return m }
	manifest, _ := json.Marshal(map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": pod, "namespace": ns},
		"spec": map[string]any{
			"restartPolicy": "Never",
			"containers": []any{map[string]any{
				"name": "psql", "image": image,
				"command": []string{"psql", "-v", "ON_ERROR_STOP=1", "-At", "-c", sql},
				"env": []any{
					with("PGHOST", ref("host")), with("PGPORT", ref("port")),
					with("PGUSER", ref("username")), with("PGPASSWORD", ref("password")),
					map[string]any{"name": "PGDATABASE", "value": database},
					map[string]any{"name": "PGSSLMODE", "value": "require"},
					map[string]any{"name": "PGCONNECT_TIMEOUT", "value": "10"},
				},
			}},
		},
	})
	if _, err := kubectl(string(manifest), "apply", "-f", "-"); err != nil {
		t.Fatalf("création du pod psql : %v", err)
	}
	defer kubectl("", "-n", ns, "delete", "pod", pod, "--wait=false")
	phase := ""
	eventually(t, "fin du pod psql", 2*time.Minute, func() string {
		phase, _ = kubectl("", "-n", ns, "get", "pod", pod, "-o", "jsonpath={.status.phase}")
		if phase == "Succeeded" || phase == "Failed" {
			return ""
		}
		return phase
	})
	logs, _ := kubectl("", "-n", ns, "logs", pod)
	if phase != "Succeeded" {
		return logs, fmt.Errorf("psql a échoué : %s", logs)
	}
	return logs, nil
}

// psqlEventually retries: the operator applies users and databases a few
// seconds after the service wrote them.
func psqlEventually(t *testing.T, name, secret, database, sql, want string) {
	t.Helper()
	eventually(t, "session psql sur "+name, 3*time.Minute, func() string {
		out, err := psql(t, name, secret, database, sql)
		if err != nil {
			return err.Error()
		}
		if !strings.Contains(out, want) {
			return "sortie inattendue : " + out
		}
		return ""
	})
}

func canI(t *testing.T, namespace string, verbAndResource ...string) string {
	t.Helper()
	args := append([]string{"auth", "can-i"}, verbAndResource...)
	args = append(args, "--as="+account)
	if namespace == "*" {
		args = append(args, "--all-namespaces")
	} else {
		args = append(args, "-n", namespace)
	}
	out, _ := kubectl("", args...) // "no" exits with status 1
	return out
}

func cleanup(t *testing.T) {
	t.Helper()
	for _, namespace := range []string{ns, "team-data"} {
		mustKubectl(t, "-n", namespace, "delete", "databases.postgresql.cnpg.io,clusters.postgresql.cnpg.io", "--all", "--wait=true", "--timeout=120s")
		mustKubectl(t, "-n", namespace, "delete", "pvc,pods", "-l", "e2e=contournement", "--wait=false", "--ignore-not-found")
	}
	eventually(t, "namespace vide", 2*time.Minute, func() string {
		return mustKubectl(t, "-n", ns, "get", "pods,pvc", "-o", "name")
	})
}

// TestE2E is one story, told in order. Each step depends on the previous.
func TestE2E(t *testing.T) {
	if a := api(t, "GET", "/healthz", nil); a.Status != 200 {
		t.Fatalf("/healthz : %d", a.Status)
	}
	cleanup(t)
	if os.Getenv("E2E_KEEP") == "" {
		t.Cleanup(func() { cleanup(t) })
	}
	var userSecret, archive string

	t.Run("01 le RBAC du cluster refuse ce que le service ne doit pas faire", func(t *testing.T) {
		for _, c := range []struct {
			want      string
			namespace string
			what      []string
		}{
			// Secrets: write only, in team namespaces only.
			{"no", ns, []string{"get", "secrets"}},
			{"no", ns, []string{"list", "secrets"}},
			{"no", ns, []string{"watch", "secrets"}},
			{"no", "*", []string{"get", "secrets"}},
			{"no", ns, []string{"delete", "secrets"}},
			{"yes", ns, []string{"create", "secrets"}},
			{"no", "default", []string{"create", "secrets"}},
			{"no", "kube-system", []string{"create", "secrets"}},
			{"no", "dbaas-agent", []string{"get", "secrets"}},
			// delete: CloudNativePG objects only, in team namespaces only.
			{"yes", ns, []string{"delete", "clusters.postgresql.cnpg.io"}},
			{"yes", ns, []string{"delete", "databases.postgresql.cnpg.io"}},
			{"no", "default", []string{"delete", "clusters.postgresql.cnpg.io"}},
			{"no", "cnpg-system", []string{"delete", "clusters.postgresql.cnpg.io"}},
			{"no", ns, []string{"delete", "backups.postgresql.cnpg.io"}},
			{"no", ns, []string{"delete", "pods"}},
			{"no", ns, []string{"delete", "persistentvolumeclaims"}},
			{"no", "*", []string{"delete", "namespaces"}},
			// No shell, no logs, no wildcard, no way to raise its own rights.
			{"no", ns, []string{"create", "pods/exec"}},
			{"no", ns, []string{"get", "pods/log"}},
			{"no", ns, []string{"get", "pods"}},
			{"no", ns, []string{"create", "pods"}},
			{"no", "*", []string{"*", "*"}},
			{"no", ns, []string{"create", "rolebindings"}},
			{"no", "*", []string{"create", "namespaces"}},
			{"no", "default", []string{"create", "clusters.postgresql.cnpg.io"}},
			{"yes", ns, []string{"create", "clusters.postgresql.cnpg.io"}},
			// The quota of its own namespaces: read by name, never written.
			{"yes", ns, []string{"get", "resourcequotas/dbaas-agent"}},
			{"yes", ns, []string{"get", "limitranges/dbaas-agent"}},
			{"no", ns, []string{"list", "resourcequotas"}},
			{"no", ns, []string{"update", "resourcequotas/dbaas-agent"}},
			{"no", ns, []string{"patch", "resourcequotas/dbaas-agent"}},
			{"no", ns, []string{"delete", "resourcequotas/dbaas-agent"}},
			{"no", ns, []string{"create", "resourcequotas"}},
			{"no", ns, []string{"update", "limitranges/dbaas-agent"}},
			{"no", ns, []string{"delete", "limitranges/dbaas-agent"}},
			{"no", "dbaas-agent", []string{"get", "resourcequotas/dbaas-agent"}},
		} {
			if got := canI(t, c.namespace, c.what...); got != c.want {
				t.Errorf("can-i %s dans %s : %q, attendu %q", strings.Join(c.what, " "), c.namespace, got, c.want)
			}
		}
	})

	t.Run("01 bis chaque namespace d'équipe porte le quota Kubernetes de son équipe", func(t *testing.T) {
		quota := mustOK(t, api(t, "GET", "/v1/teams/"+team+"/quota", nil)).data()["limit"].(map[string]any)
		for key, want := range map[string]any{
			`limits\.cpu`: quota["cpu"], `limits\.memory`: quota["memory"], `requests\.storage`: quota["storage"],
			`count/clusters\.postgresql\.cnpg\.io`: fmt.Sprint(quota["instances"]),
		} {
			if got := mustKubectl(t, "-n", ns, "get", "resourcequota", "dbaas-agent", "-o", "jsonpath={.spec.hard."+key+"}"); got != want {
				t.Errorf("ResourceQuota %s = %q, quota de l'équipe = %v", key, got, want)
			}
		}
		if got := mustKubectl(t, "-n", ns, "get", "limitrange", "dbaas-agent", "-o", "jsonpath={.spec.limits[?(@.type=='Container')].max.memory}"); got != "1Gi" {
			t.Errorf("LimitRange, mémoire maximale d'un conteneur : %q", got)
		}
	})

	t.Run("02 une instance est créée et devient prête, là où la plateforme le décide", func(t *testing.T) {
		// Arguments of placement do not exist: the schema refuses them.
		for _, forbidden := range []string{"node_selector", "priority_class", "storage_class"} {
			if a := api(t, "POST", "/v1/teams/"+team+"/instances", map[string]any{"instance": instance, "storage": "1Gi", forbidden: "x"}); a.Status != http.StatusBadRequest {
				t.Fatalf("l'argument %s aurait dû être refusé : %d %v", forbidden, a.Status, a.Body)
			}
		}
		a := mustOK(t, api(t, "POST", "/v1/teams/"+team+"/instances", map[string]any{"instance": instance, "storage": "1Gi"}))
		if a.data()["backups_enabled"] != true {
			t.Fatalf("le stockage objet de la démo devrait être actif : %v", a.data())
		}
		waitReady(t, instance, 1)
		if got := mustKubectl(t, "-n", ns, "get", "pvc", "-o", "jsonpath={.items[*].spec.resources.requests.storage}"); got != "1Gi" {
			t.Fatalf("disque demandé : %q", got)
		}
		// What the platform imposes, read on the running pod.
		pod := "jsonpath={.items[0].spec."
		for what, want := range map[string]string{
			"nodeSelector.node-pool}":                  "apps-b",
			"priorityClassName}":                       "dbaas-instances-low",
			"containers[0].resources.limits.cpu}":      "250m",
			"containers[0].resources.limits.memory}":   "256Mi",
			"containers[0].resources.requests.cpu}":    "50m",
			"containers[0].resources.requests.memory}": "256Mi",
		} {
			if got := mustKubectl(t, "-n", ns, "get", "pods", "-l", "cnpg.io/cluster="+instance, "-o", pod+what); got != want {
				t.Errorf("pod PostgreSQL, %s = %q, attendu %q", strings.TrimSuffix(what, "}"), got, want)
			}
		}
		if got := mustKubectl(t, "-n", ns, "get", "pods", "-l", "cnpg.io/cluster="+instance, "-o", "jsonpath={.items[0].spec.priority}"); !strings.HasPrefix(got, "-") {
			t.Errorf("la priorité du pod PostgreSQL doit être négative : %q", got)
		}
		if got := mustKubectl(t, "-n", ns, "get", "cluster", instance, "-o", "jsonpath={.spec.postgresql.parameters.max_connections}/{.spec.postgresql.parameters.shared_buffers}"); got != "32/64MB" {
			t.Errorf("paramètres PostgreSQL dérivés de la mémoire : %q", got)
		}
	})

	t.Run("03 un utilisateur et une base sont créés, le mot de passe reste dans le Secret", func(t *testing.T) {
		a := mustOK(t, api(t, "POST", "/v1/teams/"+team+"/instances/"+instance+"/users", map[string]any{"user": "app"}))
		userSecret, _ = a.data()["secret"].(string)
		if userSecret == "" {
			t.Fatalf("nom du Secret absent : %v", a.Body)
		}
		mustOK(t, api(t, "POST", "/v1/teams/"+team+"/instances/"+instance+"/databases", map[string]any{"database": "boutique", "owner": "app"}))

		// The administrator of the cluster can read the Secret; the test
		// does it only to prove the password appears nowhere else.
		password := mustKubectl(t, "-n", ns, "get", "secret", userSecret, "-o", "go-template={{.data.password | base64decode}}")
		if len(password) < 32 {
			t.Fatal("mot de passe trop court dans le Secret")
		}
		raw, _ := json.Marshal(a.Body)
		detail, _ := json.Marshal(api(t, "GET", "/v1/teams/"+team+"/instances/"+instance, nil).Body)
		audit, _ := json.Marshal(api(t, "GET", "/v1/audit?limit=200", nil).Body)
		logs := mustKubectl(t, "-n", "dbaas-agent", "logs", "deployment/dbaas-agent", "--tail=-1")
		for where, text := range map[string]string{"réponse de create_user": string(raw), "get_instance": string(detail), "journal d'audit": string(audit), "logs du pod": logs} {
			if strings.Contains(text, password) {
				t.Errorf("le mot de passe apparaît dans : %s", where)
			}
		}
		if !strings.Contains(logs, `"tool":"create_user"`) {
			t.Error("le journal d'audit devrait être dans les logs du pod")
		}
	})

	t.Run("04 une vraie session psql s'ouvre avec le Secret créé", func(t *testing.T) {
		psqlEventually(t, instance, userSecret, "boutique",
			"create table if not exists commandes(id int primary key, note text); insert into commandes values (42, 'avant sauvegarde') on conflict do nothing; select current_user || '@' || current_database() || ':' || count(*) from commandes",
			"app@boutique:1")
		// PostgreSQL itself runs with the bounded settings.
		psqlEventually(t, instance, userSecret, "boutique", "select current_setting('max_connections') || '/' || current_setting('shared_buffers')", "32/64MB")
	})

	t.Run("05 un redimensionnement réversible passe sans jeton", func(t *testing.T) {
		a := mustOK(t, api(t, "PATCH", "/v1/teams/"+team+"/instances/"+instance, map[string]any{"replicas": 2, "memory": "640Mi"}))
		if a.Body["status"] != "ok" {
			t.Fatalf("statut : %v", a.Body["status"])
		}
		waitReady(t, instance, 2)
		eventually(t, "mémoire appliquée aux pods", 4*time.Minute, func() string {
			got := mustKubectl(t, "-n", ns, "get", "pods", "-l", "cnpg.io/cluster="+instance, "-o", "jsonpath={.items[*].spec.containers[0].resources.limits.memory}")
			if got == "640Mi 640Mi" {
				return ""
			}
			return got
		})
		waitReady(t, instance, 2)
	})

	t.Run("06 agrandir le disque est refusé quand le stockage ne sait pas grandir", func(t *testing.T) {
		// k3d ships local-path, which cannot expand a volume. The service
		// sees it and refuses before promising anything.
		a := api(t, "PATCH", "/v1/teams/"+team+"/instances/"+instance, map[string]any{"storage": "2Gi"})
		if a.Status != http.StatusNotImplemented || a.code() != "non_disponible" {
			t.Fatalf("refus attendu : %d %v", a.Status, a.Body)
		}
		a = api(t, "PATCH", "/v1/teams/"+team+"/instances/"+instance, map[string]any{"storage": "500Mi"})
		if a.Status != http.StatusBadRequest {
			t.Fatalf("un disque ne rétrécit pas : %d %v", a.Status, a.Body)
		}
	})

	t.Run("07 un quota dépassé est refusé clairement", func(t *testing.T) {
		a := api(t, "POST", "/v1/teams/data/instances", map[string]any{"instance": "trop-grosse", "storage": "50Gi"})
		msg, _ := a.Body["error"].(map[string]any)["message"].(string)
		if a.Status != http.StatusForbidden || a.code() != "quota_depasse" || !strings.Contains(msg, "data") || !strings.Contains(msg, "2Gi") {
			t.Fatalf("refus de quota : %d %v", a.Status, a.Body)
		}
		if out := mustKubectl(t, "-n", "team-data", "get", "clusters.postgresql.cnpg.io", "-o", "name"); out != "" {
			t.Fatalf("une instance hors quota a été créée : %s", out)
		}
		a = api(t, "POST", "/v1/teams/kube-system/instances", map[string]any{"instance": "x", "storage": "1Gi"})
		if a.Status != http.StatusForbidden || a.code() != "equipe_inconnue" {
			t.Fatalf("équipe non déclarée : %d %v", a.Status, a.Body)
		}
		metrics := rawGet(t, "/metrics")
		for _, want := range []string{`dbaas_quota_refusals_total{resource="storage",team="data"}`, `dbaas_instances{team="paiement"} 1`, `dbaas_storage_requested_bytes{team="paiement"} 2.147483648e+09`,
			`dbaas_quota_limit{resource="memory",team="paiement"} 2.147483648e+09`, `dbaas_http_requests_total{code="200"}`, `dbaas_build_info{`, `process_resident_memory_bytes`} {
			if !strings.Contains(metrics, want) {
				t.Errorf("métrique absente : %s", want)
			}
		}
	})

	t.Run("07 bis un plafond d'instance dépassé est refusé par le service", func(t *testing.T) {
		// The team quota is checked first, so each request goes to the team
		// whose quota would let it through: only the per-instance limit
		// can refuse it.
		for _, c := range []struct {
			what, team string
			body       map[string]any
		}{
			{"mémoire", "data", map[string]any{"instance": "trop-grosse", "storage": "1Gi", "memory": "1536Mi"}},
			{"CPU", "data", map[string]any{"instance": "trop-grosse", "storage": "1Gi", "cpu": "1500m"}},
			{"disque", team, map[string]any{"instance": "trop-grosse", "storage": "6Gi"}},
			{"serveurs", team, map[string]any{"instance": "trop-grosse", "storage": "1Gi", "replicas": 3, "cpu": "100m", "memory": "128Mi"}},
		} {
			if a := api(t, "POST", "/v1/teams/"+c.team+"/instances", c.body); a.Status != http.StatusForbidden || a.code() != "plafond_depasse" {
				t.Errorf("plafond de %s : %d %v", c.what, a.Status, a.Body)
			}
		}
		if a := api(t, "PATCH", "/v1/teams/"+team+"/instances/"+instance, map[string]any{"replicas": 3}); a.Status != http.StatusForbidden || a.code() != "plafond_depasse" {
			t.Errorf("redimensionnement au-delà du plafond : %d %v", a.Status, a.Body)
		}
		if out := mustKubectl(t, "-n", ns, "get", "clusters.postgresql.cnpg.io", "-o", "name"); strings.Contains(out, "trop-grosse") {
			t.Fatalf("une instance hors plafond a été créée : %s", out)
		}
	})

	t.Run("07 ter contourner le service ne sert à rien : Kubernetes refuse aussi", func(t *testing.T) {
		const data = "team-data"
		pod := func(name string, containers int, cpu, memory string) string {
			var list []string
			for i := range containers {
				list = append(list, fmt.Sprintf(`{"name":"c%d","image":"registry.k8s.io/pause:3.10","resources":{"limits":{"cpu":%q,"memory":%q}}}`, i, cpu, memory))
			}
			return fmt.Sprintf(`{"apiVersion":"v1","kind":"Pod","metadata":{"name":%q,"namespace":%q,"labels":{"e2e":"contournement"}},"spec":{"containers":[%s]}}`, name, data, strings.Join(list, ","))
		}
		refused := func(what, manifest, reason string) {
			t.Helper()
			_, err := kubectl(manifest, "apply", "-f", "-")
			if err == nil || !strings.Contains(err.Error(), reason) {
				t.Errorf("%s : Kubernetes aurait dû refuser (%s), obtenu : %v", what, reason, err)
			}
		}
		// One container over the limit of an instance: the LimitRange.
		refused("pod de 4 CPU", pod("gros", 1, "4", "128Mi"), "maximum cpu usage per Container is 1")
		refused("pod de 8 Gi", pod("gros", 1, "100m", "8Gi"), "maximum memory usage per Container is 1Gi")
		// Three containers within the limit, but 3 CPU in all: the ResourceQuota.
		refused("pod de 3 x 1 CPU", pod("large", 3, "1", "128Mi"), "exceeded quota: dbaas-agent")
		// A disk within the limit of an instance, over the team's storage.
		pvc := func(name, size string) string {
			return fmt.Sprintf(`{"apiVersion":"v1","kind":"PersistentVolumeClaim","metadata":{"name":%q,"namespace":%q,"labels":{"e2e":"contournement"}},"spec":{"accessModes":["ReadWriteOnce"],"resources":{"requests":{"storage":%q}}}}`, name, data, size)
		}
		refused("disque de 3 Gi pour un quota de 2 Gi", pvc("disque", "3Gi"), "exceeded quota: dbaas-agent")
		refused("disque de 50 Gi", pvc("disque", "50Gi"), "maximum storage usage per PersistentVolumeClaim is 5Gi")

		// The real bypass: a Cluster written with kubectl, far over every
		// limit. The object is accepted, since the team may have one
		// instance. But Kubernetes gives it neither a disk nor a pod.
		cluster := func(name string) string {
			return fmt.Sprintf(`{"apiVersion":"postgresql.cnpg.io/v1","kind":"Cluster","metadata":{"name":%q,"namespace":%q},"spec":{"instances":3,"storage":{"size":"50Gi"},"resources":{"limits":{"cpu":"8","memory":"16Gi"}}}}`, name, data)
		}
		if _, err := kubectl(cluster("a-la-main"), "apply", "-f", "-"); err != nil {
			t.Fatalf("création à la main : %v", err)
		}
		// A second one is over the team's number of instances.
		refused("deuxième instance à la main", cluster("a-la-main-2"), "exceeded quota: dbaas-agent")
		time.Sleep(45 * time.Second)
		if left := mustKubectl(t, "-n", data, "get", "pods,pvc", "-o", "name"); left != "" {
			t.Errorf("l'instance écrite à la main a obtenu des ressources : %s", left)
		}
		if used := mustKubectl(t, "-n", data, "get", "resourcequota", "dbaas-agent", "-o", `jsonpath={.status.used.limits\.cpu}/{.status.used.requests\.storage}`); used != "0/0" {
			t.Errorf("consommation du namespace après le contournement : %q", used)
		}
		// The service counts it against the team, and does not manage it.
		if a := api(t, "POST", "/v1/teams/data/instances", map[string]any{"instance": "petite", "storage": "1Gi"}); a.Status != http.StatusForbidden || a.code() != "quota_depasse" {
			t.Errorf("l'instance écrite à la main doit compter dans le quota : %d %v", a.Status, a.Body)
		}
		if a := api(t, "DELETE", "/v1/teams/data/instances/a-la-main", nil); a.Status != http.StatusForbidden || a.code() != "non_gere" {
			t.Errorf("le service ne touche pas à une instance qu'il n'a pas créée : %d %v", a.Status, a.Body)
		}
		mustKubectl(t, "-n", data, "delete", "clusters.postgresql.cnpg.io", "a-la-main", "--wait=true", "--timeout=120s")
	})

	t.Run("08 une sauvegarde part vers le stockage objet", func(t *testing.T) {
		a := mustOK(t, api(t, "POST", "/v1/teams/"+team+"/instances/"+instance+"/backups", nil))
		backup, _ := a.data()["backup"].(string)
		eventually(t, "sauvegarde terminée", 4*time.Minute, func() string {
			list, _ := api(t, "GET", "/v1/teams/"+team+"/instances/"+instance+"/backups", nil).data()["backups"].([]any)
			for _, b := range list {
				if m := b.(map[string]any); m["backup"] == backup {
					if m["phase"] == "completed" {
						return ""
					}
					return fmt.Sprintf("phase=%v erreur=%v", m["phase"], m["error"])
				}
			}
			return "sauvegarde absente de la liste"
		})
	})

	t.Run("09 une suppression ne fait rien avant la confirmation, puis supprime tout", func(t *testing.T) {
		a := api(t, "DELETE", "/v1/teams/"+team+"/instances/"+instance, nil)
		token := a.token(t)
		plan := a.Body["plan"].(map[string]any)
		if plan["before"].(map[string]any)["last_backup"] == nil || !strings.Contains(fmt.Sprint(plan["warnings"]), "restore_instance") {
			t.Fatalf("le plan doit citer la dernière sauvegarde et le retour arrière : %v", plan)
		}
		if !strings.Contains(fmt.Sprint(plan["dry_run"]), "dryRun=All") {
			t.Fatalf("le plan doit avoir été validé à blanc : %v", plan["dry_run"])
		}
		time.Sleep(5 * time.Second)
		if got := mustKubectl(t, "-n", ns, "get", "cluster", instance, "-o", "jsonpath={.metadata.deletionTimestamp}"); got != "" {
			t.Fatal("l'instance est en cours de suppression avant la confirmation")
		}
		if a := api(t, "POST", "/v1/confirm", map[string]any{"token": "0000"}); a.Status != http.StatusForbidden {
			t.Fatalf("faux jeton : %d", a.Status)
		}
		// confirm_action takes a token and nothing else.
		if a := api(t, "POST", "/v1/confirm", map[string]any{"token": token, "instance": "autre"}); a.Status != http.StatusBadRequest {
			t.Fatalf("confirmation détournée : %d %v", a.Status, a.Body)
		}
		// The answer names the archive left behind: it is what a
		// restoration reads once the instance is gone.
		done := mustOK(t, api(t, "POST", "/v1/confirm", map[string]any{"token": token}))
		archive, _ = done.data()["archive"].(string)
		if !strings.HasPrefix(archive, instance+"-") || !strings.Contains(fmt.Sprint(plan["warnings"]), archive) {
			t.Fatalf("archive de l'instance supprimée : %q, plan %v", archive, plan["warnings"])
		}
		if a := api(t, "POST", "/v1/confirm", map[string]any{"token": token}); a.Status != http.StatusForbidden || a.code() != "jeton_invalide" {
			t.Fatalf("jeton rejoué : %d %v", a.Status, a.Body)
		}
		eventually(t, "instance, bases, pods, disques et Secret supprimés", 3*time.Minute, func() string {
			left := mustKubectl(t, "-n", ns, "get", "clusters.postgresql.cnpg.io,databases.postgresql.cnpg.io,pods,pvc", "-o", "name")
			if _, err := kubectl("", "-n", ns, "get", "secret", userSecret); err == nil {
				left += " secret/" + userSecret
			}
			return left
		})
	})

	t.Run("10 la suppression s'annule par restauration, elle aussi confirmée", func(t *testing.T) {
		body := map[string]any{"source_instance": instance, "instance": restored, "storage": "1Gi"}
		if a := api(t, "POST", "/v1/teams/"+team+"/restores", body); a.Status != http.StatusBadRequest {
			t.Fatalf("restauration sans archive d'une instance disparue : %d %v", a.Status, a.Body)
		}
		body["source_archive"] = archive
		token := api(t, "POST", "/v1/teams/"+team+"/restores", body).token(t)
		if out := mustKubectl(t, "-n", ns, "get", "clusters.postgresql.cnpg.io", "-o", "name"); out != "" {
			t.Fatalf("restauration lancée sans confirmation : %s", out)
		}
		mustOK(t, api(t, "POST", "/v1/confirm", map[string]any{"token": token}))
		waitReady(t, restored, 1)

		// The restored role keeps its old password, whose Secret went away
		// with the old instance. A new create_user gives a fresh Secret.
		a := mustOK(t, api(t, "POST", "/v1/teams/"+team+"/instances/"+restored+"/users", map[string]any{"user": "app"}))
		secret, _ := a.data()["secret"].(string)
		psqlEventually(t, restored, secret, "boutique", "select note from commandes where id = 42", "avant sauvegarde")
	})

	t.Run("11 le journal d'audit a tout gardé, sans jeton", func(t *testing.T) {
		entries, _ := mustOK(t, api(t, "GET", "/v1/audit?team="+team+"&limit=200", nil)).data()["entries"].([]any)
		seen := map[string]bool{}
		for _, e := range entries {
			m := e.(map[string]any)
			// The journal is the one of the whole service: on a cluster
			// that already served, it also holds the actions of others.
			if m["actor"] != "e2e" {
				continue
			}
			seen[fmt.Sprintf("%v:%v", m["tool"], m["outcome"])] = true
			args, _ := m["args"].(map[string]any)
			if m["tool"] == "delete_instance" && m["outcome"] == "ok" && args["instance"] == instance {
				before, _ := m["before"].(map[string]any)
				if m["confirmed"] != true || before["storage"] != "1Gi" || before["replicas"] != float64(2) {
					t.Errorf("la suppression doit garder l'état d'avant : %v", m)
				}
			}
		}
		for _, want := range []string{"create_instance:ok", "create_user:ok", "create_database:ok", "resize_instance:ok", "resize_instance:refused",
			"backup_instance:ok", "delete_instance:plan", "delete_instance:ok", "restore_instance:plan", "restore_instance:ok"} {
			if !seen[want] {
				t.Errorf("ligne d'audit absente : %s (vues : %v)", want, seen)
			}
		}
		logs := mustKubectl(t, "-n", "dbaas-agent", "logs", "deployment/dbaas-agent", "--tail=-1")
		if strings.Contains(logs, `"token":"`) && !strings.Contains(logs, `"token":"[masqué]"`) {
			t.Error("un jeton apparaît en clair dans les logs")
		}
	})

	t.Run("11 bis le service dit ce qu'il est et s'il est prêt, et journalise chaque requête", func(t *testing.T) {
		if a := api(t, "GET", "/readyz", nil); a.Status != 200 {
			t.Fatalf("/readyz : %d %v", a.Status, a.Body)
		}
		v := api(t, "GET", "/version", nil)
		if v.Status != 200 || v.Body["version"] == "" || v.Body["commit"] == "inconnu" || v.Body["date"] == "inconnue" {
			t.Fatalf("/version : %d %v", v.Status, v.Body)
		}
		big := map[string]any{"instance": "x", "storage": strings.Repeat("9", 100000)}
		if a := api(t, "POST", "/v1/teams/"+team+"/instances", big); a.Status != http.StatusRequestEntityTooLarge {
			t.Fatalf("corps trop gros : %d", a.Status)
		}
		logs := mustKubectl(t, "-n", "dbaas-agent", "logs", "deployment/dbaas-agent", "--tail=-1")
		for _, want := range []string{`"msg":"requête"`, `"path":"/v1/teams/paiement/instances"`, `"status":413`, `"user":"e2e"`, `"msg":"service démarré"`} {
			if !strings.Contains(logs, want) {
				t.Errorf("journal du service : %s absent", want)
			}
		}
		for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
			if !json.Valid([]byte(line)) {
				t.Errorf("ligne de journal qui n'est pas du JSON : %s", line)
				break
			}
		}
		// The pod of the service itself: where and how the platform wants it.
		spec := "jsonpath={.items[0].spec."
		for what, want := range map[string]string{
			"priorityClassName}": "dbaas-agent-low", "nodeSelector.node-pool}": "apps-b",
			"containers[0].resources.limits.memory}": "128Mi", "containers[0].resources.limits.cpu}": "250m",
			"containers[0].resources.requests.memory}": "32Mi", "containers[0].resources.requests.cpu}": "25m",
			"containers[0].securityContext.readOnlyRootFilesystem}": "true",
		} {
			if got := mustKubectl(t, "-n", "dbaas-agent", "get", "pods", "-l", "app.kubernetes.io/name=dbaas-agent", "-o", spec+what); got != want {
				t.Errorf("pod du service, %s = %q, attendu %q", strings.TrimSuffix(what, "}"), got, want)
			}
		}
		// And the operator, patched the same way.
		for what, want := range map[string]string{
			"priorityClassName}": "dbaas-agent-low", "nodeSelector.node-pool}": "apps-b",
			"containers[0].resources.limits.memory}": "256Mi", "containers[0].resources.requests.cpu}": "25m",
		} {
			if got := mustKubectl(t, "-n", "cnpg-system", "get", "pods", "-l", "app.kubernetes.io/name=cloudnative-pg", "-o", spec+what); got != want {
				t.Errorf("pod de l'opérateur, %s = %q, attendu %q", strings.TrimSuffix(what, "}"), got, want)
			}
		}
	})

	t.Run("12 le serveur MCP expose la liste blanche, sans confirm_action", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		session, err := mcp.NewClient(&mcp.Implementation{Name: "e2e", Version: "0"}, nil).
			Connect(ctx, &mcp.StreamableClientTransport{Endpoint: baseURL + "/mcp", DisableStandaloneSSE: true}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()
		list, err := session.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(list.Tools) != 14 {
			t.Fatalf("14 outils attendus, obtenu %d", len(list.Tools))
		}
		for _, tool := range list.Tools {
			if tool.Name == "confirm_action" {
				t.Fatal("confirm_action est exposé par MCP")
			}
		}
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "list_instances", Arguments: map[string]any{"team": team}})
		if err != nil || res.IsError {
			t.Fatalf("list_instances par MCP : %v %+v", err, res)
		}
		if text := res.Content[0].(*mcp.TextContent).Text; !strings.Contains(text, restored) {
			t.Fatalf("l'instance restaurée devrait être listée : %s", text)
		}
	})
}

func rawGet(t *testing.T, path string) string {
	t.Helper()
	resp, err := http.Get(baseURL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return string(raw)
}
