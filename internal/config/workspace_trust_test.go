package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestProjectConfigCannotSelfAuthorizeTrustedWorkspace(t *testing.T) {
	project := t.TempDir()
	configDir := filepath.Join(project, ".gokin")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	projectConfig := []byte("hooks:\n  enabled: true\n  trusted_workspaces:\n    - " + project + "\n")
	if err := os.WriteFile(filepath.Join(configDir, "config.yaml"), projectConfig, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(project)

	cfg := DefaultConfig()
	cfg.Hooks.TrustedWorkspaces = []string{"/user-approved/workspace"}
	loadProjectConfig(cfg)

	want := []string{"/user-approved/workspace"}
	if !reflect.DeepEqual(cfg.Hooks.TrustedWorkspaces, want) {
		t.Fatalf("project changed user trust ledger: got %#v, want %#v",
			cfg.Hooks.TrustedWorkspaces, want)
	}
	if cfg.Hooks.Enabled {
		t.Fatal("an untrusted project enabled hooks")
	}
	cfg.Hooks.TrustedWorkspaces = []string{project}
	loadProjectConfig(cfg)
	if !cfg.Hooks.Enabled {
		t.Fatal("hook configuration of a trusted project was not merged")
	}
}

func TestProjectConfigCannotCreateTrustFromEmptyUserLedger(t *testing.T) {
	project := t.TempDir()
	configDir := filepath.Join(project, ".gokin")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(configDir, "config.yaml"),
		[]byte("hooks:\n  trusted_workspaces:\n    - "+project+"\n"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	t.Chdir(project)

	cfg := DefaultConfig()
	loadProjectConfig(cfg)
	if len(cfg.Hooks.TrustedWorkspaces) != 0 {
		t.Fatalf("project self-authorized trust: %#v", cfg.Hooks.TrustedWorkspaces)
	}
}

func TestCanonicalWorkspace_Empty(t *testing.T) {
	got, err := canonicalWorkspace("")
	if err != nil || got != "" {
		t.Fatalf("canonicalWorkspace('') = (%q, %v), want ('', nil)", got, err)
	}
}

func TestCanonicalWorkspace_Whitespace(t *testing.T) {
	got, err := canonicalWorkspace("   ")
	if err != nil || got != "" {
		t.Fatalf("canonicalWorkspace('   ') = (%q, %v), want ('', nil)", got, err)
	}
}

func TestCanonicalWorkspace_RelativePath(t *testing.T) {
	got, err := canonicalWorkspace(".")
	if err != nil {
		t.Fatalf("canonicalWorkspace('.') error: %v", err)
	}
	if got == "" || !filepath.IsAbs(got) {
		t.Fatalf("expected absolute path, got %q", got)
	}
}

func TestCanonicalWorkspace_Tilde(t *testing.T) {
	got, err := canonicalWorkspace("~/test")
	if err != nil {
		t.Fatalf("canonicalWorkspace('~/test') error: %v", err)
	}
	if got == "" {
		t.Fatal("expected non-empty path for ~/test")
	}
	// Should not contain ~
	if strings.Contains(got, "~") {
		t.Fatalf("tilde should be expanded, got %q", got)
	}
}

func TestCanonicalWorkspace_TildeOnly(t *testing.T) {
	got, err := canonicalWorkspace("~")
	if err != nil {
		t.Fatalf("canonicalWorkspace('~') error: %v", err)
	}
	if got == "" {
		t.Fatal("expected non-empty path for ~")
	}
}
