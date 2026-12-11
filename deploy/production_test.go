package deploy_test

import (
	"bytes"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/doctum-consilium/dbaas-agent/internal/config"
	"github.com/doctum-consilium/dbaas-agent/internal/core"
	"github.com/doctum-consilium/dbaas-agent/internal/quota"
)

var update = flag.Bool("update", false, "réécrit les teams.yaml à partir des quotas et des plafonds de chaque overlay")

type obj = map[string]any

func parse(t *testing.T, raw []byte, where string) []obj {
	t.Helper()
	var out []obj
	for _, doc := range strings.Split("\n"+string(raw), "\n---") {
		var o obj
		if err := yaml.Unmarshal([]byte(doc), &o); err != nil {
			t.Fatalf("%s : %v", where, err)
		}
		if o["kind"] != nil {
			out = append(out, o)
		}
	}
	return out
}

// build renders a kustomization the way `kubectl apply -k` would. It is a
// local computation: no cluster is contacted, and no kubeconfig is read.
func build(t *testing.T, dir string) []obj {
	t.Helper()
	if _, err := exec.LookPath("kubectl"); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("kubectl est nécessaire pour construire les manifestes")
		}
		t.Skip("kubectl absent : manifestes non construits")
	}
	cmd := exec.Command("kubectl", "kustomize", dir)
	cmd.Env = append(os.Environ(), "KUBECONFIG="+os.DevNull)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		t.Fatalf("kubectl kustomize %s : %v\n%s", dir, err, errOut.String())
	}
	return parse(t, out.Bytes(), dir)
}

func str(o obj, path ...string) string {
	v, _, _ := unstructured.NestedString(o, path...)
	return v
}

// number reads a YAML number, which comes out of the parser as a float.
func number(o obj, path ...string) float64 {
	v, _, _ := unstructured.NestedFieldNoCopy(o, path...)
	f, _ := v.(float64)
	return f
}

func find(objects []obj, kind, name string) obj {
	for _, o := range objects {
		if o["kind"] == kind && str(o, "metadata", "name") == name {
			return o
		}
	}
	return nil
}

// containers returns the containers and init containers of a workload.
func containers(o obj) []obj {
	var out []obj
	for _, field := range []string{"initContainers", "containers"} {
		list, _, _ := unstructured.NestedSlice(o, "spec", "template", "spec", field)
		for _, c := range list {
			out = append(out, c.(obj))
		}
	}
	return out
}

func checkBounded(t *testing.T, where string, c obj) {
	t.Helper()
	for _, path := range [][]string{{"requests", "cpu"}, {"requests", "memory"}, {"limits", "cpu"}, {"limits", "memory"}} {
		value := str(c, append([]string{"resources"}, path...)...)
		if q, err := resource.ParseQuantity(value); err != nil || q.Sign() <= 0 {
			t.Errorf("%s, conteneur %v : resources.%s manquant", where, c["name"], strings.Join(path, "."))
		}
	}
}

var overlays = []string{"kustomize/base", "kustomize/overlays/k3d", "kustomize/overlays/production-example"}

// A container without a limit can take a whole node. None may ship.
func TestEveryContainerHasRequestsAndLimits(t *testing.T) {
	for _, dir := range overlays {
		workloads := 0
		for _, o := range build(t, dir) {
			if o["kind"] != "Deployment" && o["kind"] != "StatefulSet" && o["kind"] != "DaemonSet" && o["kind"] != "Job" {
				continue
			}
			workloads++
			for _, c := range containers(o) {
				checkBounded(t, dir+" "+str(o, "metadata", "name"), c)
			}
		}
		if workloads == 0 {
			t.Errorf("%s : aucun Deployment trouvé, le test ne prouve rien", dir)
		}
	}
	// The operator's patch is checked as written: its base is downloaded,
	// not stored here.
	raw, err := os.ReadFile("kustomize/overlays/production-example/cnpg-operator/operator-patch.yaml")
	if err != nil {
		t.Fatal(err)
	}
	patch := parse(t, raw, "operator-patch.yaml")[0]
	if str(patch, "metadata", "name") != "cnpg-controller-manager" || str(patch, "metadata", "namespace") != "cnpg-system" {
		t.Fatalf("le patch doit viser le Deployment de l'opérateur : %v", patch["metadata"])
	}
	for _, c := range containers(patch) {
		checkBounded(t, "patch de l'opérateur", c)
		if c["name"] != "manager" {
			t.Errorf("conteneur inattendu dans le patch de l'opérateur : %v", c["name"])
		}
	}
	spec, _, _ := unstructured.NestedMap(patch, "spec", "template", "spec")
	if spec["priorityClassName"] == nil || spec["nodeSelector"] == nil {
		t.Errorf("le patch de l'opérateur doit poser une priorité et un nodeSelector : %v", spec)
	}
}

func env(deployment obj) map[string]string {
	out := map[string]string{}
	for _, c := range containers(deployment) {
		list, _, _ := unstructured.NestedSlice(c, "env")
		for _, e := range list {
			out[str(e.(obj), "name")] = str(e.(obj), "value")
		}
	}
	return out
}

func TestProductionExampleIsSmallLowPriorityAndClosed(t *testing.T) {
	objects := build(t, "kustomize/overlays/production-example")
	d := find(objects, "Deployment", "dbaas-agent")
	if d == nil {
		t.Fatal("Deployment absent")
	}
	if n := number(d, "spec", "replicas"); n != 1 {
		t.Errorf("un seul exemplaire attendu, obtenu %v", n)
	}
	c := containers(d)[0]
	for path, want := range map[string]string{"requests.cpu": "25m", "requests.memory": "32Mi", "limits.cpu": "250m", "limits.memory": "128Mi"} {
		if got := str(c, append([]string{"resources"}, strings.Split(path, ".")...)...); got != want {
			t.Errorf("resources.%s = %q, attendu %q", path, got, want)
		}
	}
	for path, want := range map[string]any{"readOnlyRootFilesystem": true, "allowPrivilegeEscalation": false, "runAsNonRoot": true} {
		if got, _, _ := unstructured.NestedFieldNoCopy(c, "securityContext", path); got != want {
			t.Errorf("securityContext.%s = %v", path, got)
		}
	}
	if drop, _, _ := unstructured.NestedStringSlice(c, "securityContext", "capabilities", "drop"); len(drop) != 1 || drop[0] != "ALL" {
		t.Errorf("toutes les capacités doivent être retirées : %v", drop)
	}
	if str(c, "readinessProbe", "httpGet", "path") != "/readyz" || str(c, "livenessProbe", "httpGet", "path") != "/healthz" {
		t.Error("les deux sondes doivent être distinctes : /readyz et /healthz")
	}
	if selector, _, _ := unstructured.NestedStringMap(d, "spec", "template", "spec", "nodeSelector"); len(selector) == 0 {
		t.Error("le service doit être épinglé à un groupe de nœuds")
	}

	// The priority classes: negative, and never preempting.
	used := map[string]bool{str(d, "spec", "template", "spec", "priorityClassName"): true}
	settings := env(d)
	used[settings["INSTANCE_PRIORITY_CLASS"]] = true
	for name := range used {
		pc := find(objects, "PriorityClass", name)
		if pc == nil {
			t.Errorf("PriorityClass « %s » utilisée mais absente de l'overlay", name)
			continue
		}
		if number(pc, "value") >= 0 || str(pc, "preemptionPolicy") != "Never" || pc["globalDefault"] == true {
			t.Errorf("PriorityClass %s : valeur négative et preemptionPolicy Never attendues : %v", name, pc)
		}
	}

	// What the platform imposes on instances.
	for name, want := range map[string]string{"MAX_REPLICAS_PER_INSTANCE": "1", "REQUIRE_USER": "true", "TRUSTED_USER_HEADER": "X-Auth-Request-Email"} {
		if settings[name] != want {
			t.Errorf("%s = %q, attendu %q", name, settings[name], want)
		}
	}
	for _, name := range []string{"INSTANCE_NODE_SELECTOR", "INSTANCE_MAX_CPU", "INSTANCE_MAX_MEMORY", "INSTANCE_MAX_STORAGE", "GOMEMLIMIT", "KUBE_QPS", "RATE_LIMIT_PER_MINUTE"} {
		if settings[name] == "" {
			t.Errorf("%s doit être réglé dans l'exemple de production", name)
		}
	}
	if _, err := config.LoadFrom(func(name string) string { return settings[name] }); err != nil {
		t.Errorf("les réglages de l'exemple ne se chargent pas : %v", err)
	}

	// Closed network: both directions, no rule open to everyone.
	np := find(objects, "NetworkPolicy", "dbaas-agent")
	types, _, _ := unstructured.NestedStringSlice(np, "spec", "policyTypes")
	sort.Strings(types)
	if !reflect.DeepEqual(types, []string{"Egress", "Ingress"}) {
		t.Errorf("la NetworkPolicy doit fermer l'entrée et la sortie : %v", types)
	}
	ingress, _, _ := unstructured.NestedSlice(np, "spec", "ingress")
	for _, rule := range ingress {
		peers, _, _ := unstructured.NestedSlice(rule.(obj), "from")
		if len(peers) == 0 {
			t.Error("règle d'entrée ouverte à tous")
		}
		for _, peer := range peers {
			if _, scoped := peer.(obj)["namespaceSelector"]; !scoped {
				t.Errorf("en production, l'entrée se limite au proxy et aux métriques, pas à tout le namespace : %v", peer)
			}
		}
	}
	egress, _, _ := unstructured.NestedSlice(np, "spec", "egress")
	for _, rule := range egress {
		if ports, _, _ := unstructured.NestedSlice(rule.(obj), "ports"); len(ports) == 0 {
			t.Error("règle de sortie ouverte sur tous les ports")
		}
	}

	// Generic: no real registry, no credential.
	for _, o := range objects {
		if o["kind"] == "Secret" {
			t.Errorf("Secret/%s dans l'exemple", str(o, "metadata", "name"))
		}
		for _, c := range containers(o) {
			if image := str(c, "image"); !strings.HasPrefix(image, "registry.example.org/") {
				t.Errorf("image hors du registre d'exemple : %s", image)
			}
		}
	}
}

// Every team namespace of every overlay carries the ResourceQuota and the
// LimitRange that follow from its quota file and from the limits of the
// overlay. Run `go test ./deploy -run TestTeamNamespaces -update` after a
// change of quota.
func TestTeamNamespacesCarryQuotaAndLimitRange(t *testing.T) {
	for _, dir := range []string{"kustomize/overlays/k3d", "kustomize/overlays/production-example"} {
		quotas, err := quota.Load(filepath.Join(dir, "quotas.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join(dir, "deployment-patch.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		settings := env(parse(t, raw, dir)[0])
		cfg, err := config.LoadFrom(func(name string) string { return settings[name] })
		if err != nil {
			t.Fatalf("%s : %v", dir, err)
		}
		var want bytes.Buffer
		if err := core.WriteTeamManifest(&want, quotas, cfg.Platform, quotas.TeamNames(), "dbaas-agent"); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "teams.yaml")
		if *update {
			if err := os.WriteFile(path, want.Bytes(), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		have, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(parse(t, have, path), parse(t, want.Bytes(), "rendu")) {
			t.Errorf("%s ne suit plus les quotas ni les plafonds de l'overlay : relancez avec -update", path)
		}

		// And what Kubernetes will really receive.
		built := build(t, dir)
		for _, team := range quotas.TeamNames() {
			ns := core.Namespace(team)
			hard, _ := quotas.Hard(team)
			var rq, lr obj
			for _, o := range built {
				if str(o, "metadata", "namespace") == ns && str(o, "metadata", "name") == core.GuardName {
					switch o["kind"] {
					case "ResourceQuota":
						rq = o
					case "LimitRange":
						lr = o
					}
				}
			}
			if rq == nil || lr == nil {
				t.Errorf("%s : le namespace %s doit porter un ResourceQuota et un LimitRange", dir, ns)
				continue
			}
			got, _, _ := unstructured.NestedStringMap(rq, "spec", "hard")
			if !reflect.DeepEqual(got, hard) {
				t.Errorf("%s : ResourceQuota de %s = %v, quota de l'équipe = %v", dir, ns, got, hard)
			}
		}
	}
}
