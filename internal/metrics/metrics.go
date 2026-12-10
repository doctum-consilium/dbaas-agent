// Package metrics exposes the service's activity to Prometheus.
package metrics

import (
	"context"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/doctum-consilium/dbaas-agent/internal/core"
)

// Metrics implements core.Observer and serves /metrics.
type Metrics struct {
	registry *prometheus.Registry
	calls    *prometheus.CounterVec
	refusals *prometheus.CounterVec
}

// New builds an empty set of metrics, with its own registry.
func New() *Metrics {
	m := &Metrics{
		registry: prometheus.NewRegistry(),
		calls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dbaas_tool_calls_total",
			Help: "Appels d'outils, par outil et par issue (ok, plan, dry_run, refused, error).",
		}, []string{"tool", "outcome"}),
		refusals: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dbaas_quota_refusals_total",
			Help: "Demandes refusées pour dépassement de quota, par équipe et par ressource.",
		}, []string{"team", "resource"}),
	}
	m.registry.MustRegister(m.calls, m.refusals)
	return m
}

// ToolCall counts one call.
func (m *Metrics) ToolCall(tool, outcome string) { m.calls.WithLabelValues(tool, outcome).Inc() }

// QuotaRefusal counts one quota refusal.
func (m *Metrics) QuotaRefusal(team, resource string) {
	m.refusals.WithLabelValues(team, resource).Inc()
}

// Source is what the gauges read at each scrape.
type Source interface {
	Usages(ctx context.Context) ([]core.TeamUsage, error)
	PendingConfirmations() int
}

// Watch adds the gauges computed from the cluster: they are read at each
// scrape, so they cannot drift from the real state.
func (m *Metrics) Watch(src Source) {
	m.registry.MustRegister(&collector{src: src})
}

// Handler serves the metrics in the Prometheus text format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}

var (
	instancesDesc = prometheus.NewDesc("dbaas_instances", "Instances PostgreSQL, par équipe.", []string{"team"}, nil)
	storageDesc   = prometheus.NewDesc("dbaas_storage_requested_bytes", "Stockage demandé, par équipe, en octets.", []string{"team"}, nil)
	cpuDesc       = prometheus.NewDesc("dbaas_cpu_requested_cores", "CPU demandé, par équipe, en cœurs.", []string{"team"}, nil)
	memoryDesc    = prometheus.NewDesc("dbaas_memory_requested_bytes", "Mémoire demandée, par équipe, en octets.", []string{"team"}, nil)
	pendingDesc   = prometheus.NewDesc("dbaas_pending_confirmations", "Plans en attente d'une confirmation humaine.", nil, nil)
	upDesc        = prometheus.NewDesc("dbaas_cluster_reachable", "1 si le cluster a répondu au dernier relevé, 0 sinon.", nil, nil)
)

type collector struct{ src Source }

func (c *collector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{instancesDesc, storageDesc, cpuDesc, memoryDesc, pendingDesc, upDesc} {
		ch <- d
	}
}

func (c *collector) Collect(ch chan<- prometheus.Metric) {
	ch <- prometheus.MustNewConstMetric(pendingDesc, prometheus.GaugeValue, float64(c.src.PendingConfirmations()))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	usages, err := c.src.Usages(ctx)
	if err != nil {
		ch <- prometheus.MustNewConstMetric(upDesc, prometheus.GaugeValue, 0)
		return
	}
	ch <- prometheus.MustNewConstMetric(upDesc, prometheus.GaugeValue, 1)
	for _, u := range usages {
		ch <- prometheus.MustNewConstMetric(instancesDesc, prometheus.GaugeValue, float64(u.Usage.Instances), u.Team)
		ch <- prometheus.MustNewConstMetric(storageDesc, prometheus.GaugeValue, u.Usage.Storage.AsApproximateFloat64(), u.Team)
		ch <- prometheus.MustNewConstMetric(cpuDesc, prometheus.GaugeValue, u.Usage.CPU.AsApproximateFloat64(), u.Team)
		ch <- prometheus.MustNewConstMetric(memoryDesc, prometheus.GaugeValue, u.Usage.Memory.AsApproximateFloat64(), u.Team)
	}
}
