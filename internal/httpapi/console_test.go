package httpapi

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/doctum-consilium/dbaas-agent/internal/core"
	"github.com/doctum-consilium/dbaas-agent/internal/quota"
	"github.com/doctum-consilium/dbaas-agent/internal/testkit"
)

// get sends a GET and returns the raw answer: the console is not JSON.
func get(handler http.Handler, path string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", path, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestRootServesTheConsoleWithSecurityHeaders(t *testing.T) {
	kit := testkit.New(t)
	rec := get(New(kit.Service, Options{}), "/", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("/ : %d %s", rec.Code, rec.Body.String())
	}
	h := rec.Header()
	if got := h.Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Errorf("Content-Type = %q", got)
	}
	csp := h.Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'self'", "frame-ancestors 'none'", "base-uri 'none'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("Content-Security-Policy sans %q : %q", want, csp)
		}
	}
	// A strict policy: nothing inline, nothing evaluated, no other origin.
	for _, loose := range []string{"unsafe-inline", "unsafe-eval", "*", "http:", "https:", "data:"} {
		if strings.Contains(csp, loose) {
			t.Errorf("Content-Security-Policy trop large (%q) : %q", loose, csp)
		}
	}
	if got := h.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q", got)
	}
	if got := h.Get("Referrer-Policy"); got != "no-referrer" {
		t.Errorf("Referrer-Policy = %q", got)
	}
	body := rec.Body.String()
	for _, want := range []string{`<html lang="fr">`, `src="/console/app.js"`, `href="/console/app.css"`} {
		if !strings.Contains(body, want) {
			t.Errorf("la page ne contient pas %s", want)
		}
	}
	// Serving the page asks nothing of the service: no audit line.
	if kit.Journal.Len() != 0 {
		t.Errorf("servir la page ne doit rien écrire au journal : %s", kit.Journal.String())
	}
}

func TestConsoleFilesAreServedWithTheirType(t *testing.T) {
	handler := New(testkit.New(t).Service, Options{})
	for path, want := range map[string]string{
		"/":                "text/html; charset=utf-8",
		"/console/app.css": "text/css; charset=utf-8",
		"/console/app.js":  "text/javascript; charset=utf-8",
	} {
		rec := get(handler, path, nil)
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Errorf("%s : %d, %d octets", path, rec.Code, rec.Body.Len())
		}
		if got := rec.Header().Get("Content-Type"); got != want {
			t.Errorf("%s : Content-Type = %q, attendu %q", path, got, want)
		}
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" || rec.Header().Get("Content-Security-Policy") == "" {
			t.Errorf("%s : en-têtes de sécurité absents", path)
		}
	}
	// A fixed list, not a file server.
	for _, path := range []string{"/console/", "/console/index.html", "/console/../api.go", "/index.html", "/console/app.js.map"} {
		if rec := get(handler, path, nil); rec.Code == http.StatusOK {
			t.Errorf("%s ne doit pas être servi : %d", path, rec.Code)
		}
	}
	req := httptest.NewRequest("POST", "/", strings.NewReader("{}"))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST / : %d", rec.Code)
	}
}

// The console is behind the same guards as the API: without the identity
// the proxy sets, or without the shared token, not even the page is served.
func TestConsoleIsRefusedWithoutIdentityWhenRequired(t *testing.T) {
	kit := testkit.New(t)
	handler := New(kit.Service, Options{Identity: Identity{TrustedHeader: proxyHeader, Required: true}})
	paths := []string{"/", "/console/app.css", "/console/app.js", "/v1/me"}
	for _, path := range paths {
		// X-Actor is a declaration: it does not stand for the proxy header.
		rec := get(handler, path, map[string]string{"X-Actor": "alice"})
		if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), CodeUnauthenticated) {
			t.Errorf("%s sans identité : %d %s", path, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "<html") {
			t.Errorf("%s : la page est sortie sans identité", path)
		}
		if rec := get(handler, path, map[string]string{proxyHeader: "alice@example.invalid"}); rec.Code != http.StatusOK {
			t.Errorf("%s avec identité : %d", path, rec.Code)
		}
	}
	// The probes stay open: the kubelet has no identity.
	for _, path := range []string{"/healthz", "/readyz"} {
		if rec := get(handler, path, nil); rec.Code != http.StatusOK {
			t.Errorf("%s doit rester ouvert : %d", path, rec.Code)
		}
	}

	withToken := New(kit.Service, Options{Token: "jeton-de-test"})
	for _, path := range paths {
		if rec := get(withToken, path, nil); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s sans jeton d'API : %d", path, rec.Code)
		}
	}
}

func embeddedConsole(t *testing.T) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := fs.WalkDir(consoleFiles, "console", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := consoleFiles.ReadFile(path)
		files[path] = string(raw)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// The image runs without a way out: the console must load nothing from
// another origin, and the policy forbids anything inline.
func TestConsoleReferencesNothingExternalNorInline(t *testing.T) {
	files := embeddedConsole(t)
	if len(files) != len(consoleAssets) {
		t.Errorf("%d fichiers embarqués pour %d servis : un fichier embarqué n'est pas servi, ou l'inverse", len(files), len(consoleAssets))
	}
	external := regexp.MustCompile(`(?i)https?://|["'(=]\s*//[a-z0-9]|@import|\burl\(`)
	for path, content := range files {
		if found := external.FindString(content); found != "" {
			t.Errorf("%s référence une ressource externe : %q", path, found)
		}
	}
	page := files["console/index.html"]
	inline := regexp.MustCompile(`(?i)<script(\s[^>]*)?>\s*[^<\s]|<style|\sstyle\s*=|\son[a-z]+\s*=|javascript:`)
	if found := inline.FindString(page); found != "" {
		t.Errorf("la page porte du script ou du style en ligne, que la politique de sécurité bloque : %q", found)
	}
	// Server text goes through textContent, never through an HTML parser.
	if found := regexp.MustCompile(`innerHTML|outerHTML|insertAdjacentHTML|document\.write|\beval\(`).FindString(files["console/app.js"]); found != "" {
		t.Errorf("le script interprète du texte comme du HTML ou du code : %q", found)
	}
	// The console never shows a password: it has no field for one.
	for path, content := range files {
		if strings.Contains(strings.ToLower(content), `type="password"`) {
			t.Errorf("%s porte un champ de mot de passe", path)
		}
	}
}

const consoleQuotas = testkit.Quotas + `
team_members:
  alice@example.invalid: [paiement]
  ops@example.invalid: ["*"]
`

func TestMeAnswersTheUserAndTheirTeams(t *testing.T) {
	quotas, err := quota.Parse([]byte(consoleQuotas))
	if err != nil {
		t.Fatal(err)
	}
	kit := testkit.New(t, func(o *core.Options) { o.Quotas = quotas })
	c := client{t: t, handler: New(kit.Service, Options{
		Identity: Identity{TrustedHeader: proxyHeader, Required: true},
		Teams:    kit.Service.TeamsOf,
	})}
	for user, want := range map[string]string{
		"alice@example.invalid":   "paiement",
		"ops@example.invalid":     "data,paiement",
		"mallory@example.invalid": "",
	} {
		c.headers = map[string]string{proxyHeader: user, "X-Actor": "ops@example.invalid"}
		status, body := c.do("GET", "/v1/me", "")
		if status != http.StatusOK || body["user"] != user {
			t.Fatalf("%s : %d %v", user, status, body)
		}
		var teams []string
		for _, team := range body["teams"].([]any) {
			teams = append(teams, team.(string))
		}
		if got := strings.Join(teams, ","); got != want {
			t.Errorf("équipes de %s = %q, attendu %q", user, got, want)
		}
	}
	// What /v1/me lists is what Call accepts: the list is no shortcut.
	c.headers = map[string]string{proxyHeader: "alice@example.invalid"}
	if status, body := c.do("GET", "/v1/teams/data/instances", ""); status != http.StatusForbidden || code(body) != core.CodeForbiddenTeam {
		t.Fatalf("lecture hors équipe : %d %v", status, body)
	}
	// Without a list of teams, the route still says who the caller is.
	bare := client{t: t, handler: New(kit.Service, Options{}), headers: map[string]string{}}
	if status, body := bare.do("GET", "/v1/me", ""); status != http.StatusOK || body["user"] != "alice" || len(body["teams"].([]any)) != 0 {
		t.Fatalf("sans liste d'équipes : %d %v", status, body)
	}
}

// The path the console follows, with the calls its script makes: a
// creation is checked by the server, a deletion needs the token of a plan.
func TestConsoleJourneyUsesOnlyTheGuardedAPI(t *testing.T) {
	kit := testkit.New(t)
	c := client{t: t, handler: New(kit.Service, Options{Teams: kit.Service.TeamsOf})}
	if status, body := c.do("POST", "/v1/teams/paiement/instances", `{"instance":"paiement-db","storage":"5Gi"}`); status != http.StatusOK {
		t.Fatalf("création : %d %v", status, body)
	}
	status, body := c.do("POST", "/v1/teams/paiement/instances", `{"instance":"grosse","storage":"50Gi"}`)
	if message, _ := body["error"].(map[string]any)["message"].(string); status != http.StatusForbidden || message == "" {
		t.Fatalf("un refus doit porter un message à afficher : %d %v", status, body)
	}
	status, body = c.do("DELETE", "/v1/teams/paiement/instances/paiement-db", "")
	plan, _ := body["plan"].(map[string]any)
	token, _ := plan["token"].(string)
	if status != http.StatusAccepted || token == "" {
		t.Fatalf("suppression : un plan et un jeton sont attendus : %d %v", status, body)
	}
	if _, body = c.do("GET", "/v1/teams/paiement/instances", ""); len(body["data"].(map[string]any)["instances"].([]any)) != 1 {
		t.Fatal("rien ne doit être supprimé avant la confirmation")
	}
	if status, body = c.do("POST", "/v1/confirm", `{"token":"`+token+`"}`); status != http.StatusOK {
		t.Fatalf("confirmation : %d %v", status, body)
	}
	_, body = c.do("GET", "/v1/audit?limit=200&team=paiement", "")
	if entries := body["data"].(map[string]any)["entries"].([]any); len(entries) < 4 {
		t.Fatalf("le journal doit porter le parcours : %v", entries)
	}
}
