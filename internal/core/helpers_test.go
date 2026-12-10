package core

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/doctum-consilium/dbaas-agent/internal/cluster"
	"github.com/doctum-consilium/dbaas-agent/internal/guard"
	"github.com/doctum-consilium/dbaas-agent/internal/quota"
)

const testQuotas = `
defaults: {instances: 2, storage: 20Gi, cpu: "2", memory: 4Gi}
teams:
  paiement: {}
  data: {instances: 1, storage: 10Gi}
`

var ctx = WithActor(context.Background(), "alice")

// world is a service on a fake cluster, with everything a test may inspect.
type world struct {
	t       *testing.T
	svc     *Service
	fake    *cluster.Fake
	journal *bytes.Buffer
	clock   *time.Time
	observe *recorder
}

type recorder struct {
	mu       sync.Mutex
	calls    []string
	refusals []string
}

func (r *recorder) ToolCall(tool, outcome string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, tool+":"+outcome)
}

func (r *recorder) QuotaRefusal(team, resource string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refusals = append(r.refusals, team+":"+resource)
}

func newWorld(t *testing.T, change ...func(*Options)) *world {
	t.Helper()
	quotas, err := quota.Parse([]byte(testQuotas))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	w := &world{t: t, fake: cluster.NewFake(), journal: &bytes.Buffer{}, clock: &now, observe: &recorder{}}
	clock := func() time.Time { return *w.clock }
	opts := Options{
		Quotas:   quotas,
		Audit:    guard.NewAudit(clock, w.journal),
		Observer: w.observe,
		Now:      clock,
		Backup:   BackupConfig{DestinationPath: "s3://dbaas-backups", EndpointURL: "http://minio.minio.svc:9000", CredentialsSecret: "backup-credentials"},
	}
	for _, c := range change {
		c(&opts)
	}
	if w.svc, err = New(w.fake, opts); err != nil {
		t.Fatal(err)
	}
	return w
}

// ok calls a tool and fails the test on a refusal.
func (w *world) ok(tool string, args map[string]any) *Result {
	w.t.Helper()
	res, err := w.svc.Call(ctx, tool, args)
	if err != nil {
		w.t.Fatalf("%s refusé : %v", tool, err)
	}
	return res
}

// refused calls a tool and fails the test unless it is refused with code.
func (w *world) refused(code, tool string, args map[string]any) *Error {
	w.t.Helper()
	res, err := w.svc.Call(ctx, tool, args)
	var e *Error
	if !errors.As(err, &e) {
		w.t.Fatalf("%s aurait dû être refusé (%s), obtenu : %+v", tool, code, res)
	}
	if e.Code != code {
		w.t.Fatalf("%s : code attendu %s, obtenu %s (%s)", tool, code, e.Code, e.Message)
	}
	return e
}

// plan calls a destructive tool and returns its token.
func (w *world) plan(tool string, args map[string]any) *Result {
	w.t.Helper()
	res := w.ok(tool, args)
	if res.Status != StatusConfirmationRequired || res.Plan == nil || res.Plan.Token == "" {
		w.t.Fatalf("%s aurait dû rendre un plan et un jeton : %+v", tool, res)
	}
	return res
}

func (w *world) confirm(token string) *Result {
	w.t.Helper()
	return w.ok(ConfirmTool, map[string]any{"token": token})
}

// seed creates the instance of the demo: paiement-db, user app, base shop.
func (w *world) seed() {
	w.t.Helper()
	w.ok("create_instance", inst("storage", "5Gi"))
	w.ok("create_user", inst("user", "app"))
	w.ok("create_database", inst("database", "shop", "owner", "app"))
}

// inst builds arguments for the instance paiement-db of team paiement.
func inst(pairs ...any) map[string]any {
	args := map[string]any{"team": "paiement", "instance": "paiement-db"}
	for i := 0; i+1 < len(pairs); i += 2 {
		args[pairs[i].(string)] = pairs[i+1]
	}
	return args
}

func (w *world) exists(kind cluster.Kind, name string) bool {
	_, err := w.fake.Get(context.Background(), kind, "team-paiement", name)
	return err == nil
}

func (w *world) get(kind cluster.Kind, name string) cluster.Object {
	w.t.Helper()
	o, err := w.fake.Get(context.Background(), kind, "team-paiement", name)
	if err != nil {
		w.t.Fatal(err)
	}
	return o
}
