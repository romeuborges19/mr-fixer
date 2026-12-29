package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/romeuborges19/mr-fixer/internal/domain"
)

func TestDefaultConfigIsValid(t *testing.T) {
	cfg := Default()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("expected default config to be valid, got %v", err)
	}
	if cfg.Harness.Herdr.Template != "mr-fixer" {
		t.Fatalf("expected default template mr-fixer, got %q", cfg.Harness.Herdr.Template)
	}
	if !cfg.Behavior.OnlyAuthoredMRs {
		t.Fatal("expected only_authored_mrs true by default")
	}
	if cfg.Behavior.OnWorkspaceOpenBacklog != "process" {
		t.Fatalf("expected backlog policy process, got %q", cfg.Behavior.OnWorkspaceOpenBacklog)
	}
}

func TestLoadOverridesPartialYAML(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	content := `
polling:
  debounce_window: 30s
  max_batch_wait: 2m
behavior:
  require_clean_tree_on_spawn: false
`
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("load config failed: %v", err)
	}
	if cfg.Polling.DebounceWindow != 30*time.Second {
		t.Fatalf("expected 30s debounce, got %v", cfg.Polling.DebounceWindow)
	}
	if cfg.Behavior.RequireCleanTreeOnSpawn {
		t.Fatal("expected require_clean_tree_on_spawn false")
	}
	if cfg.Harness.Type != "herdr" {
		t.Fatalf("expected harness.type preserved as herdr, got %q", cfg.Harness.Type)
	}
}

func TestLoadRejectsUnknownFields(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("harness:\n  herdr:\n    workspace_reconcile: 15s\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(cfgPath); err == nil {
		t.Fatal("expected unknown field error")
	}
}

func TestLoadRejectsInvalidAccessLevel(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("forge:\n  gitlab:\n    min_author_access_level: admin\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(cfgPath); err == nil {
		t.Fatal("expected validation error")
	}
}

func TestLoadAcceptsEmptyFile(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("expected defaults for an empty file, got %v", err)
	}
	if cfg.Forge.GitLab.MinAuthorLevel() != domain.AccessLevelDeveloper {
		t.Fatalf("expected developer default, got %v", cfg.Forge.GitLab.MinAuthorLevel())
	}
}

func TestLoadRejectsInvalidBacklogMode(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("behavior:\n  on_workspace_open_backlog: nope\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(cfgPath); err == nil {
		t.Fatal("expected validation error")
	}
}
