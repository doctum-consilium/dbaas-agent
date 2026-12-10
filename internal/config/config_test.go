package config

import (
	"testing"
	"time"
)

func TestDefaultsAreSafe(t *testing.T) {
	for _, name := range []string{"DRY_RUN", "KUBE_MODE", "LLM_MODE", "CONFIRMATION_TTL_SECONDS", "MCP_EXPOSE_CONFIRM", "API_TOKEN", "BACKUP_DESTINATION_PATH"} {
		t.Setenv(name, "")
	}
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.LLMMode != "mock" || c.TTL != 5*time.Minute || c.DryRun || c.MCPExposeConfirm || c.KubeMode != "real" || c.Addr != ":8080" {
		t.Fatalf("défauts inattendus : %+v", c)
	}
}

func TestValuesAreRead(t *testing.T) {
	t.Setenv("DRY_RUN", "true")
	t.Setenv("CONFIRMATION_TTL_SECONDS", "60")
	t.Setenv("LLM_MODE", "live")
	t.Setenv("KUBE_MODE", "fake")
	t.Setenv("MCP_EXPOSE_CONFIRM", "true")
	t.Setenv("BACKUP_DESTINATION_PATH", " s3://b ")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !c.DryRun || c.TTL != time.Minute || c.LLMMode != "live" || c.KubeMode != "fake" || !c.MCPExposeConfirm || c.BackupDestinationPath != "s3://b" {
		t.Fatalf("valeurs mal lues : %+v", c)
	}
}

func TestATypoIsAnErrorNotADefault(t *testing.T) {
	for name, value := range map[string]string{
		"DRY_RUN":                  "ture",
		"CONFIRMATION_TTL_SECONDS": "-5",
		"KUBE_MODE":                "prod",
		"LLM_MODE":                 "gpt",
		"MCP_EXPOSE_CONFIRM":       "oui",
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, value)
			if _, err := Load(); err == nil {
				t.Fatalf("%s=%s aurait dû être refusé", name, value)
			}
		})
	}
}
