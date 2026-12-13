package core

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/doctum-consilium/dbaas-agent/internal/cluster"
	"github.com/doctum-consilium/dbaas-agent/internal/guard"
	"github.com/doctum-consilium/dbaas-agent/internal/quota"
)

// One test per guardrail. The README cites them by name.

// ---- Guardrail 1: the allowlist ----

func TestAllowlistIsExactlyTheRegistry(t *testing.T) {
	w := newWorld(t)
	want := []string{
		"list_instances", "get_instance", "get_quota", "list_backups", "read_audit_log",
		"create_instance", "create_user", "create_database", "backup_instance", "resize_instance",
		"restore_instance", "delete_database", "delete_user", "delete_instance", "confirm_action",
	}
	var got []string
	for _, spec := range w.svc.Tools() {
		got = append(got, spec.Name)
		if spec.Description == "" {
			t.Errorf("%s : description manquante", spec.Name)
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("la liste blanche a changé.\n attendu : %v\n obtenu  : %v\nUn nouvel outil se décide : mettez ce test à jour en connaissance de cause.", want, got)
	}
}

func TestToolOutsideAllowlistCannotRun(t *testing.T) {
	w := newWorld(t)
	for _, name := range []string{"exec_sql", "get_secret", "delete_namespace", "kubectl", ""} {
		w.refused(CodeUnknownTool, name, map[string]any{"team": "paiement"})
	}
	if len(w.fake.Writes()) != 0 {
		t.Fatal("un outil hors liste a touché le cluster")
	}
}

func TestUnknownArgumentIsRefused(t *testing.T) {
	w := newWorld(t)
	e := w.refused(CodeInvalidArguments, "create_instance", inst("storage", "5Gi", "superuser", true))
	if !strings.Contains(e.Message, "superuser") {
		t.Fatalf("le refus doit nommer l'argument : %s", e.Message)
	}
	w.refused(CodeInvalidArguments, "create_instance", map[string]any{"team": "paiement", "instance": "db"}) // storage manquant
	w.refused(CodeInvalidArguments, "create_instance", inst("storage", "cinq gigas"))                        // quantité fausse
	w.refused(CodeInvalidArguments, "create_instance", inst("storage", "5Gi", "replicas", "deux"))           // mauvais type
	w.refused(CodeInvalidArguments, "create_instance", inst("storage", "5Gi", "replicas", 1.5))              // pas un entier
	w.refused(CodeInvalidArguments, "create_instance", map[string]any{"team": "../kube-system", "instance": "x", "storage": "1Gi"})
	w.refused(CodeInvalidArguments, "create_user", inst("user", "app; DROP TABLE x")) // pas un identifiant
	w.refused(CodeInvalidArguments, "create_user", inst("user", "postgres"))          // nom réservé
	w.refused(CodeInvalidArguments, "restore_instance", map[string]any{"team": "paiement", "source_instance": "a", "instance": "b", "target_time": "hier"})
	if len(w.fake.Writes()) != 0 {
		t.Fatal("une demande invalide a touché le cluster")
	}
}

func TestUndeclaredTeamIsRefused(t *testing.T) {
	w := newWorld(t)
	for _, team := range []string{"kube-system", "default", "inconnue"} {
		w.refused(CodeUnknownTeam, "create_instance", map[string]any{"team": team, "instance": "db", "storage": "1Gi"})
		w.refused(CodeUnknownTeam, "list_instances", map[string]any{"team": team})
	}
	if len(w.fake.Writes()) != 0 {
		t.Fatal("une équipe non déclarée a touché le cluster")
	}
}

func TestServiceOnlyTouchesItsOwnInstances(t *testing.T) {
	w := newWorld(t)
	// A Cluster created by someone else in the team's namespace.
	w.fake.Create(ctx, cluster.KindCluster, "team-paiement", cluster.Object{
		"metadata": map[string]any{"name": "paiement-db"},
		"spec":     map[string]any{"instances": int64(1), "storage": map[string]any{"size": "1Gi"}},
	}, false)
	before := len(w.fake.Writes())
	w.refused(CodeNotManaged, "delete_instance", inst())
	w.refused(CodeNotManaged, "resize_instance", inst("replicas", 2))
	w.refused(CodeNotManaged, "create_user", inst("user", "app"))
	if len(w.fake.Writes()) != before {
		t.Fatal("le service a écrit sur une instance qu'il n'a pas créée")
	}
}

// ---- Guardrail 3: two-step confirmation ----

// destructive lists every action that needs a token, with a check that
// tells whether it has been executed.
func destructive(w *world) map[string]struct {
	tool string
	args map[string]any
	done func() bool
} {
	return map[string]struct {
		tool string
		args map[string]any
		done func() bool
	}{
		"suppression d'instance": {"delete_instance", inst(), func() bool { return !w.exists(cluster.KindCluster, "paiement-db") }},
		"suppression de base":    {"delete_database", inst("database", "shop"), func() bool { return !w.exists(cluster.KindDatabase, "paiement-db-shop") }},
		"suppression d'utilisateur": {"delete_user", inst("user", "lecteur"), func() bool {
			_, present := presentRole(w.get(cluster.KindCluster, "paiement-db"), "lecteur")
			return !present
		}},
		"restauration": {"restore_instance", map[string]any{"team": "paiement", "source_instance": "paiement-db", "instance": "copie"},
			func() bool { return w.exists(cluster.KindCluster, "copie") }},
		"agrandissement du disque": {"resize_instance", inst("storage", "8Gi"),
			func() bool { return str(w.get(cluster.KindCluster, "paiement-db"), "spec", "storage", "size") == "8Gi" }},
	}
}

func TestDestructiveActionDoesNothingBeforeConfirmation(t *testing.T) {
	for name := range destructive(newWorld(t)) {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.seed()
			w.ok("create_user", inst("user", "lecteur"))
			c := destructive(w)[name]
			writes := len(w.fake.RealWrites())

			res := w.plan(c.tool, c.args)
			if c.done() || len(w.fake.RealWrites()) != writes {
				t.Fatal("l'action a été exécutée sans confirmation")
			}
			if res.Plan.ExpiresInSeconds != 300 || res.Plan.Fingerprint == "" || res.Plan.Summary == "" {
				t.Fatalf("plan incomplet : %+v", res.Plan)
			}
			if w.svc.PendingConfirmations() != 1 {
				t.Fatalf("confirmations en attente : %d", w.svc.PendingConfirmations())
			}

			done := w.confirm(res.Plan.Token)
			if done.Status != StatusOK || done.Tool != c.tool || !c.done() {
				t.Fatalf("la confirmation n'a pas exécuté l'action : %+v", done)
			}
			if w.svc.PendingConfirmations() != 0 {
				t.Fatal("le jeton utilisé est encore en attente")
			}
		})
	}
}

func TestReversibleResizeNeedsNoToken(t *testing.T) {
	w := newWorld(t)
	w.seed()
	res := w.ok("resize_instance", inst("cpu", "1", "memory", "1Gi", "replicas", 2))
	if res.Status != StatusOK || res.Plan != nil {
		t.Fatalf("un changement réversible ne doit pas demander de jeton : %+v", res)
	}
}

func TestTokenIsSingleUse(t *testing.T) {
	w := newWorld(t)
	w.seed()
	token := w.plan("delete_database", inst("database", "shop")).Plan.Token
	w.confirm(token)
	w.refused(CodeTokenInvalid, ConfirmTool, map[string]any{"token": token})
	w.refused(CodeTokenInvalid, ConfirmTool, map[string]any{"token": "0000"})
}

func TestTokenExpiresAfterFiveMinutes(t *testing.T) {
	w := newWorld(t)
	w.seed()
	token := w.plan("delete_instance", inst()).Plan.Token
	*w.clock = w.clock.Add(5*time.Minute + time.Second)
	w.refused(CodeTokenExpired, ConfirmTool, map[string]any{"token": token})
	if !w.exists(cluster.KindCluster, "paiement-db") {
		t.Fatal("un jeton expiré a supprimé l'instance")
	}
}

func TestTokenRunsTheStoredActionNotWhatTheCallerSays(t *testing.T) {
	w := newWorld(t)
	w.seed()
	w.ok("create_instance", map[string]any{"team": "paiement", "instance": "autre", "storage": "1Gi"})
	token := w.plan("delete_database", inst("database", "shop")).Plan.Token

	// The confirmer cannot aim the token at something else: confirm_action
	// takes the token and nothing more.
	w.refused(CodeInvalidArguments, ConfirmTool, map[string]any{"token": token, "instance": "autre", "tool": "delete_instance"})
	if !w.exists(cluster.KindCluster, "autre") || !w.exists(cluster.KindDatabase, "paiement-db-shop") {
		t.Fatal("une confirmation détournée a modifié le cluster")
	}
	res := w.confirm(token)
	if res.Tool != "delete_database" || w.exists(cluster.KindDatabase, "paiement-db-shop") || !w.exists(cluster.KindCluster, "autre") {
		t.Fatalf("le jeton doit exécuter l'action gardée par le serveur : %+v", res)
	}
}

func TestConfirmationChecksTheStateAgain(t *testing.T) {
	w := newWorld(t)
	w.seed()
	token := w.plan("delete_database", inst("database", "shop")).Plan.Token
	// Someone deletes the base between the plan and the confirmation.
	w.fake.Delete(ctx, cluster.KindDatabase, "team-paiement", "paiement-db-shop", false)
	w.refused(CodeNotFound, ConfirmTool, map[string]any{"token": token})
}

// ---- Guardrail 4: the audit log ----

func auditLines(t *testing.T, w *world) []guard.Entry {
	t.Helper()
	var out []guard.Entry
	for _, line := range strings.Split(strings.TrimSpace(w.journal.String()), "\n") {
		var e guard.Entry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("ligne d'audit illisible : %q", line)
		}
		out = append(out, e)
	}
	return out
}

func TestEveryCallLeavesOneAuditLine(t *testing.T) {
	w := newWorld(t)
	w.ok("create_instance", inst("storage", "5Gi"))                   // ok
	w.refused(CodeQuotaExceeded, "resize_instance", inst("cpu", "8")) // refused
	w.refused(CodeUnknownTool, "exec_sql", nil)                       // refused
	token := w.plan("delete_instance", inst()).Plan.Token             // plan
	done := w.confirm(token)                                          // ok, confirmed
	w.ok("list_instances", map[string]any{"team": "paiement"})        // read

	lines := auditLines(t, w)
	want := []struct{ tool, outcome string }{
		{"create_instance", guard.OutcomeOK},
		{"resize_instance", guard.OutcomeRefused},
		{"exec_sql", guard.OutcomeRefused},
		{"delete_instance", guard.OutcomePlan},
		{"delete_instance", guard.OutcomeOK},
		{"list_instances", guard.OutcomeOK},
	}
	if len(lines) != len(want) {
		t.Fatalf("attendu %d lignes, obtenu %d", len(want), len(lines))
	}
	for i, l := range lines {
		if l.Tool != want[i].tool || l.Outcome != want[i].outcome || l.Actor != "alice" || l.ID == "" || l.Time == "" {
			t.Errorf("ligne %d : %+v, attendu %+v", i, l, want[i])
		}
	}
	if lines[0].Team != "paiement" || lines[0].Args["storage"] != "5Gi" {
		t.Errorf("la ligne doit dire l'équipe et les arguments : %+v", lines[0])
	}
	if lines[1].Code != CodeQuotaExceeded || lines[1].Error == "" {
		t.Errorf("un refus doit garder son code et sa raison : %+v", lines[1])
	}
	if !lines[4].Confirmed || lines[4].Fingerprint != lines[3].Fingerprint || lines[4].ID != done.AuditID {
		t.Errorf("la confirmation doit renvoyer à son plan : %+v", lines[4])
	}
	if len(w.observe.calls) != len(want) || w.observe.calls[3] != "delete_instance:plan" {
		t.Errorf("les métriques doivent suivre le journal : %v", w.observe.calls)
	}
}

func TestAuditKeepsTheStateBefore(t *testing.T) {
	w := newWorld(t)
	w.seed()
	w.ok("resize_instance", inst("replicas", 2, "cpu", "1"))
	w.confirm(w.plan("delete_instance", inst()).Plan.Token)
	lines := auditLines(t, w)
	resize, deletion := lines[3], lines[5]
	if resize.Before["replicas"] != float64(1) || resize.Before["cpu"] != "500m" {
		t.Fatalf("l'état d'avant le redimensionnement manque : %+v", resize.Before)
	}
	if deletion.Before["storage"] != "5Gi" || len(deletion.Before["users"].([]any)) != 1 || len(deletion.Before["databases"].([]any)) != 1 {
		t.Fatalf("l'état d'avant la suppression doit suffire à recréer l'instance : %+v", deletion.Before)
	}
}

func TestPasswordAndTokenNeverLeaveTheService(t *testing.T) {
	w := newWorld(t)
	var answers []any
	answers = append(answers, w.ok("create_instance", inst("storage", "5Gi")))
	created := w.ok("create_user", inst("user", "app"))
	answers = append(answers, created)
	plan := w.plan("delete_user", inst("user", "app"))
	answers = append(answers, w.ok("get_instance", inst()), w.confirm(plan.Plan.Token))
	answers = append(answers, w.ok("read_audit_log", nil))

	secretName := created.Data["secret"].(string)
	secret, ok := w.fake.SecretForTest("team-paiement", secretName)
	if !ok {
		t.Fatalf("le Secret %s n'a pas été créé", secretName)
	}
	password := secret.Data["password"]
	if len(password) < 32 || secret.Data["username"] != "app" || secret.Type != "kubernetes.io/basic-auth" {
		t.Fatalf("Secret mal formé (mot de passe de %d caractères)", len(password))
	}
	if secret.Owner == nil || secret.Owner.Name != "paiement-db" || secret.Owner.UID == "" {
		t.Fatal("le Secret doit appartenir à l'instance, pour partir avec elle")
	}

	raw, _ := json.Marshal(answers)
	everything := string(raw) + w.journal.String()
	if strings.Contains(everything, password) {
		t.Fatal("le mot de passe apparaît dans une réponse ou dans le journal")
	}
	if strings.Contains(w.journal.String(), plan.Plan.Token) {
		t.Fatal("le jeton de confirmation apparaît dans le journal")
	}
	if !strings.Contains(everything, secretName) {
		t.Fatal("le nom du Secret doit être rendu")
	}
}

func TestEachUserGetsItsOwnPassword(t *testing.T) {
	w := newWorld(t)
	w.ok("create_instance", inst("storage", "5Gi"))
	seen := map[string]bool{}
	for _, user := range []string{"a", "b", "c"} {
		name := w.ok("create_user", inst("user", user)).Data["secret"].(string)
		s, _ := w.fake.SecretForTest("team-paiement", name)
		if seen[s.Data["password"]] {
			t.Fatal("deux utilisateurs ont le même mot de passe")
		}
		seen[s.Data["password"]] = true
	}
}

// ---- Guardrail 5: dry run ----

func TestDryRunModeWritesNothingEvenWhenConfirmed(t *testing.T) {
	w := newWorld(t)
	w.seed()
	dry := newWorld(t, func(o *Options) { o.DryRun = true })
	dry.fake = w.fake
	dry.svc.gw = w.fake
	writes := len(w.fake.RealWrites())

	res := dry.ok("create_instance", map[string]any{"team": "paiement", "instance": "neuve", "storage": "1Gi"})
	if res.Status != StatusDryRun {
		t.Fatalf("statut attendu dry_run : %+v", res)
	}
	dry.ok("create_user", inst("user", "bob"))
	token := dry.plan("delete_instance", inst()).Plan.Token
	confirmed := dry.confirm(token)
	if confirmed.Status != StatusDryRun {
		t.Fatalf("une confirmation en dry-run ne doit rien exécuter : %+v", confirmed)
	}
	if len(w.fake.RealWrites()) != writes {
		t.Fatalf("le mode dry-run a écrit : %+v", w.fake.RealWrites()[writes:])
	}
	if !w.exists(cluster.KindCluster, "paiement-db") || w.exists(cluster.KindCluster, "neuve") {
		t.Fatal("le cluster a changé en mode dry-run")
	}
	lines := auditLines(t, dry)
	if last := lines[len(lines)-1]; last.Outcome != guard.OutcomeDryRun || !last.Confirmed {
		t.Fatalf("le journal doit dire dry_run : %+v", last)
	}
	if !dry.svc.DryRun() {
		t.Fatal("DryRun() doit refléter le réglage")
	}
}

func TestEveryWriteIsDryRunByKubernetesFirst(t *testing.T) {
	w := newWorld(t)
	w.ok("create_instance", inst("storage", "5Gi"))
	w.ok("create_user", inst("user", "app"))
	writes := w.fake.Writes()
	// create_instance: 1 dry run then 1 write. create_user: Secret and
	// Cluster, dry run first, then for real.
	want := []cluster.Write{
		{Verb: "create", Kind: "Cluster", Namespace: "team-paiement", Name: "paiement-db", DryRun: true},
		{Verb: "create", Kind: "Cluster", Namespace: "team-paiement", Name: "paiement-db", DryRun: false},
	}
	if !reflect.DeepEqual(writes[:2], want) {
		t.Fatalf("ordre inattendu : %+v", writes[:2])
	}
	user := writes[2:]
	if len(user) != 4 || !user[0].DryRun || !user[1].DryRun || user[2].DryRun || user[3].DryRun || user[0].Kind != "Secret" || user[1].Kind != "Cluster" {
		t.Fatalf("create_user doit tout essayer à blanc avant d'écrire : %+v", user)
	}

	// A plan is dry-run too, and writes nothing.
	before := len(w.fake.Writes())
	w.plan("delete_instance", inst())
	after := w.fake.Writes()[before:]
	if len(after) != 1 || !after[0].DryRun || after[0].Verb != "delete" {
		t.Fatalf("un plan doit faire un essai à blanc et rien d'autre : %+v", after)
	}
}

func TestRefusedDryRunStopsTheAction(t *testing.T) {
	w := newWorld(t)
	w.fake.Fail = func(wr cluster.Write) error {
		if wr.DryRun {
			return errors.Join(cluster.ErrInvalid, errors.New("spec.storage.size : valeur refusée par le webhook"))
		}
		return nil
	}
	e := w.refused(CodeClusterRefused, "create_instance", inst("storage", "5Gi"))
	if !strings.Contains(e.Message, "essai à blanc") || !strings.Contains(e.Message, "webhook") {
		t.Fatalf("le refus doit citer Kubernetes : %s", e.Message)
	}
	if len(w.fake.RealWrites()) != 0 {
		t.Fatal("une écriture a suivi un essai à blanc refusé")
	}
	if got := auditLines(t, w)[0]; got.Outcome != guard.OutcomeError {
		t.Fatalf("issue attendue error : %+v", got)
	}
}

func TestRBACRefusalIsReportedNotHidden(t *testing.T) {
	w := newWorld(t)
	w.fake.Fail = func(cluster.Write) error { return cluster.ErrForbidden }
	e := w.refused(CodeClusterRefused, "create_instance", inst("storage", "5Gi"))
	if !strings.Contains(e.Message, "RBAC") {
		t.Fatalf("message : %s", e.Message)
	}
}

// TeamsOf lists exactly what Call accepts: the console offers no team the
// service would refuse, and hides none it would accept.
func TestTeamsOfMatchesWhatCallAccepts(t *testing.T) {
	open := newWorld(t)
	if got := open.svc.TeamsOf("n'importe qui"); len(got) != 2 || got[0] != "data" || got[1] != "paiement" {
		t.Fatalf("sans team_members, toutes les équipes déclarées : %v", got)
	}
	quotas, err := quota.Parse([]byte(`
defaults: {instances: 2, storage: 20Gi, cpu: "2", memory: 4Gi}
teams: {paiement: {}, data: {}}
team_members:
  alice@example.invalid: [paiement]
  ops@example.invalid: ["*"]
`))
	if err != nil {
		t.Fatal(err)
	}
	w := newWorld(t, func(o *Options) { o.Quotas = quotas })
	for user, want := range map[string][]string{
		"alice@example.invalid":   {"paiement"},
		"ALICE@example.invalid":   {"paiement"},
		"ops@example.invalid":     {"data", "paiement"},
		"mallory@example.invalid": {},
	} {
		got := w.svc.TeamsOf(user)
		if len(got) != len(want) {
			t.Errorf("TeamsOf(%s) = %v, attendu %v", user, got, want)
			continue
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("TeamsOf(%s) = %v, attendu %v", user, got, want)
			}
		}
		for _, team := range []string{"data", "paiement"} {
			_, err := w.svc.Call(WithActor(context.Background(), user), "list_instances", map[string]any{"team": team})
			listed := false
			for _, g := range got {
				listed = listed || g == team
			}
			if (err == nil) != listed {
				t.Errorf("%s, équipe %s : listée=%v mais appel=%v", user, team, listed, err)
			}
		}
	}
}
