package httpapi

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/doctum-consilium/dbaas-agent/internal/core"
	"github.com/doctum-consilium/dbaas-agent/internal/quota"
	"github.com/doctum-consilium/dbaas-agent/internal/testkit"
)

const proxyHeader = "X-Auth-Request-Email"

func TestIdentityComesFromTheDeclaredHeaderByDefault(t *testing.T) {
	for header, want := range map[string]string{"": "", " bob ": "bob", "eve\nfaux": "evefaux", strings.Repeat("x", 200): strings.Repeat("x", 128)} {
		req := httptest.NewRequest("GET", "/", nil)
		req.Header["X-Actor"] = []string{header}
		if got := (Identity{}).Of(req); got != want {
			t.Errorf("Of(%q) = %q, attendu %q", header, got, want)
		}
	}
}

// With a trusted header, the user is what the proxy says. X-Actor, which
// any caller can write, no longer counts.
func TestTrustedHeaderWinsOverTheDeclaration(t *testing.T) {
	kit := testkit.New(t)
	c := client{t: t, handler: New(kit.Service, Options{Identity: Identity{TrustedHeader: proxyHeader}})}
	c.headers = map[string]string{proxyHeader: "alice@example.org", "X-Actor": "root"}
	if status, _ := c.do("GET", "/v1/teams/paiement/quota", ""); status != http.StatusOK {
		t.Fatalf("lecture : %d", status)
	}
	if journal := kit.Journal.String(); !strings.Contains(journal, `"actor":"alice@example.org"`) || strings.Contains(journal, "root") {
		t.Fatalf("l'audit doit porter l'identité transmise par le proxy : %s", journal)
	}
	// No proxy header: the declared name is not a fallback.
	kit.Journal.Reset()
	c.headers = map[string]string{"X-Actor": "root"}
	c.do("GET", "/v1/teams/paiement/quota", "")
	if journal := kit.Journal.String(); !strings.Contains(journal, `"actor":"anonyme"`) {
		t.Fatalf("sans en-tête de confiance, l'appelant est anonyme : %s", journal)
	}
}

func TestRequireUserRefusesARequestWithoutIdentity(t *testing.T) {
	kit := testkit.New(t)
	c := client{t: t, handler: New(kit.Service, Options{Identity: Identity{TrustedHeader: proxyHeader, Required: true}})}
	c.headers = map[string]string{"X-Actor": "alice"} // the client's default header is not the trusted one
	for _, path := range []string{"/v1/tools", "/v1/teams/paiement/instances", "/v1/audit"} {
		status, body := c.do("GET", path, "")
		if status != http.StatusUnauthorized || code(body) != CodeUnauthenticated {
			t.Errorf("%s sans identité : %d %v", path, status, body)
		}
	}
	if status, body := c.do("POST", "/mcp", `{}`); status != http.StatusUnauthorized {
		t.Errorf("/mcp sans identité : %d %v", status, body)
	}
	if kit.Journal.Len() != 0 {
		t.Fatal("une requête sans identité ne doit pas atteindre le service")
	}
	c.headers = map[string]string{proxyHeader: "alice@example.org"}
	if status, _ := c.do("GET", "/v1/tools", ""); status != http.StatusOK {
		t.Fatalf("avec identité : %d", status)
	}
	// The probes stay open: the kubelet has no identity.
	c.headers = nil
	for _, path := range []string{"/healthz", "/readyz", "/version"} {
		if status, _ := c.do("GET", path, ""); status != http.StatusOK {
			t.Errorf("%s doit rester ouvert : %d", path, status)
		}
	}
}

const membersQuotas = testkit.Quotas + `
team_members:
  alice@example.org: [paiement]
  ops@example.org: ["*"]
`

func TestAUserOnlyActsForTheirTeamsOverHTTP(t *testing.T) {
	quotas, err := quota.Parse([]byte(membersQuotas))
	if err != nil {
		t.Fatal(err)
	}
	kit := testkit.New(t, func(o *core.Options) { o.Quotas = quotas })
	c := client{t: t, handler: New(kit.Service, Options{Identity: Identity{TrustedHeader: proxyHeader, Required: true}})}
	c.headers = map[string]string{proxyHeader: "alice@example.org"}
	if status, body := c.do("POST", "/v1/teams/paiement/instances", `{"instance":"db","storage":"1Gi"}`); status != http.StatusOK {
		t.Fatalf("sa propre équipe : %d %v", status, body)
	}
	status, body := c.do("POST", "/v1/teams/data/instances", `{"instance":"db","storage":"1Gi"}`)
	if status != http.StatusForbidden || code(body) != core.CodeForbiddenTeam {
		t.Fatalf("l'équipe d'un autre : %d %v", status, body)
	}
	if status, body = c.do("GET", "/v1/audit", ""); status != http.StatusForbidden || code(body) != core.CodeForbiddenTeam {
		t.Fatalf("le journal de toutes les équipes : %d %v", status, body)
	}
	c.headers = map[string]string{proxyHeader: "ops@example.org"}
	if status, _ = c.do("GET", "/v1/audit", ""); status != http.StatusOK {
		t.Fatalf("ops lit tout : %d", status)
	}
	for _, w := range kit.Fake.RealWrites() {
		if w.Namespace == "team-data" {
			t.Fatalf("écriture dans le namespace d'une autre équipe : %+v", w)
		}
	}
}

func TestBodyOverTheLimitIs413(t *testing.T) {
	kit := testkit.New(t)
	c := client{t: t, handler: New(kit.Service, Options{MaxBodyBytes: 2048})}
	big := `{"instance":"db","storage":"1Gi","cpu":"` + strings.Repeat("9", 4000) + `"}`
	status, body := c.do("POST", "/v1/teams/paiement/instances", big)
	if status != http.StatusRequestEntityTooLarge || code(body) != CodeTooLarge {
		t.Fatalf("corps trop gros : %d %v", status, body)
	}
	// Same refusal when the size is not announced.
	req := httptest.NewRequest("POST", "/v1/teams/paiement/instances", strings.NewReader(big))
	req.ContentLength = -1
	rec := httptest.NewRecorder()
	c.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("corps trop gros sans Content-Length : %d %s", rec.Code, rec.Body.String())
	}
	if len(kit.Fake.Writes()) != 0 || kit.Journal.Len() != 0 {
		t.Fatal("une requête trop grosse ne doit pas atteindre le service")
	}
	if status, _ = c.do("POST", "/v1/teams/paiement/instances", `{"instance":"db","storage":"1Gi"}`); status != http.StatusOK {
		t.Fatalf("corps normal : %d", status)
	}
}

type counting struct{ limited, requests atomic.Int64 }

func (c *counting) HTTPRequest(int, time.Duration) { c.requests.Add(1) }
func (c *counting) RateLimited()                   { c.limited.Add(1) }

func TestRateLimitIsPerUser(t *testing.T) {
	kit := testkit.New(t)
	obs := &counting{}
	c := client{t: t, handler: New(kit.Service, Options{RatePerMinute: 1, RateBurst: 3, Observer: obs})}
	c.headers = map[string]string{"X-Actor": "bavard"}
	for i := range 3 {
		if status, _ := c.do("GET", "/v1/tools", ""); status != http.StatusOK {
			t.Fatalf("requête %d dans la rafale : %d", i+1, status)
		}
	}
	req := httptest.NewRequest("GET", "/v1/tools", nil)
	req.Header.Set("X-Actor", "bavard")
	rec := httptest.NewRecorder()
	c.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" || !strings.Contains(rec.Body.String(), CodeTooManyRequests) {
		t.Fatalf("au-delà de la rafale : %d %s", rec.Code, rec.Body.String())
	}
	// Someone else is not slowed down, and the probes never are.
	c.headers = map[string]string{"X-Actor": "sage"}
	if status, _ := c.do("GET", "/v1/tools", ""); status != http.StatusOK {
		t.Fatalf("un autre utilisateur : %d", status)
	}
	c.headers = map[string]string{"X-Actor": "bavard"}
	for range 10 {
		if status, _ := c.do("GET", "/healthz", ""); status != http.StatusOK {
			t.Fatal("les sondes ne sont pas limitées")
		}
	}
	if obs.limited.Load() != 1 || obs.requests.Load() != 15 {
		t.Fatalf("mesures : %d refus, %d requêtes", obs.limited.Load(), obs.requests.Load())
	}
}

func TestReadyIsNotTheSameAsAlive(t *testing.T) {
	kit := testkit.New(t)
	var calls atomic.Int64
	var failure atomic.Value
	failure.Store(errors.New("les CRD de CloudNativePG ne sont pas installées"))
	c := client{t: t, handler: New(kit.Service, Options{Ready: func(context.Context) error {
		calls.Add(1)
		err, _ := failure.Load().(error)
		return err
	}})}
	status, body := c.do("GET", "/readyz", "")
	if status != http.StatusServiceUnavailable || !strings.Contains(body["reason"].(string), "CloudNativePG") {
		t.Fatalf("pas prêt : %d %v", status, body)
	}
	// Not ready is not dead: the pod must not be restarted for it.
	if status, _ = c.do("GET", "/healthz", ""); status != http.StatusOK {
		t.Fatalf("vivant : %d", status)
	}
	// The kubelet asks often: the cluster is asked once per period.
	for range 20 {
		c.do("GET", "/readyz", "")
	}
	if calls.Load() != 1 {
		t.Fatalf("la sonde doit garder sa réponse quelques secondes : %d appels au cluster", calls.Load())
	}
	// The real check, on the fake cluster.
	ready := client{t: t, handler: New(kit.Service, Options{Ready: kit.Service.Ready})}
	if status, _ = ready.do("GET", "/readyz", ""); status != http.StatusOK {
		t.Fatalf("prêt : %d", status)
	}
}

func TestVersionSaysWhatRuns(t *testing.T) {
	kit := testkit.New(t)
	c := client{t: t, handler: New(kit.Service, Options{Build: Build{Version: "v1.2.3", Commit: "abc1234", Date: "2026-12-11T10:00:00Z"}})}
	status, body := c.do("GET", "/version", "")
	if status != http.StatusOK || body["version"] != "v1.2.3" || body["commit"] != "abc1234" || body["date"] != "2026-12-11T10:00:00Z" {
		t.Fatalf("/version : %d %v", status, body)
	}
}

func TestOneJSONLinePerRequestAndNoSecretInIt(t *testing.T) {
	kit := testkit.New(t)
	var out bytes.Buffer
	c := client{t: t, handler: New(kit.Service, Options{Token: "jeton-partage-tres-secret", Log: slog.New(slog.NewJSONHandler(&out, nil))})}
	c.headers = map[string]string{"Authorization": "Bearer jeton-partage-tres-secret", "X-Actor": "alice"}
	c.do("POST", "/v1/teams/paiement/instances", `{"instance":"db","storage":"1Gi"}`)
	_, plan := c.do("DELETE", "/v1/teams/paiement/instances/db", "")
	token := plan["plan"].(map[string]any)["token"].(string)
	c.do("POST", "/v1/confirm?token="+token, `{"token":"`+token+`"}`)
	c.do("GET", "/healthz", "")
	c.do("GET", "/metrics", "")

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("une ligne par requête, sondes exclues : %d lignes\n%s", len(lines), out.String())
	}
	for _, want := range []string{`"method":"POST"`, `"path":"/v1/teams/paiement/instances"`, `"status":200`, `"status":202`, `"user":"alice"`, `"duration_ms":`} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("le journal doit contenir %s :\n%s", want, out.String())
		}
	}
	for _, secret := range []string{token, "jeton-partage-tres-secret", "Bearer"} {
		if strings.Contains(out.String(), secret) {
			t.Errorf("le journal des requêtes contient un secret (%q)", secret)
		}
	}
}
