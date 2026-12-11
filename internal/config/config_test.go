package config

import (
	"strings"
	"testing"
	"time"
)

func from(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

func TestDefaultsAreSafe(t *testing.T) {
	c, err := LoadFrom(from(nil))
	if err != nil {
		t.Fatal(err)
	}
	if c.LLMMode != "mock" || c.TTL != 5*time.Minute || c.DryRun || c.MCPExposeConfirm || c.KubeMode != "real" || c.Addr != ":8080" {
		t.Fatalf("défauts inattendus : %+v", c)
	}
	p := c.Platform
	if p.MaxReplicas != 3 || p.MaxCPU.String() != "2" || p.MaxMemory.String() != "2Gi" || p.MaxStorage.String() != "20Gi" ||
		p.DefaultCPU.String() != "500m" || p.DefaultMemory.String() != "512Mi" || p.CPURequestFraction != 1 || p.MemoryRequestFraction != 1 ||
		p.MaxConnections != 100 || len(p.NodeSelector) != 0 || p.PriorityClass != "" || p.StorageClass != "" {
		t.Fatalf("plafonds par défaut inattendus : %+v", p)
	}
	if c.Kube.Timeout != 15*time.Second || c.Kube.QPS != 5 || c.Kube.Burst != 10 || c.Kube.PageSize != 100 {
		t.Fatalf("bornes du client Kubernetes : %+v", c.Kube)
	}
	if c.MaxRequestBytes != 65536 || c.RatePerMinute != 120 || c.RateBurst != 30 || c.ShutdownGrace != 20*time.Second || c.RequireUser || c.TrustedUserHeader != "" {
		t.Fatalf("protections de l'API : %+v", c)
	}
}

func TestValuesAreRead(t *testing.T) {
	c, err := LoadFrom(from(map[string]string{
		"DRY_RUN": "true", "CONFIRMATION_TTL_SECONDS": "60", "LLM_MODE": "live", "KUBE_MODE": "fake", "MCP_EXPOSE_CONFIRM": "true",
		"BACKUP_DESTINATION_PATH": " s3://b ", "BACKUP_CREDENTIALS_SECRET": "c",
		"INSTANCE_NODE_SELECTOR": "node-pool=apps-b, zone=a", "INSTANCE_PRIORITY_CLASS": "basse", "INSTANCE_STORAGE_CLASS": "rapide",
		"MAX_REPLICAS_PER_INSTANCE": "1", "INSTANCE_MAX_CPU": "500m", "INSTANCE_MAX_MEMORY": "256Mi", "INSTANCE_MAX_STORAGE": "5Gi",
		"INSTANCE_CPU_REQUEST_FRACTION": "0.1", "INSTANCE_MEMORY_REQUEST_FRACTION": "0.5", "INSTANCE_MAX_CONNECTIONS": "50",
		"TRUSTED_USER_HEADER": "X-Auth-Request-Email", "REQUIRE_USER": "true",
		"KUBE_TIMEOUT_SECONDS": "5", "KUBE_QPS": "2", "KUBE_BURST": "4", "KUBE_LIST_PAGE_SIZE": "20",
		"MAX_REQUEST_BYTES": "2048", "RATE_LIMIT_PER_MINUTE": "0", "RATE_LIMIT_BURST": "5", "SHUTDOWN_GRACE_SECONDS": "3",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !c.DryRun || c.TTL != time.Minute || c.LLMMode != "live" || c.KubeMode != "fake" || !c.MCPExposeConfirm || c.BackupDestinationPath != "s3://b" {
		t.Fatalf("valeurs mal lues : %+v", c)
	}
	p := c.Platform
	if p.NodeSelector["node-pool"] != "apps-b" || p.NodeSelector["zone"] != "a" || p.PriorityClass != "basse" || p.StorageClass != "rapide" ||
		p.MaxReplicas != 1 || p.MaxCPU.String() != "500m" || p.MaxMemory.String() != "256Mi" || p.MaxStorage.String() != "5Gi" ||
		p.CPURequestFraction != 0.1 || p.MemoryRequestFraction != 0.5 || p.MaxConnections != 50 {
		t.Fatalf("plafonds mal lus : %+v", p)
	}
	// The default size of an instance follows a maximum set below it.
	if p.DefaultCPU.String() != "500m" || p.DefaultMemory.String() != "256Mi" {
		t.Fatalf("taille par défaut au-dessus du plafond : %s, %s", p.DefaultCPU.String(), p.DefaultMemory.String())
	}
	if c.TrustedUserHeader != "X-Auth-Request-Email" || !c.RequireUser || c.Kube.Timeout != 5*time.Second || c.Kube.QPS != 2 || c.Kube.Burst != 4 || c.Kube.PageSize != 20 ||
		c.MaxRequestBytes != 2048 || c.RatePerMinute != 0 || c.RateBurst != 5 || c.ShutdownGrace != 3*time.Second {
		t.Fatalf("protections mal lues : %+v", c)
	}
}

func TestOldStorageClassNameStillWorks(t *testing.T) {
	c, err := LoadFrom(from(map[string]string{"STORAGE_CLASS": "ancienne"}))
	if err != nil || c.Platform.StorageClass != "ancienne" {
		t.Fatalf("STORAGE_CLASS : %v %+v", err, c)
	}
	c, _ = LoadFrom(from(map[string]string{"STORAGE_CLASS": "ancienne", "INSTANCE_STORAGE_CLASS": "nouvelle"}))
	if c.Platform.StorageClass != "nouvelle" {
		t.Fatal("INSTANCE_STORAGE_CLASS doit primer")
	}
}

func TestATypoIsAnErrorNotADefault(t *testing.T) {
	for name, value := range map[string]string{
		"DRY_RUN":                          "ture",
		"CONFIRMATION_TTL_SECONDS":         "-5",
		"KUBE_MODE":                        "prod",
		"LLM_MODE":                         "gpt",
		"MCP_EXPOSE_CONFIRM":               "oui",
		"REQUIRE_USER":                     "oui",
		"TRUSTED_USER_HEADER":              "X Auth: moi",
		"INSTANCE_NODE_SELECTOR":           "node-pool",
		"MAX_REPLICAS_PER_INSTANCE":        "0",
		"INSTANCE_MAX_CPU":                 "beaucoup",
		"INSTANCE_MAX_MEMORY":              "64Mi",
		"INSTANCE_MAX_STORAGE":             "-1Gi",
		"INSTANCE_DEFAULT_CPU":             "4",
		"INSTANCE_CPU_REQUEST_FRACTION":    "1.5",
		"INSTANCE_MEMORY_REQUEST_FRACTION": "0",
		"INSTANCE_MAX_CONNECTIONS":         "5",
		"KUBE_QPS":                         "0",
		"KUBE_TIMEOUT_SECONDS":             "vite",
		"MAX_REQUEST_BYTES":                "10",
		"RATE_LIMIT_PER_MINUTE":            "-1",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := LoadFrom(from(map[string]string{name: value})); err == nil {
				t.Fatalf("%s=%s aurait dû être refusé", name, value)
			}
		})
	}
}

func TestHalfAnObjectStoreIsRefused(t *testing.T) {
	for name, values := range map[string]map[string]string{
		"chemin sans secret":  {"BACKUP_DESTINATION_PATH": "s3://b"},
		"secret sans chemin":  {"BACKUP_CREDENTIALS_SECRET": "c"},
		"adresse sans chemin": {"BACKUP_ENDPOINT_URL": "http://s3"},
	} {
		if _, err := LoadFrom(from(values)); err == nil || !strings.Contains(err.Error(), "BACKUP_") {
			t.Errorf("%s : %v", name, err)
		}
	}
	// No object store at all is a valid installation.
	if c, err := LoadFrom(from(nil)); err != nil || c.BackupDestinationPath != "" {
		t.Fatalf("sans stockage objet : %v", err)
	}
}
