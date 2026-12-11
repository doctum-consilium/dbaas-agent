// Package deploy_test checks the Kubernetes manifests themselves: the
// RBAC guardrail is a file, so the file is what gets tested.
package deploy_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

type rule struct {
	APIGroups     []string `json:"apiGroups"`
	Resources     []string `json:"resources"`
	Verbs         []string `json:"verbs"`
	ResourceNames []string `json:"resourceNames"`
}

type object struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"metadata"`
	Rules   []rule `json:"rules"`
	RoleRef struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
	} `json:"roleRef"`
	Spec map[string]any `json:"spec"`
}

// load reads every object of every YAML file under deploy/kustomize.
func load(t *testing.T) []object {
	t.Helper()
	var out []object
	err := filepath.Walk("kustomize", func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(path, ".yaml") {
			return err
		}
		// The operator's own manifest, downloaded next to its patch, is
		// not ours to test.
		if strings.HasPrefix(filepath.Base(path), "cnpg-") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, doc := range strings.Split(string(raw), "\n---") {
			var o object
			if err := yaml.Unmarshal([]byte(doc), &o); err != nil {
				t.Fatalf("%s : %v", path, err)
			}
			if o.Kind != "" {
				out = append(out, o)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func has(list []string, value string) bool {
	for _, v := range list {
		if v == value {
			return true
		}
	}
	return false
}

const cnpgGroup = "postgresql.cnpg.io"

func TestRBACNeverReadsSecretsNorDeletesOutsideCNPG(t *testing.T) {
	roles := 0
	for _, o := range load(t) {
		if o.Kind != "ClusterRole" && o.Kind != "Role" {
			continue
		}
		roles++
		for _, r := range o.Rules {
			where := o.Kind + "/" + o.Metadata.Name
			// No wildcard, anywhere.
			for _, list := range [][]string{r.APIGroups, r.Resources, r.Verbs} {
				if has(list, "*") {
					t.Errorf("%s : joker interdit dans %+v", where, r)
				}
			}
			for _, res := range r.Resources {
				// Secrets: create, and nothing else.
				if strings.HasPrefix(res, "secrets") {
					for _, verb := range r.Verbs {
						if verb != "create" {
							t.Errorf("%s : verbe « %s » interdit sur les Secrets", where, verb)
						}
					}
				}
				// The quota of a team namespace: read by name, never
				// written. The service cannot loosen its own limit.
				if res == "resourcequotas" || res == "limitranges" {
					if len(r.Verbs) != 1 || r.Verbs[0] != "get" || len(r.ResourceNames) != 1 || r.ResourceNames[0] != "dbaas-agent" {
						t.Errorf("%s : sur %s, seul « get » de l'objet « dbaas-agent » est permis : %+v", where, res, r)
					}
				}
				// No shell, no logs, no port-forward, no impersonation.
				for _, forbidden := range []string{"pods/exec", "pods/attach", "pods/portforward", "pods/log", "pods", "serviceaccounts/token", "namespaces", "roles", "rolebindings", "clusterroles", "clusterrolebindings"} {
					if res == forbidden {
						t.Errorf("%s : ressource interdite « %s »", where, res)
					}
				}
			}
			// delete: only on CloudNativePG objects.
			if has(r.Verbs, "delete") || has(r.Verbs, "deletecollection") {
				if len(r.APIGroups) != 1 || r.APIGroups[0] != cnpgGroup {
					t.Errorf("%s : delete accordé hors de %s : %+v", where, cnpgGroup, r)
				}
				if has(r.Verbs, "deletecollection") {
					t.Errorf("%s : deletecollection interdit", where)
				}
			}
			for _, verb := range []string{"impersonate", "escalate", "bind", "watch"} {
				if has(r.Verbs, verb) {
					t.Errorf("%s : verbe interdit « %s »", where, verb)
				}
			}
		}
	}
	if roles != 2 {
		t.Fatalf("attendu 2 rôles (cluster, équipe), trouvé %d : un rôle ajouté doit être relu", roles)
	}
}

func TestClusterWideRoleIsReadOnly(t *testing.T) {
	for _, o := range load(t) {
		if o.Kind != "ClusterRoleBinding" {
			continue
		}
		if o.RoleRef.Name != "dbaas-agent-cluster" {
			t.Errorf("ClusterRoleBinding/%s lie « %s » à tout le cluster : seul le rôle de lecture peut l'être", o.Metadata.Name, o.RoleRef.Name)
		}
	}
	for _, o := range load(t) {
		if o.Kind == "ClusterRole" && o.Metadata.Name == "dbaas-agent-cluster" {
			for _, r := range o.Rules {
				for _, verb := range r.Verbs {
					if verb != "get" && verb != "list" {
						t.Errorf("le rôle lié à tout le cluster doit rester en lecture : %+v", r)
					}
				}
			}
		}
	}
}

func TestWriteRightsAreBoundOnlyInTeamNamespaces(t *testing.T) {
	bindings := 0
	for _, o := range load(t) {
		if o.Kind != "RoleBinding" {
			continue
		}
		bindings++
		if !strings.HasPrefix(o.Metadata.Namespace, "team-") {
			t.Errorf("RoleBinding/%s dans « %s » : les droits d'écriture ne se lient que dans un namespace team-*", o.Metadata.Name, o.Metadata.Namespace)
		}
		if o.RoleRef.Name != "dbaas-agent-team" {
			t.Errorf("RoleBinding/%s lie un rôle inattendu : %s", o.Metadata.Name, o.RoleRef.Name)
		}
	}
	if bindings == 0 {
		t.Fatal("aucun RoleBinding trouvé : le test ne prouve rien")
	}
}

func TestServiceRunsUnprivileged(t *testing.T) {
	raw, err := os.ReadFile("kustomize/base/deployment.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"runAsNonRoot: true", "readOnlyRootFilesystem: true", "allowPrivilegeEscalation: false",
		`drop: ["ALL"]`, "type: RuntimeDefault", "serviceAccountName: dbaas-agent",
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("deployment.yaml : « %s » manquant", want)
		}
	}
}

func TestNoCredentialInManifests(t *testing.T) {
	for _, o := range load(t) {
		if o.Kind == "Secret" {
			t.Errorf("Secret/%s écrit dans le dépôt : les identifiants de démo sont tirés au hasard par le script", o.Metadata.Name)
		}
	}
}
