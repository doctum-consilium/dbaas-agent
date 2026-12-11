package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/doctum-consilium/dbaas-agent/internal/core"
	"github.com/doctum-consilium/dbaas-agent/internal/metrics"
	"github.com/doctum-consilium/dbaas-agent/internal/testkit"
)

type client struct {
	t       *testing.T
	handler http.Handler
	headers map[string]string
}

// do sends a request and decodes the JSON answer.
func (c client) do(method, path, body string) (int, map[string]any) {
	c.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("X-Actor", "alice")
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	c.handler.ServeHTTP(rec, req)
	out := map[string]any{}
	if strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			c.t.Fatalf("%s %s : JSON illisible : %s", method, path, rec.Body.String())
		}
	} else {
		out["raw"] = rec.Body.String()
	}
	return rec.Code, out
}

func code(body map[string]any) string {
	e, _ := body["error"].(map[string]any)
	s, _ := e["code"].(string)
	return s
}

func newClient(t *testing.T) (client, *testkit.Kit) {
	m := metrics.New()
	kit := testkit.New(t, func(o *core.Options) { o.Observer = m })
	m.Watch(kit.Service)
	return client{t: t, handler: New(kit.Service, Options{Metrics: m.Handler()})}, kit
}

func TestEveryRouteTargetsAToolOfTheAllowlist(t *testing.T) {
	kit := testkit.New(t)
	allowed := map[string]bool{}
	for _, spec := range kit.Service.Tools() {
		allowed[spec.Name] = true
	}
	routed := map[string]bool{}
	for _, r := range Routes {
		if !allowed[r.Tool] {
			t.Errorf("la route %q vise %q, hors liste blanche", r.Pattern, r.Tool)
		}
		routed[r.Tool] = true
	}
	for name := range allowed {
		if !routed[name] {
			t.Errorf("l'outil %s n'a pas de route REST", name)
		}
	}
}

type oneTool struct{}

func (oneTool) Tools() []core.ToolSpec { return []core.ToolSpec{{Name: "get_quota"}} }
func (oneTool) Call(_ context.Context, _ string, _ map[string]any) (*core.Result, error) {
	return nil, nil
}

func TestRouteOutsideAllowlistPanicsAtStart(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("une route vers un outil absent de la liste blanche doit empêcher le démarrage")
		}
	}()
	New(oneTool{}, Options{})
}

func TestUnknownToolIs404(t *testing.T) {
	c, kit := newClient(t)
	status, body := c.do("POST", "/v1/tools/exec_sql", `{"team":"paiement"}`)
	if status != http.StatusNotFound || code(body) != core.CodeUnknownTool {
		t.Fatalf("%d %v", status, body)
	}
	if status, _ := c.do("POST", "/v1/teams/paiement/shell", ""); status != http.StatusNotFound {
		t.Fatalf("chemin inconnu : %d", status)
	}
	if len(kit.Fake.Writes()) != 0 {
		t.Fatal("le cluster a été touché")
	}
}

func TestFullLifecycleOverREST(t *testing.T) {
	c, kit := newClient(t)

	status, body := c.do("POST", "/v1/teams/paiement/instances", `{"instance":"paiement-db","storage":"5Gi"}`)
	if status != http.StatusOK || body["status"] != core.StatusOK {
		t.Fatalf("création : %d %v", status, body)
	}
	status, body = c.do("POST", "/v1/teams/paiement/instances/paiement-db/users", `{"user":"app"}`)
	secret, _ := body["data"].(map[string]any)["secret"].(string)
	if status != http.StatusOK || secret == "" {
		t.Fatalf("utilisateur : %d %v", status, body)
	}
	stored, _ := kit.Fake.SecretForTest("team-paiement", secret)
	raw, _ := json.Marshal(body)
	if stored.Data["password"] == "" || bytes.Contains(raw, []byte(stored.Data["password"])) {
		t.Fatal("le mot de passe ne doit pas sortir par l'API")
	}
	if status, body = c.do("POST", "/v1/teams/paiement/instances/paiement-db/databases", `{"database":"shop","owner":"app"}`); status != http.StatusOK {
		t.Fatalf("base : %d %v", status, body)
	}
	status, body = c.do("GET", "/v1/teams/paiement/instances/paiement-db", "")
	if status != http.StatusOK || len(body["data"].(map[string]any)["databases"].([]any)) != 1 {
		t.Fatalf("lecture : %d %v", status, body)
	}
	if status, body = c.do("PATCH", "/v1/teams/paiement/instances/paiement-db", `{"replicas":2}`); status != http.StatusOK {
		t.Fatalf("redimensionnement : %d %v", status, body)
	}
	status, body = c.do("GET", "/v1/teams/paiement/quota", "")
	if used := body["data"].(map[string]any)["used"].(map[string]any); status != http.StatusOK || used["storage"] != "10Gi" {
		t.Fatalf("quota : %d %v", status, body)
	}

	// Quota refusal: 403 with a clear message.
	status, body = c.do("POST", "/v1/teams/paiement/instances", `{"instance":"grosse","storage":"50Gi"}`)
	if status != http.StatusForbidden || code(body) != core.CodeQuotaExceeded {
		t.Fatalf("quota : %d %v", status, body)
	}

	// Deletion: 202 and a token, then /v1/confirm.
	status, body = c.do("DELETE", "/v1/teams/paiement/instances/paiement-db", "")
	if status != http.StatusAccepted || body["status"] != core.StatusConfirmationRequired {
		t.Fatalf("suppression : %d %v", status, body)
	}
	token := body["plan"].(map[string]any)["token"].(string)
	if status, _ = c.do("GET", "/v1/teams/paiement/instances/paiement-db", ""); status != http.StatusOK {
		t.Fatal("l'instance a disparu avant la confirmation")
	}
	if status, body = c.do("POST", "/v1/confirm", `{"token":"`+token+`"}`); status != http.StatusOK {
		t.Fatalf("confirmation : %d %v", status, body)
	}
	if status, body = c.do("POST", "/v1/confirm", `{"token":"`+token+`"}`); status != http.StatusForbidden || code(body) != core.CodeTokenInvalid {
		t.Fatalf("jeton rejoué : %d %v", status, body)
	}
	if status, body = c.do("GET", "/v1/teams/paiement/instances/paiement-db", ""); status != http.StatusNotFound {
		t.Fatalf("après suppression : %d %v", status, body)
	}

	status, body = c.do("GET", "/v1/audit?team=paiement&limit=3", "")
	entries := body["data"].(map[string]any)["entries"].([]any)
	if status != http.StatusOK || len(entries) != 3 || entries[0].(map[string]any)["actor"] != "alice" {
		t.Fatalf("audit : %d %v", status, body)
	}
}

func TestPathWinsOverBody(t *testing.T) {
	c, kit := newClient(t)
	// The body tries to aim at another team than the URL.
	status, body := c.do("POST", "/v1/teams/paiement/instances", `{"team":"data","instance":"db","storage":"1Gi"}`)
	if status != http.StatusOK {
		t.Fatalf("%d %v", status, body)
	}
	if list, _ := kit.Fake.List(t.Context(), "Cluster", "team-data"); len(list) != 0 {
		t.Fatal("le corps a détourné la requête vers une autre équipe")
	}
}

func TestBadRequests(t *testing.T) {
	c, _ := newClient(t)
	for name, tc := range map[string]struct {
		method, path, body string
		status             int
		code               string
	}{
		"JSON cassé":                     {"POST", "/v1/teams/paiement/instances", `{"instance":`, 400, core.CodeInvalidArguments},
		"argument inconnu":               {"POST", "/v1/teams/paiement/instances", `{"instance":"a","storage":"1Gi","root":true}`, 400, core.CodeInvalidArguments},
		"équipe inconnue":                {"GET", "/v1/teams/pirates/instances", "", 403, core.CodeUnknownTeam},
		"instance absente":               {"GET", "/v1/teams/paiement/instances/fantome", "", 404, core.CodeNotFound},
		"limite non entier":              {"GET", "/v1/audit?limit=beaucoup", "", 400, core.CodeInvalidArguments},
		"sauvegarde sans stockage objet": {"POST", "/v1/teams/paiement/restores", `{"source_instance":"a","instance":"b"}`, 501, core.CodeNotConfigured},
	} {
		status, body := c.do(tc.method, tc.path, tc.body)
		if status != tc.status || code(body) != tc.code {
			t.Errorf("%s : %d %v", name, status, body)
		}
	}
}

func TestHealthToolsAndMetrics(t *testing.T) {
	c, _ := newClient(t)
	if status, body := c.do("GET", "/healthz", ""); status != 200 || body["status"] != "ok" {
		t.Fatalf("healthz : %d %v", status, body)
	}
	status, body := c.do("GET", "/v1/tools", "")
	if status != 200 || len(body["tools"].([]any)) != 15 {
		t.Fatalf("tools : %d %v", status, body)
	}
	c.do("POST", "/v1/teams/paiement/instances", `{"instance":"db","storage":"5Gi","replicas":2}`)
	c.do("POST", "/v1/teams/paiement/instances", `{"instance":"grosse","storage":"50Gi"}`)
	c.do("DELETE", "/v1/teams/paiement/instances/db", "")
	_, body = c.do("GET", "/metrics", "")
	text := body["raw"].(string)
	for _, want := range []string{
		`dbaas_tool_calls_total{outcome="ok",tool="create_instance"} 1`,
		`dbaas_tool_calls_total{outcome="refused",tool="create_instance"} 1`,
		`dbaas_tool_calls_total{outcome="plan",tool="delete_instance"} 1`,
		`dbaas_quota_refusals_total{resource="storage",team="paiement"} 1`,
		`dbaas_instances{team="paiement"} 1`,
		`dbaas_instances{team="data"} 0`,
		`dbaas_storage_requested_bytes{team="paiement"} 1.073741824e+10`,
		`dbaas_cpu_requested_cores{team="paiement"} 1`,
		`dbaas_pending_confirmations 1`,
		`dbaas_cluster_reachable 1`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("métrique absente : %s", want)
		}
	}
}

func TestBearerTokenProtectsTheAPIWhenSet(t *testing.T) {
	kit := testkit.New(t)
	c := client{t: t, handler: New(kit.Service, Options{Token: "s3same"})}
	if status, body := c.do("GET", "/v1/tools", ""); status != http.StatusUnauthorized || code(body) != "non_authentifie" {
		t.Fatalf("sans jeton : %d %v", status, body)
	}
	c.headers = map[string]string{"Authorization": "Bearer mauvais"}
	if status, _ := c.do("GET", "/v1/tools", ""); status != http.StatusUnauthorized {
		t.Fatalf("mauvais jeton : %d", status)
	}
	c.headers = map[string]string{"Authorization": "Bearer s3same"}
	if status, _ := c.do("GET", "/v1/tools", ""); status != http.StatusOK {
		t.Fatalf("bon jeton : %d", status)
	}
	c.headers = nil
	if status, _ := c.do("GET", "/healthz", ""); status != http.StatusOK {
		t.Fatal("la sonde de santé doit rester ouverte")
	}
}

func TestActorComesFromTheHeader(t *testing.T) {
	for header, want := range map[string]string{"": "anonyme", " bob ": "bob", "eve\nfaux": "evefaux", strings.Repeat("x", 100): strings.Repeat("x", 64)} {
		req := httptest.NewRequest("GET", "/", nil)
		req.Header["X-Actor"] = []string{header}
		if got := Actor(req); got != want {
			t.Errorf("Actor(%q) = %q, attendu %q", header, got, want)
		}
	}
}
