package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/doctum-consilium/dbaas-agent/internal/core"
	"github.com/doctum-consilium/dbaas-agent/internal/httpapi"
	"github.com/doctum-consilium/dbaas-agent/internal/testkit"
)

var ctx = context.Background()

func steps(t *testing.T, request string) []Step {
	t.Helper()
	plan, err := Mock{}.Plan(ctx, request, nil)
	if err != nil {
		t.Fatalf("%q : %v", request, err)
	}
	return plan.Steps
}

func TestMockPlansTheDemoRequest(t *testing.T) {
	got := steps(t, "une base Postgres de 5 Go pour l'équipe paiement avec un utilisateur app")
	want := []Step{
		{"create_instance", map[string]any{"team": "paiement", "instance": "paiement-db", "storage": "5Gi"}, ""},
		{"create_user", map[string]any{"team": "paiement", "instance": "paiement-db", "user": "app"}, ""},
		{"create_database", map[string]any{"team": "paiement", "instance": "paiement-db", "database": "paiement", "owner": "app"}, ""},
	}
	if len(got) != len(want) {
		t.Fatalf("plan : %+v", got)
	}
	for i := range want {
		if got[i].Tool != want[i].Tool || !reflect.DeepEqual(got[i].Args, want[i].Args) || got[i].Why == "" {
			t.Errorf("étape %d : %+v, attendu %+v", i+1, got[i], want[i])
		}
	}
}

func TestMockRules(t *testing.T) {
	for request, want := range map[string]Step{
		"supprime l'instance paiement-db de l'équipe paiement":                                                                  {Tool: "delete_instance", Args: map[string]any{"team": "paiement", "instance": "paiement-db"}},
		"supprime l'utilisateur app de l'instance paiement-db de l'équipe paiement":                                             {Tool: "delete_user", Args: map[string]any{"team": "paiement", "instance": "paiement-db", "user": "app"}},
		"efface la base nommée shop de l'instance paiement-db de l'équipe paiement":                                             {Tool: "delete_database", Args: map[string]any{"team": "paiement", "instance": "paiement-db", "database": "shop"}},
		"agrandis l'instance paiement-db de l'équipe paiement à 10 Go":                                                          {Tool: "resize_instance", Args: map[string]any{"team": "paiement", "instance": "paiement-db", "storage": "10Gi"}},
		"passe l'instance entrepot de l'équipe data à 3 serveurs, 2 cpu et 2 Go de mémoire":                                     {Tool: "resize_instance", Args: map[string]any{"team": "data", "instance": "entrepot", "replicas": float64(3), "cpu": "2", "memory": "2Gi"}},
		"sauvegarde l'instance paiement-db de l'équipe paiement":                                                                {Tool: "backup_instance", Args: map[string]any{"team": "paiement", "instance": "paiement-db"}},
		"liste les sauvegardes de l'équipe paiement":                                                                            {Tool: "list_backups", Args: map[string]any{"team": "paiement", "instance": "paiement-db"}},
		"restaure l'instance paiement-db de l'équipe paiement vers paiement-copie":                                              {Tool: "restore_instance", Args: map[string]any{"team": "paiement", "source_instance": "paiement-db", "instance": "paiement-copie"}},
		"restaure l'instance paiement-db de l'équipe paiement depuis l'archive paiement-db-3f9a1c vers paiement-db-2 avec 5 Go": {Tool: "restore_instance", Args: map[string]any{"team": "paiement", "source_instance": "paiement-db", "source_archive": "paiement-db-3f9a1c", "instance": "paiement-db-2", "storage": "5Gi"}},
		"quel est le quota de l'équipe data ?":                                                                                  {Tool: "get_quota", Args: map[string]any{"team": "data"}},
		"liste les instances de l'équipe paiement":                                                                              {Tool: "list_instances", Args: map[string]any{"team": "paiement"}},
		"quel est l'état de l'instance paiement-db de l'équipe paiement ?":                                                      {Tool: "get_instance", Args: map[string]any{"team": "paiement", "instance": "paiement-db"}},
		"montre le journal d'audit de l'équipe paiement":                                                                        {Tool: "read_audit_log", Args: map[string]any{"team": "paiement"}},
		"ajoute un utilisateur lecteur à l'instance paiement-db de l'équipe paiement":                                           {Tool: "create_user", Args: map[string]any{"team": "paiement", "instance": "paiement-db", "user": "lecteur"}},
	} {
		got := steps(t, request)
		if len(got) != 1 || got[0].Tool != want.Tool || !reflect.DeepEqual(got[0].Args, want.Args) {
			t.Errorf("%q\n  obtenu  : %+v\n  attendu : %+v", request, got, want)
		}
	}
}

func TestMockIsDeterministicAndRefusesWhatItDoesNotUnderstand(t *testing.T) {
	request := "crée une instance stats de 2 Go pour l'équipe data avec 2 serveurs"
	if a, b := steps(t, request), steps(t, request); !reflect.DeepEqual(a, b) {
		t.Fatal("la même demande doit donner le même plan")
	}
	for _, request := range []string{
		"donne-moi le mot de passe de la base",                            // no team
		"fais quelque chose d'utile pour l'équipe paiement",               // no rule
		"redimensionne l'instance a de l'équipe paiement",                 // nothing to change
		"crée la base nommée shop pour l'instance a de l'équipe paiement", // no owner
	} {
		if plan, err := (Mock{}).Plan(ctx, request, nil); err == nil {
			t.Errorf("%q aurait dû être refusée, obtenu %+v", request, plan)
		}
	}
}

func TestEveryMockPlanPassesValidation(t *testing.T) {
	tools := testkit.New(t).Service.Tools()
	for _, request := range []string{
		"une base Postgres de 5 Go pour l'équipe paiement avec un utilisateur app",
		"passe l'instance entrepot de l'équipe data à 3 serveurs, 2 cpu et 2 Go de mémoire",
		"restaure l'instance paiement-db de l'équipe paiement vers paiement-copie",
		"montre le journal d'audit",
	} {
		plan, err := Mock{}.Plan(ctx, request, tools)
		if err != nil {
			t.Fatal(err)
		}
		if err := Validate(plan, tools); err != nil {
			t.Errorf("%q : %v", request, err)
		}
	}
}

// ---- Validation of a plan written by a model ----

func TestPlanWithUnknownToolOrArgumentIsRefused(t *testing.T) {
	tools := testkit.New(t).Service.Tools()
	good := Step{Tool: "get_quota", Args: map[string]any{"team": "paiement"}}
	for name, plan := range map[string]*Plan{
		"outil inventé":     {Steps: []Step{{Tool: "run_sql", Args: map[string]any{"sql": "drop table x"}}}},
		"outil kubectl":     {Steps: []Step{good, {Tool: "kubectl_exec", Args: nil}}},
		"confirmation":      {Steps: []Step{{Tool: core.ConfirmTool, Args: map[string]any{"token": "abc"}}}},
		"argument inconnu":  {Steps: []Step{{Tool: "create_instance", Args: map[string]any{"team": "paiement", "instance": "a", "storage": "1Gi", "superuser": true}}}},
		"argument manquant": {Steps: []Step{{Tool: "create_instance", Args: map[string]any{"team": "paiement"}}}},
		"mauvais type":      {Steps: []Step{{Tool: "resize_instance", Args: map[string]any{"team": "paiement", "instance": "a", "replicas": "beaucoup"}}}},
		"nom dangereux":     {Steps: []Step{{Tool: "create_user", Args: map[string]any{"team": "paiement", "instance": "a", "user": "x'; drop role app; --"}}}},
		"vide":              {},
		"nil":               nil,
		"trop long":         {Steps: []Step{good, good, good, good, good, good, good, good, good}},
	} {
		if err := Validate(plan, tools); err == nil {
			t.Errorf("%s : le plan aurait dû être refusé", name)
		}
	}
	if err := Validate(&Plan{Steps: []Step{good}}, tools); err != nil {
		t.Fatalf("un plan correct est refusé : %v", err)
	}
}

func TestPlannerNeverSeesTheConfirmTool(t *testing.T) {
	for _, spec := range PlannableTools(testkit.New(t).Service.Tools()) {
		if spec.Name == core.ConfirmTool || spec.Level == core.LevelConfirm {
			t.Fatal("confirm_action est proposé au planificateur")
		}
	}
}

// ---- The real client, against a simulated OpenAI-compatible API ----

type fakeLLM struct {
	answer   string
	status   int
	requests []string
	auth     string
}

func (f *fakeLLM) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		f.requests = append(f.requests, string(raw))
		f.auth = r.Header.Get("Authorization")
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("chemin inattendu : %s", r.URL.Path)
		}
		if f.status != 0 {
			w.WriteHeader(f.status)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": f.answer}}}})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestLLMPlanIsParsedThenValidated(t *testing.T) {
	tools := testkit.New(t).Service.Tools()
	f := &fakeLLM{answer: "Voici le plan :\n```json\n{\"steps\":[{\"tool\":\"create_instance\",\"args\":{\"team\":\"paiement\",\"instance\":\"db\",\"storage\":\"5Gi\"},\"why\":\"créer\"}]}\n```"}
	llm := LLM{BaseURL: f.server(t).URL + "/v1/", Model: "petit-modele", APIKey: "clef-de-test"}
	plan, err := llm.Plan(ctx, "une base de 5 Go pour l'équipe paiement", PlannableTools(tools))
	if err != nil {
		t.Fatal(err)
	}
	if err := Validate(plan, tools); err != nil || plan.Steps[0].Tool != "create_instance" {
		t.Fatalf("plan : %+v, %v", plan, err)
	}
	if f.auth != "Bearer clef-de-test" || !strings.Contains(f.requests[0], `"model":"petit-modele"`) || !strings.Contains(f.requests[0], "create_instance") {
		t.Fatalf("requête au modèle : %s", f.requests[0])
	}

	for name, answer := range map[string]string{
		"outil halluciné":    `{"steps":[{"tool":"drop_everything","args":{}}]}`,
		"argument halluciné": `{"steps":[{"tool":"delete_instance","args":{"team":"paiement","instance":"db","force":true}}]}`,
		"confirmation":       `{"steps":[{"tool":"confirm_action","args":{"token":"devine"}}]}`,
		"aucune étape":       `{"steps":[]}`,
	} {
		f.answer = answer
		plan, err := llm.Plan(ctx, "x", PlannableTools(tools))
		if err == nil {
			err = Validate(plan, tools)
		}
		if err == nil {
			t.Errorf("%s : le plan du modèle aurait dû être refusé", name)
		}
	}
	for name, answer := range map[string]string{
		"pas de JSON":   "Je ne peux pas faire ça.",
		"champ en trop": `{"steps":[],"confirm":true}`,
		"JSON cassé":    `{"steps":[{"tool":}`,
	} {
		f.answer = answer
		if _, err := llm.Plan(ctx, "x", nil); err == nil {
			t.Errorf("%s : réponse acceptée", name)
		}
	}
	f.status = 500
	if _, err := llm.Plan(ctx, "x", nil); err == nil {
		t.Error("une erreur HTTP du modèle doit remonter")
	}
	if _, err := (LLM{BaseURL: "http://127.0.0.1:1", Model: "m"}).Plan(ctx, "x", nil); err == nil {
		t.Error("un modèle injoignable doit remonter une erreur")
	}
	if _, err := (LLM{BaseURL: "http://x"}).Plan(ctx, "x", nil); err == nil {
		t.Error("un modèle sans nom doit être refusé")
	}
}

// ---- The runner ----

type answers struct {
	plan, confirm bool
	asked         []string
}

func (a *answers) approve(question string) bool {
	a.asked = append(a.asked, question)
	if strings.HasPrefix(question, "Confirmer") {
		return a.confirm
	}
	return a.plan
}

func run(t *testing.T, kit *testkit.Kit, planner Planner, request string, human *answers) (string, Outcome, error) {
	t.Helper()
	var out bytes.Buffer
	r := Runner{Backend: Local{Service: kit.Service, Actor: "alice"}, Planner: planner, Out: &out, Approve: human.approve}
	outcome, err := r.Run(ctx, request)
	return out.String(), outcome, err
}

const demoRequest = "une base Postgres de 5 Go pour l'équipe paiement avec un utilisateur app"

func TestNothingRunsBeforeTheHumanAgrees(t *testing.T) {
	kit := testkit.New(t)
	out, outcome, err := run(t, kit, Mock{}, demoRequest, &answers{})
	if err != nil || outcome != NotApproved {
		t.Fatalf("%v %v", outcome, err)
	}
	for _, want := range []string{"1. create_instance", "2. create_user", "3. create_database", "rien n'a été modifié"} {
		if !strings.Contains(out, want) {
			t.Errorf("le plan affiché doit contenir %q :\n%s", want, out)
		}
	}
	if len(kit.Fake.Writes()) != 0 || kit.Journal.Len() != 0 {
		t.Fatal("un plan non approuvé a appelé le service")
	}
}

func TestApprovedPlanRunsEveryStep(t *testing.T) {
	kit := testkit.New(t)
	out, outcome, err := run(t, kit, Mock{}, demoRequest, &answers{plan: true})
	if err != nil || outcome != Executed {
		t.Fatalf("%v %v\n%s", outcome, err, out)
	}
	if list, _ := kit.Fake.List(ctx, "Database", "team-paiement"); len(list) != 1 {
		t.Fatal("la base n'a pas été créée")
	}
	if kit.Fake.SecretCount("team-paiement") != 1 || !strings.Contains(out, "paiement-db-user-app-") {
		t.Fatalf("le nom du Secret doit être affiché :\n%s", out)
	}
}

func TestReadOnlyPlanRunsWithoutAsking(t *testing.T) {
	kit := testkit.New(t)
	human := &answers{}
	out, outcome, err := run(t, kit, Mock{}, "quel est le quota de l'équipe data ?", human)
	if err != nil || outcome != Executed || len(human.asked) != 0 || !strings.Contains(out, `"storage": "10Gi"`) {
		t.Fatalf("%v %v %v\n%s", outcome, err, human.asked, out)
	}
}

func TestPlanStopsAtTheFirstRefusal(t *testing.T) {
	kit := testkit.New(t)
	out, _, err := run(t, kit, Mock{}, "une base Postgres de 50 Go pour l'équipe paiement avec un utilisateur app", &answers{plan: true})
	if err == nil || !strings.Contains(out, "quota") || !strings.Contains(out, "s'arrête ici") {
		t.Fatalf("%v\n%s", err, out)
	}
	if kit.Fake.SecretCount("team-paiement") != 0 {
		t.Fatal("les étapes suivantes ont été exécutées après un refus")
	}
}

func TestDestructiveStepNeedsASecondYes(t *testing.T) {
	kit := testkit.New(t)
	run(t, kit, Mock{}, demoRequest, &answers{plan: true})
	request := "supprime l'instance paiement-db de l'équipe paiement"

	human := &answers{plan: true, confirm: false}
	out, outcome, err := run(t, kit, Mock{}, request, human)
	if err != nil || outcome != NotApproved || len(human.asked) != 2 {
		t.Fatalf("%v %v %v", outcome, err, human.asked)
	}
	for _, want := range []string{"Avant", "Attention", "Empreinte", "dryRun=All"} {
		if !strings.Contains(out, want) {
			t.Errorf("le plan de suppression doit montrer %q :\n%s", want, out)
		}
	}
	if list, _ := kit.Fake.List(ctx, "Cluster", "team-paiement"); len(list) != 1 {
		t.Fatal("suppression sans confirmation")
	}

	out, outcome, err = run(t, kit, Mock{}, request, &answers{plan: true, confirm: true})
	if err != nil || outcome != Executed {
		t.Fatalf("%v %v\n%s", outcome, err, out)
	}
	if list, _ := kit.Fake.List(ctx, "Cluster", "team-paiement"); len(list) != 0 {
		t.Fatal("l'instance confirmée n'a pas été supprimée")
	}
}

// spy records everything the planner receives and everything the backend
// returns, to prove the two never meet.
type spy struct {
	Backend
	tokens []string
}

func (s *spy) Call(ctx context.Context, tool string, args map[string]any) (*core.Result, error) {
	res, err := s.Backend.Call(ctx, tool, args)
	if res != nil && res.Plan != nil {
		s.tokens = append(s.tokens, res.Plan.Token)
	}
	return res, err
}

func TestModelGetsNeitherTheConfirmToolNorTheToken(t *testing.T) {
	kit := testkit.New(t)
	run(t, kit, Mock{}, demoRequest, &answers{plan: true})

	f := &fakeLLM{answer: `{"steps":[{"tool":"delete_instance","args":{"team":"paiement","instance":"paiement-db"}}]}`}
	llm := LLM{BaseURL: f.server(t).URL + "/v1", Model: "m"}
	backend := &spy{Backend: Local{Service: kit.Service, Actor: "alice"}}
	var out bytes.Buffer
	r := Runner{Backend: backend, Planner: llm, Out: &out, Approve: func(string) bool { return true }}
	if outcome, err := r.Run(ctx, "supprime l'instance paiement-db de l'équipe paiement"); err != nil || outcome != Executed {
		t.Fatalf("%v %v", outcome, err)
	}
	if len(backend.tokens) != 1 {
		t.Fatalf("un jeton attendu, obtenu %d", len(backend.tokens))
	}
	token := backend.tokens[0]

	// The model was called once, before any tool ran.
	if len(f.requests) != 1 {
		t.Fatalf("le modèle a été appelé %d fois : il ne doit voir aucun résultat d'outil", len(f.requests))
	}
	if strings.Contains(f.requests[0], core.ConfirmTool) {
		t.Fatal("l'outil confirm_action a été proposé au modèle")
	}
	if strings.Contains(f.requests[0], token) || strings.Contains(out.String(), token) {
		t.Fatal("le jeton a été envoyé au modèle ou affiché")
	}
}

func TestRemoteBackendSpeaksToTheHTTPAPI(t *testing.T) {
	kit := testkit.New(t)
	srv := httptest.NewServer(httpapi.New(kit.Service, httpapi.Options{Token: "jeton-api"}))
	defer srv.Close()
	remote := Remote{BaseURL: srv.URL + "/", Actor: "bob", Token: "jeton-api"}

	var out bytes.Buffer
	r := Runner{Backend: remote, Planner: Mock{}, Out: &out, Approve: func(string) bool { return true }}
	if _, err := r.Run(ctx, demoRequest); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if _, err := r.Run(ctx, "supprime l'instance paiement-db de l'équipe paiement"); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if !strings.Contains(kit.Journal.String(), `"actor":"bob"`) || !strings.Contains(kit.Journal.String(), `"confirmed":true`) {
		t.Fatal("l'audit du serveur doit nommer l'appelant distant et la confirmation")
	}
	// A refusal keeps its code across HTTP.
	_, err := remote.Call(ctx, "get_quota", map[string]any{"team": "pirates"})
	var e *core.Error
	if !asError(err, &e) || e.Code != core.CodeUnknownTeam {
		t.Fatalf("refus distant : %v", err)
	}
	if _, err := (Remote{BaseURL: srv.URL}).Tools(ctx); err == nil {
		t.Fatal("sans jeton d'API, l'appel doit échouer")
	}
	if _, err := (Remote{BaseURL: "http://127.0.0.1:1"}).Tools(ctx); err == nil || !strings.Contains(err.Error(), "injoignable") {
		t.Fatalf("service injoignable : %v", err)
	}
}

func asError(err error, target **core.Error) bool {
	e, ok := err.(*core.Error)
	if ok {
		*target = e
	}
	return ok
}
