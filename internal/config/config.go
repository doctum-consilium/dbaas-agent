// Package config reads the settings from the environment.
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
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

	BackupDestinationPath   string
	BackupEndpointURL       string
	BackupCredentialsSecret string
	PostgresImage           string
	StorageClass            string

	LLMMode    string // mock or live
	LLMBaseURL string
	LLMModel   string
	LLMAPIKey  string
}

func env(name, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return fallback
}

// Load reads the environment. It fails on a value it cannot understand
// rather than falling back to a default: DRY_RUN=ture must not mean false.
func Load() (*Config, error) {
	c := &Config{
		Addr:                    env("ADDR", ":8080"),
		KubeMode:                env("KUBE_MODE", "real"),
		QuotasFile:              env("QUOTAS_FILE", "quotas.yaml"),
		AuditPath:               env("AUDIT_LOG_PATH", ""),
		APIToken:                env("API_TOKEN", ""),
		BackupDestinationPath:   env("BACKUP_DESTINATION_PATH", ""),
		BackupEndpointURL:       env("BACKUP_ENDPOINT_URL", ""),
		BackupCredentialsSecret: env("BACKUP_CREDENTIALS_SECRET", ""),
		PostgresImage:           env("POSTGRES_IMAGE", ""),
		StorageClass:            env("STORAGE_CLASS", ""),
		LLMMode:                 env("LLM_MODE", "mock"),
		LLMBaseURL:              env("LLM_BASE_URL", "http://localhost:11434/v1"),
		LLMModel:                env("LLM_MODEL", ""),
		LLMAPIKey:               env("LLM_API_KEY", ""),
	}
	var err error
	if c.DryRun, err = strconv.ParseBool(env("DRY_RUN", "false")); err != nil {
		return nil, fmt.Errorf("DRY_RUN doit valoir true ou false")
	}
	if c.MCPExposeConfirm, err = strconv.ParseBool(env("MCP_EXPOSE_CONFIRM", "false")); err != nil {
		return nil, fmt.Errorf("MCP_EXPOSE_CONFIRM doit valoir true ou false")
	}
	seconds, err := strconv.Atoi(env("CONFIRMATION_TTL_SECONDS", "300"))
	if err != nil || seconds <= 0 {
		return nil, fmt.Errorf("CONFIRMATION_TTL_SECONDS doit être un entier positif")
	}
	c.TTL = time.Duration(seconds) * time.Second
	if c.KubeMode != "real" && c.KubeMode != "fake" {
		return nil, fmt.Errorf("KUBE_MODE doit valoir real ou fake")
	}
	if c.LLMMode != "mock" && c.LLMMode != "live" {
		return nil, fmt.Errorf("LLM_MODE doit valoir mock ou live")
	}
	return c, nil
}
