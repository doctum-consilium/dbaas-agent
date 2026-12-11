// Package metrics exposes the service's activity to Prometheus.
package metrics

import (
	"context"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/doctum-consilium/dbaas-agent/internal/core"
)

// Metrics implements core.Observer and serves /metrics.
type Metrics struct {
	registry *prometheus.Registry
	calls    *prometheus.CounterVec
	refusals *prometheus.CounterVec
	requests *prometheus.CounterVec
	duration prometheus.Histogram
	limited  prometheus.Counter
	build    *prometheus.GaugeVec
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
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "dbaas_http_requests_total",
			Help: "Requêtes HTTP reçues, par code de réponse.",
		}, []string{"code"}),
		duration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "dbaas_http_request_duration_seconds",
			Help:    "Durée des requêtes HTTP, en secondes.",
			Buckets: []float64{0.01, 0.05, 0.25, 1, 5, 15},
		}),
		limited: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "dbaas_rate_limited_total",
			Help: "Requêtes refusées (429) par la limite de débit par utilisateur.",
		}),
		build: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "dbaas_build_info",
			Help: "Vaut 1 ; les étiquettes donnent la version et le commit du binaire.",
		}, []string{"version", "commit"}),
	}
	m.registry.MustRegister(m.calls, m.refusals, m.requests, m.duration, m.limited, m.build,
		// Memory and CPU of the process itself: what the limits of the
		// pod are sized on.
		collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	return m
}

// HTTPRequest counts one HTTP request.
func (m *Metrics) HTTPRequest(status int, d time.Duration) {
	m.requests.WithLabelValues(strconv.Itoa(status)).Inc()
	m.duration.Observe(d.Seconds())
}

// RateLimited counts one request refused by the rate limit.
func (m *Metrics) RateLimited() { m.limited.Inc() }

// SetBuild publishes the version of the binary.
func (m *Metrics) SetBuild(version, commit string) { m.build.WithLabelValues(version, commit).Set(1) }

// ToolCall counts one call.
func (m *Metrics) ToolCall(tool, outcome string) { m.calls.WithLabelValues(tool, outcome).Inc() }

// QuotaRefusal counts one quota refusal.
func (m *Metrics) QuotaRefusal(team, resource string) {
	m.refusals.WithLabelValues(team, resource).Inc()
}

// Source is what the gauges read at each scrape.
type Source interface {
	Usages(ctx context.Context) ([]core.TeamUsage, error)
	Limits() []core.TeamUsage
	PendingConfirmations() int
}

// usageTTL is how long the consumption read from the cluster is reused.
// Each reading lists the instances of every team: two scrapers, or a short
// interval, must not turn into as many calls to the Kubernetes API.
const usageTTL = 15 * time.Second

// Watch adds the gauges computed from the cluster: they are read at each
// scrape, so they cannot drift from the real state.
func (m *Metrics) Watch(src Source) {
	m.registry.MustRegister(&collector{src: src, ttl: usageTTL})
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
	limitDesc     = prometheus.NewDesc("dbaas_quota_limit", "Quota d'une équipe, par ressource : instances, storage (octets), cpu (cœurs), memory (octets).", []string{"team", "resource"}, nil)
)

type collector struct {
	src Source
	ttl time.Duration

	mu     sync.Mutex
	at     time.Time
	usages []core.TeamUsage
	err    error
}

func (c *collector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{instancesDesc, storageDesc, cpuDesc, memoryDesc, pendingDesc, upDesc, limitDesc} {
		ch <- d
	}
}

// read returns the consumption of the teams, from the cluster at most once
// per ttl.
func (c *collector) read() ([]core.TeamUsage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.at.IsZero() || time.Since(c.at) >= c.ttl {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		c.usages, c.err = c.src.Usages(ctx)
		c.at = time.Now()
	}
	return c.usages, c.err
}

func (c *collector) Collect(ch chan<- prometheus.Metric) {
	ch <- prometheus.MustNewConstMetric(pendingDesc, prometheus.GaugeValue, float64(c.src.PendingConfirmations()))
	for _, l := range c.src.Limits() {
		for name, value := range map[string]float64{
			"instances": float64(l.Usage.Instances), "storage": l.Usage.Storage.AsApproximateFloat64(),
			"cpu": l.Usage.CPU.AsApproximateFloat64(), "memory": l.Usage.Memory.AsApproximateFloat64(),
		} {
			ch <- prometheus.MustNewConstMetric(limitDesc, prometheus.GaugeValue, value, l.Team, name)
		}
	}
	usages, err := c.read()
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
