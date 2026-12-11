package metrics

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/doctum-consilium/dbaas-agent/internal/core"
	"github.com/doctum-consilium/dbaas-agent/internal/quota"
)

type source struct {
	err error
}

func (s source) Usages(context.Context) ([]core.TeamUsage, error) {
	if s.err != nil {
		return nil, s.err
	}
	return []core.TeamUsage{{Team: "paiement", Usage: quota.Usage{
		Instances: 2, Storage: resource.MustParse("10Gi"), CPU: resource.MustParse("1500m"), Memory: resource.MustParse("2Gi"),
	}}}, nil
}

func (source) PendingConfirmations() int { return 3 }

func (source) Limits() []core.TeamUsage {
	return []core.TeamUsage{{Team: "paiement", Usage: quota.Usage{
		Instances: 2, Storage: resource.MustParse("20Gi"), CPU: resource.MustParse("2"), Memory: resource.MustParse("4Gi"),
	}}}
}

func scrape(t *testing.T, m *Metrics) string {
	t.Helper()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != 200 {
		t.Fatalf("/metrics : %d", rec.Code)
	}
	return rec.Body.String()
}

func TestMetricsExposeCountersAndGauges(t *testing.T) {
	m := New()
	m.Watch(source{})
	m.ToolCall("create_instance", "ok")
	m.ToolCall("create_instance", "ok")
	m.ToolCall("delete_instance", "plan")
	m.QuotaRefusal("paiement", "storage")
	text := scrape(t, m)
	for _, want := range []string{
		`dbaas_tool_calls_total{outcome="ok",tool="create_instance"} 2`,
		`dbaas_tool_calls_total{outcome="plan",tool="delete_instance"} 1`,
		`dbaas_quota_refusals_total{resource="storage",team="paiement"} 1`,
		`dbaas_instances{team="paiement"} 2`,
		`dbaas_storage_requested_bytes{team="paiement"} 1.073741824e+10`,
		`dbaas_cpu_requested_cores{team="paiement"} 1.5`,
		`dbaas_memory_requested_bytes{team="paiement"} 2.147483648e+09`,
		`dbaas_pending_confirmations 3`,
		`dbaas_cluster_reachable 1`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("métrique absente : %s", want)
		}
	}
}

func TestUnreachableClusterIsVisibleNotFatal(t *testing.T) {
	m := New()
	m.Watch(source{err: errors.New("API injoignable")})
	text := scrape(t, m)
	if !strings.Contains(text, "dbaas_cluster_reachable 0") || !strings.Contains(text, "dbaas_pending_confirmations 3") {
		t.Fatalf("un cluster injoignable doit se lire dans les métriques :\n%s", text)
	}
	if strings.Contains(text, "dbaas_instances{") {
		t.Fatal("pas de jauge inventée quand le cluster ne répond pas")
	}
}

func TestDashboardOnlyUsesMetricsThatExist(t *testing.T) {
	raw, err := os.ReadFile("../../deploy/grafana/dbaas-agent.json")
	if err != nil {
		t.Fatal(err)
	}
	var dashboard struct {
		Panels []struct {
			Title   string
			Targets []struct{ Expr string }
		}
	}
	if err := json.Unmarshal(raw, &dashboard); err != nil {
		t.Fatalf("le dashboard n'est pas un JSON valide : %v", err)
	}
	m := New()
	m.Watch(source{})
	m.ToolCall("x", "ok")
	m.QuotaRefusal("x", "cpu")
	m.HTTPRequest(200, time.Millisecond)
	m.SetBuild("v", "c")
	exposed := scrape(t, m)

	used := map[string]bool{}
	name := regexp.MustCompile(`dbaas_[a-z_]+`)
	for _, p := range dashboard.Panels {
		if len(p.Targets) == 0 {
			t.Errorf("panneau « %s » sans requête", p.Title)
		}
		for _, target := range p.Targets {
			for _, metric := range name.FindAllString(target.Expr, -1) {
				// A histogram is exposed under its name, and read by its buckets.
				metric = strings.TrimSuffix(metric, "_bucket")
				used[metric] = true
				if !strings.Contains(exposed, "# TYPE "+metric+" ") {
					t.Errorf("panneau « %s » : la métrique %s n'est pas exposée par le service", p.Title, metric)
				}
			}
		}
	}
	// And the other way round: every metric has a panel.
	for _, line := range strings.Split(exposed, "\n") {
		if strings.HasPrefix(line, "# TYPE dbaas_") {
			if metric := strings.Fields(line)[2]; !used[metric] {
				t.Errorf("la métrique %s n'apparaît dans aucun panneau", metric)
			}
		}
	}
}
