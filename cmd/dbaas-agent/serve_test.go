package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"
)

// SIGTERM is a cancelled context. The request in flight must finish, no
// new one may enter, and run must return without error.
func TestServiceStopsCleanlyAndLetsRequestsFinish(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-release
		io.WriteString(w, "fini")
	})
	ctx, sigterm := context.WithCancel(context.Background())
	var logs bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, listener, handler, 5*time.Second, slog.New(slog.NewJSONHandler(&logs, nil)))
	}()

	answer := make(chan string, 1)
	go func() {
		resp, err := http.Get("http://" + listener.Addr().String() + "/")
		if err != nil {
			answer <- "erreur : " + err.Error()
			return
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		answer <- string(raw)
	}()
	<-entered
	sigterm()
	select {
	case err := <-done:
		t.Fatalf("le service s'est arrêté avant la fin de la requête en cours : %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	if got := <-answer; got != "fini" {
		t.Fatalf("la requête en cours a été coupée : %s", got)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("arrêt : %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("le service ne s'arrête pas")
	}
	if _, err := http.Get("http://" + listener.Addr().String() + "/"); err == nil {
		t.Fatal("le service accepte encore des connexions après l'arrêt")
	}
	if !strings.Contains(logs.String(), "service arrêté proprement") {
		t.Fatalf("journal d'arrêt : %s", logs.String())
	}
}

func TestTeamsCommandRendersWhatTheAdministratorApplies(t *testing.T) {
	path := filepath.Join(t.TempDir(), "quotas.yaml")
	if err := os.WriteFile(path, []byte("defaults: {instances: 2, storage: 20Gi, cpu: \"2\", memory: 4Gi}\nteams: {paiement: {}, data: {instances: 1}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QUOTAS_FILE", path)
	t.Setenv("INSTANCE_MAX_MEMORY", "1Gi")
	var out bytes.Buffer
	if err := teams([]string{"--service-namespace", "plateforme"}, &out); err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for _, doc := range strings.Split(out.String(), "\n---\n")[1:] {
		var o struct {
			Kind     string
			Metadata struct{ Name, Namespace string }
			Spec     struct {
				Hard   map[string]string
				Limits []struct{ Max map[string]string }
			}
			Subjects []struct{ Namespace string }
		}
		if err := yaml.Unmarshal([]byte(doc), &o); err != nil {
			t.Fatalf("YAML invalide : %v\n%s", err, doc)
		}
		kinds[o.Kind]++
		switch {
		case o.Kind == "ResourceQuota" && o.Metadata.Namespace == "team-data":
			if o.Spec.Hard["count/clusters.postgresql.cnpg.io"] != "1" || o.Spec.Hard["limits.memory"] != "4Gi" {
				t.Errorf("ResourceQuota de data : %v", o.Spec.Hard)
			}
		case o.Kind == "LimitRange":
			if o.Spec.Limits[0].Max["memory"] != "1Gi" {
				t.Errorf("le LimitRange suit INSTANCE_MAX_MEMORY : %v", o.Spec.Limits)
			}
		case o.Kind == "RoleBinding":
			if o.Subjects[0].Namespace != "plateforme" {
				t.Errorf("RoleBinding : %v", o.Subjects)
			}
		}
	}
	for _, kind := range []string{"Namespace", "RoleBinding", "ResourceQuota", "LimitRange"} {
		if kinds[kind] != 2 {
			t.Errorf("2 %s attendus (un par équipe), obtenu %d", kind, kinds[kind])
		}
	}
	out.Reset()
	if err := teams([]string{"--team", "pirates"}, &out); err == nil {
		t.Fatal("une équipe non déclarée n'a pas de manifeste")
	}
}
