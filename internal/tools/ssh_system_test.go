package tools

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestSSHResolvedAliasCannotBypassHostPolicy(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("OpenSSH is not installed")
	}
	for _, host := range []string{"127.0.0.1", "::1", "localhost"} {
		t.Run(host, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sshconfig")
			if err := os.WriteFile(path, []byte("Host remote-alias\n HostName "+host+"\n User fixture\n"), 0600); err != nil {
				t.Fatal(err)
			}
			tool := NewSSHTool()
			defer tool.Cleanup()
			tool.sshConfigPath = path
			result, err := tool.Execute(t.Context(), map[string]any{"host": "remote-alias", "command": "true"})
			if err != nil || result.Success {
				t.Fatal("alias resolved to a blocked destination and was allowed")
			}
		})
	}
}

func TestSSHAcceptsIPv6AndRejectsOptionOrTokenInjection(t *testing.T) {
	tool := NewSSHTool()
	defer tool.Cleanup()
	if err := tool.Validate(map[string]any{"host": "2001:db8::1", "command": "true"}); err != nil {
		t.Fatalf("literal IPv6 rejected: %v", err)
	}
	for _, host := range []string{"-V", "host$(touch x)", "host%h", "host'", "x/y", "ssh://host"} {
		if err := tool.Validate(map[string]any{"host": host, "command": "true"}); err == nil {
			t.Fatalf("unsafe host accepted: %q", host)
		}
	}
	for _, port := range []int{-1, 0, 65536} {
		if err := tool.Validate(map[string]any{"host": "example.invalid", "port": port, "command": "true"}); err == nil {
			t.Fatalf("invalid SSH port accepted: %d", port)
		}
	}
}

func TestSSHDefaultsDoNotOverrideUserConfig(t *testing.T) {
	tool := NewSSHTool()
	defer tool.Cleanup()
	cfg := tool.buildConfig(map[string]any{"host": "production"})
	if !cfg.SystemSSH || cfg.User != "" || cfg.Port != 0 || cfg.KeyPath != "" || cfg.KnownHostsPath != "" {
		t.Fatal("implicit defaults shadow the user's OpenSSH settings")
	}
}
