//go:build !windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gokin/internal/app"
	"gokin/internal/background"
	"gokin/internal/gitexec"
	"gokin/internal/testkit"
)

func TestForegroundCLIWorktreeLeaseFailures(t *testing.T) {
	root := testkit.ResolvedTempDir(t)
	repo := filepath.Join(root, "project")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	checkout := filepath.Join(repo, ".claude", "worktrees", "fixture")
	for _, args := range [][]string{
		{"init", "-qb", "main"},
		{"-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "base"},
		{"worktree", "add", "--detach", checkout, "HEAD"},
	} {
		if _, err := gitexec.RunWorktreeGit(t.Context(), repo, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	target, err := gitexec.RegisteredWorktreeAt(checkout)
	if err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(config, []byte("api: {active_provider: glm, glm_key: test-key-for-fixture}\nmodel: {provider: glm, name: glm-5.3-flash, fallback_providers: []}\nengine: {mode: tools}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	run := func(t *testing.T, wantError string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, "--print", "--bare", "--no-session-persistence", "--output-format", "json", "--config", config, "--base-url", "http://127.0.0.1:1", "--prompt", "/help clear")
		cmd.Dir = checkout
		cmd.Env = os.Environ()
		for key, value := range map[string]string{
			"GOKIN_TEST_AGENT_CALLER_CLI": "1", "HOME": root, "XDG_CONFIG_HOME": filepath.Join(root, "config"),
			"XDG_DATA_HOME": filepath.Join(root, "data"), "XDG_CACHE_HOME": filepath.Join(root, "cache"),
			"CLAUDE_CONFIG_DIR": filepath.Join(root, "claude"), "GOKIN_PROVIDER_HEALTH_FILE": filepath.Join(root, "health.json"),
			"GOKIN_MODEL": "", "GOKIN_BACKEND": "", "GOKIN_ENGINE_MODE": "tools",
		} {
			cmd.Env = replaceEnvironmentValue(cmd.Env, key, value)
		}
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		runErr := cmd.Run()
		var result app.HeadlessResult
		if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
			t.Fatalf("decode CLI result: %v, exit=%v, stdout=%q, stderr=%q", err, runErr, stdout.String(), stderr.String())
		}
		if wantError != "" {
			if runErr == nil || result.Error == nil || !strings.Contains(result.Error.Message, wantError) {
				t.Fatalf("expected startup rejection %q, exit=%v, stdout=%s", wantError, runErr, stdout.String())
			}
		} else if runErr != nil || result.Status != "success" || !strings.Contains(result.Result, "Clear conversation history") {
			t.Fatalf("local prompt did not run, exit=%v, stdout=%s, stderr=%q", runErr, stdout.String(), stderr.String())
		}
	}
	leasePath := filepath.Join(target.AdminDir, "gokin-background.lease")
	t.Run("read-only Git admin directory", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root can create files in a mode-0500 directory")
		}
		if err := os.Chmod(target.AdminDir, 0500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Chmod(target.AdminDir, 0700); err != nil {
				t.Error(err)
			}
		})
		run(t, "")
		if _, err := os.Lstat(leasePath); !os.IsNotExist(err) {
			t.Fatalf("unleased launch created a lease: %v", err)
		}
	})
	t.Run("read-only existing lease", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root can open a mode-0400 file read-write")
		}
		if err := os.WriteFile(leasePath, nil, 0400); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Remove(leasePath); err != nil {
				t.Error(err)
			}
		})
		run(t, "")
	})
	t.Run("exclusive lease", func(t *testing.T) {
		lease, err := background.AcquireWorktreeLease(target.AdminDir)
		if err != nil {
			t.Fatal(err)
		}
		defer lease.Release()
		run(t, background.ErrWorkerLeaseBusy.Error())
	})
	t.Run("invalid lease path", func(t *testing.T) {
		if err := os.Remove(leasePath); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(leasePath, 0700); err != nil {
			t.Fatal(err)
		}
		run(t, "not a regular file")
	})
}
