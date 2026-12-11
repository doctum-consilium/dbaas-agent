// Package config reads the settings from the environment.
package config

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/doctum-consilium/dbaas-agent/internal/cluster"
	"github.com/doctum-consilium/dbaas-agent/internal/core"
)

// Config is every setting of the service.
type Config struct {
	Addr       string
	KubeMode   string // real or fake
	DryRun     bool
	QuotasFile string
	AuditPath  string
	TTL        time.Duration
	APIToken   string
	// MCPExposeConfirm adds confirm_action to the MCP tools.
	MCPExposeConfirm bool

	// TrustedUserHeader names the header in which an authenticating proxy
	// passes the user, for example X-Auth-Request-Email. Empty: the caller
	// names itself with X-Actor, which proves nothing.
	TrustedUserHeader string
	// RequireUser refuses with 401 a request that carries no identity.
	RequireUser bool

	// MaxRequestBytes bounds the body of a request.
	MaxRequestBytes int64
	// RatePerMinute and RateBurst bound the requests of one user.
	// RatePerMinute = 0 turns the limit off.
	RatePerMinute int
	RateBurst     int
	// ShutdownGrace is how long running requests get to finish on SIGTERM.
	ShutdownGrace time.Duration

	// Kube bounds the calls to the Kubernetes API.
	Kube cluster.RealOptions
	// Platform is where instances run and how big they may get.
	Platform core.Platform

	BackupDestinationPath   string
	BackupEndpointURL       string
	BackupCredentialsSecret string
	PostgresImage           string

	LLMMode    string // mock or live
	LLMBaseURL string
	LLMModel   string
	LLMAPIKey  string
}

// Load reads the environment. It fails on a value it cannot understand
// rather than falling back to a default: DRY_RUN=ture must not mean false.
func Load() (*Config, error) { return LoadFrom(os.Getenv) }

var (
	headerName = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
	labelPart  = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9_./-]{0,251}[A-Za-z0-9])?$`)
)

// reader reads typed settings and keeps the first error.
type reader struct {
	getenv func(string) string
	err    error
}

func (r *reader) str(name, fallback string) string {
	if v := strings.TrimSpace(r.getenv(name)); v != "" {
		return v
	}
	return fallback
}

func (r *reader) fail(format string, a ...any) {
	if r.err == nil {
		r.err = fmt.Errorf(format, a...)
	}
}

func (r *reader) boolean(name string) bool {
	v, err := strconv.ParseBool(r.str(name, "false"))
	if err != nil {
		r.fail("%s doit valoir true ou false", name)
	}
	return v
}

// integer reads an integer of at least min.
func (r *reader) integer(name string, fallback, min int) int {
	v, err := strconv.Atoi(r.str(name, strconv.Itoa(fallback)))
	if err != nil || v < min {
		r.fail("%s doit être un entier d'au moins %d", name, min)
	}
	return v
}

func (r *reader) quantity(name, fallback string) resource.Quantity {
	q, err := resource.ParseQuantity(r.str(name, fallback))
	if err != nil || q.Sign() <= 0 {
		r.fail("%s doit être une quantité Kubernetes positive, par exemple 500m ou 2Gi", name)
	}
	return q
}

func (r *reader) fraction(name string) float64 {
	v, err := strconv.ParseFloat(r.str(name, "1"), 64)
	if err != nil || !(v > 0 && v <= 1) {
		r.fail("%s doit être un nombre dans ]0, 1], par exemple 0.25", name)
	}
	return v
}

// selector reads "clé=valeur,clé=valeur".
func (r *reader) selector(name string) map[string]string {
	raw := r.str(name, "")
	if raw == "" {
		return nil
	}
	out := map[string]string{}
	for _, pair := range strings.Split(raw, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(pair), "=")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if !ok || !labelPart.MatchString(k) || (v != "" && !labelPart.MatchString(v)) {
			r.fail("%s doit s'écrire clé=valeur[,clé=valeur], par exemple node-pool=apps-b", name)
			return nil
		}
		out[k] = v
	}
	return out
}

// LoadFrom reads the settings through getenv.
func LoadFrom(getenv func(string) string) (*Config, error) {
	r := &reader{getenv: getenv}
	c := &Config{
		Addr:                    r.str("ADDR", ":8080"),
		KubeMode:                r.str("KUBE_MODE", "real"),
		QuotasFile:              r.str("QUOTAS_FILE", "quotas.yaml"),
		AuditPath:               r.str("AUDIT_LOG_PATH", ""),
		APIToken:                r.str("API_TOKEN", ""),
		TrustedUserHeader:       r.str("TRUSTED_USER_HEADER", ""),
		BackupDestinationPath:   r.str("BACKUP_DESTINATION_PATH", ""),
		BackupEndpointURL:       r.str("BACKUP_ENDPOINT_URL", ""),
		BackupCredentialsSecret: r.str("BACKUP_CREDENTIALS_SECRET", ""),
		PostgresImage:           r.str("POSTGRES_IMAGE", ""),
		LLMMode:                 r.str("LLM_MODE", "mock"),
		LLMBaseURL:              r.str("LLM_BASE_URL", "http://localhost:11434/v1"),
		LLMModel:                r.str("LLM_MODEL", ""),
		LLMAPIKey:               r.str("LLM_API_KEY", ""),
	}
	c.DryRun = r.boolean("DRY_RUN")
	c.MCPExposeConfirm = r.boolean("MCP_EXPOSE_CONFIRM")
	c.RequireUser = r.boolean("REQUIRE_USER")
	c.TTL = time.Duration(r.integer("CONFIRMATION_TTL_SECONDS", 300, 1)) * time.Second
	c.MaxRequestBytes = int64(r.integer("MAX_REQUEST_BYTES", 65536, 1024))
	c.RatePerMinute = r.integer("RATE_LIMIT_PER_MINUTE", 120, 0)
	c.RateBurst = r.integer("RATE_LIMIT_BURST", 30, 1)
	c.ShutdownGrace = time.Duration(r.integer("SHUTDOWN_GRACE_SECONDS", 20, 1)) * time.Second

	c.Kube = cluster.RealOptions{
		Timeout:  time.Duration(r.integer("KUBE_TIMEOUT_SECONDS", 15, 1)) * time.Second,
		QPS:      float32(r.integer("KUBE_QPS", 5, 1)),
		Burst:    r.integer("KUBE_BURST", 10, 1),
		PageSize: int64(r.integer("KUBE_LIST_PAGE_SIZE", 100, 1)),
	}

	c.Platform = core.Platform{
		NodeSelector:  r.selector("INSTANCE_NODE_SELECTOR"),
		PriorityClass: r.str("INSTANCE_PRIORITY_CLASS", ""),
		// STORAGE_CLASS is the name this setting had before the others came.
		StorageClass:          r.str("INSTANCE_STORAGE_CLASS", r.str("STORAGE_CLASS", "")),
		MaxReplicas:           int64(r.integer("MAX_REPLICAS_PER_INSTANCE", 3, 1)),
		MaxCPU:                r.quantity("INSTANCE_MAX_CPU", "2"),
		MaxMemory:             r.quantity("INSTANCE_MAX_MEMORY", "2Gi"),
		MaxStorage:            r.quantity("INSTANCE_MAX_STORAGE", "20Gi"),
		CPURequestFraction:    r.fraction("INSTANCE_CPU_REQUEST_FRACTION"),
		MemoryRequestFraction: r.fraction("INSTANCE_MEMORY_REQUEST_FRACTION"),
		MaxConnections:        int64(r.integer("INSTANCE_MAX_CONNECTIONS", 100, 20)),
	}
	// Without a default of its own, an instance takes the usual default,
	// or the maximum when the maximum is smaller.
	c.Platform.DefaultCPU = r.quantity("INSTANCE_DEFAULT_CPU", smaller("500m", c.Platform.MaxCPU))
	c.Platform.DefaultMemory = r.quantity("INSTANCE_DEFAULT_MEMORY", smaller("512Mi", c.Platform.MaxMemory))

	if r.err != nil {
		return nil, r.err
	}
	if c.KubeMode != "real" && c.KubeMode != "fake" {
		return nil, fmt.Errorf("KUBE_MODE doit valoir real ou fake")
	}
	if c.LLMMode != "mock" && c.LLMMode != "live" {
		return nil, fmt.Errorf("LLM_MODE doit valoir mock ou live")
	}
	if c.TrustedUserHeader != "" && !headerName.MatchString(c.TrustedUserHeader) {
		return nil, fmt.Errorf("TRUSTED_USER_HEADER doit être un nom d'en-tête HTTP, par exemple X-Auth-Request-Email")
	}
	if c.Platform.DefaultCPU.Cmp(c.Platform.MaxCPU) > 0 || c.Platform.DefaultMemory.Cmp(c.Platform.MaxMemory) > 0 {
		return nil, fmt.Errorf("INSTANCE_DEFAULT_CPU et INSTANCE_DEFAULT_MEMORY ne peuvent pas dépasser INSTANCE_MAX_CPU et INSTANCE_MAX_MEMORY")
	}
	if err := c.Platform.Validate(); err != nil {
		return nil, fmt.Errorf("plafonds des instances : %w", err)
	}
	// Half an object store is a typo, not a choice: without this check the
	// service would start with backups silently off.
	if (c.BackupDestinationPath == "") != (c.BackupCredentialsSecret == "") {
		return nil, fmt.Errorf("BACKUP_DESTINATION_PATH et BACKUP_CREDENTIALS_SECRET vont ensemble : les deux, ou aucun")
	}
	if c.BackupEndpointURL != "" && c.BackupDestinationPath == "" {
		return nil, fmt.Errorf("BACKUP_ENDPOINT_URL est posé sans BACKUP_DESTINATION_PATH")
	}
	return c, nil
}

func smaller(a string, b resource.Quantity) string {
	if q := resource.MustParse(a); q.Cmp(b) < 0 {
		return a
	}
	return b.String()
}
