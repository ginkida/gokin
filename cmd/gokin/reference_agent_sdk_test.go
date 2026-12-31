package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func rejectOfficialSDKChildRace(t *testing.T, output []byte) {
	t.Helper()
	// SDK consumers may intentionally close after an error result. A race
	// diagnostic from the child must fail even if shutdown masks its exit code.
	if strings.Contains(string(output), "WARNING: DATA RACE") {
		t.Fatalf("race-built SDK child reported a data race:\n%s", output)
	}
}

// Independent opt-in acceptance. Ordinary tests need no npm/account/network.
func TestOfficialAgentSDKTextCompatibility(t *testing.T) {
	root := os.Getenv("GOKIN_AGENT_SDK_REFERENCE")
	if root == "" {
		t.Skip("set GOKIN_AGENT_SDK_REFERENCE to an npm prefix containing @anthropic-ai/claude-agent-sdk")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(t.TempDir(), "gokin")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	build := exec.CommandContext(ctx, "go", "build", "-race", "-o", binary, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	t.Run("message-uuid", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_message_uuid.mjs"))
		cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
		out, err := cmd.CombinedOutput()
		rejectOfficialSDKChildRace(t, out)
		if err != nil {
			t.Fatalf("official SDK message UUIDs: %v\n%s", err, out)
		}
		t.Logf("%s", out)
	})
	for _, mode := range []string{"forward", "default"} {
		name := "delegated-transcript"
		if mode == "default" {
			name += "-default"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_delegated_transcript.mjs"), mode)
			cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
			out, err := cmd.CombinedOutput()
			rejectOfficialSDKChildRace(t, out)
			if err != nil {
				t.Fatalf("official SDK delegated transcript: %v\n%s", err, out)
			}
			t.Logf("%s", out)
		})
	}
	t.Run("aborted-transcript", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_aborted_transcript.mjs"))
		cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
		out, err := cmd.CombinedOutput()
		rejectOfficialSDKChildRace(t, out)
		if err != nil {
			t.Fatalf("official SDK aborted transcript: %v\n%s", err, out)
		}
		t.Logf("%s", out)
	})
	t.Run("interrupted-agent", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_interrupted_agent.mjs"))
		cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
		out, err := cmd.CombinedOutput()
		rejectOfficialSDKChildRace(t, out)
		if err != nil {
			t.Fatalf("official SDK interrupted agent: %v\n%s", err, out)
		}
		t.Logf("%s", out)
	})
	t.Run("background-transcript", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_background_transcript.mjs"))
		cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
		out, err := cmd.CombinedOutput()
		rejectOfficialSDKChildRace(t, out)
		if err != nil {
			t.Fatalf("official SDK background transcript: %v\n%s", err, out)
		}
		t.Logf("%s", out)
	})
	for _, mode := range []string{"live-foreground", "live-background", "final-active", "late"} {
		t.Run("nested-report-"+mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_nested_reports.mjs"), mode)
			cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
			out, err := cmd.CombinedOutput()
			rejectOfficialSDKChildRace(t, out)
			if err != nil {
				t.Fatalf("official SDK nested report %s: %v\n%s", mode, err, out)
			}
			t.Logf("%s", out)
		})
	}
	for _, mode := range []string{"ready", "claimed", "nested-ready"} {
		t.Run("task-report-restart-"+mode, func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("fixture uses SIGKILL")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 65*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_report_restart.mjs"), mode)
			cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
			out, err := cmd.CombinedOutput()
			rejectOfficialSDKChildRace(t, out)
			if err != nil {
				t.Fatalf("official SDK report restart %s: %v\n%s", mode, err, out)
			}
			t.Logf("%s", out)
		})
	}
	for _, mode := range []string{"targeted", "all"} {
		t.Run("background-running-"+mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_background_running.mjs"), mode)
			cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
			out, err := cmd.CombinedOutput()
			rejectOfficialSDKChildRace(t, out)
			if err != nil {
				t.Fatalf("official SDK background running task %s: %v\n%s", mode, err, out)
			}
			t.Logf("%s", out)
		})
	}
	for _, mode := range []string{"targeted", "all", "explicit-stop", "foreground"} {
		t.Run("background-bash-"+mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_background_bash.mjs"), mode)
			cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
			out, err := cmd.CombinedOutput()
			rejectOfficialSDKChildRace(t, out)
			if err != nil {
				t.Fatalf("official SDK background Bash %s: %v\n%s", mode, err, out)
			}
			t.Logf("%s", out)
		})
	}
	t.Run("background-task-output", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_task_output.mjs"))
		cmd.Env = append(os.Environ(), "GOKIN_REFERENCE_BINARY="+binary)
		out, err := cmd.CombinedOutput()
		rejectOfficialSDKChildRace(t, out)
		if err != nil {
			t.Fatalf("official SDK task output: %v\n%s", err, out)
		}
		t.Logf("%s", out)
	})
	t.Run("stop-background-task", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_stop_task.mjs"))
		cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
		out, err := cmd.CombinedOutput()
		rejectOfficialSDKChildRace(t, out)
		if err != nil {
			t.Fatalf("official SDK stopTask: %v\n%s", err, out)
		}
		t.Logf("%s", out)
	})
	t.Run("worktree-launch", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("fixture uses the Unix system Git")
		}
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_worktree_launch.mjs"))
		cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
		out, err := cmd.CombinedOutput()
		rejectOfficialSDKChildRace(t, out)
		if err != nil {
			t.Fatalf("official SDK worktree launch: %v\n%s", err, out)
		}
		t.Logf("%s", out)
	})
	for _, mode := range []string{"full", "deferred", "removal", "discard", "discard-switched", "discard-submodule", "discard-large", "resume", "owner-resume"} {
		t.Run("session-worktree-"+mode, func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("fixture uses the Unix system Git")
			}
			timeout := 45 * time.Second
			if mode == "resume" || mode == "owner-resume" || mode == "discard-large" {
				timeout = 90 * time.Second
			}
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()
			cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_session_worktree.mjs"), mode)
			cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
			out, err := cmd.CombinedOutput()
			rejectOfficialSDKChildRace(t, out)
			if err != nil {
				t.Fatalf("official SDK session worktree: %v\n%s", err, out)
			}
			t.Logf("%s", out)
		})
	}
	for _, mode := range []string{"hook", "hook-http"} {
		t.Run("worktree-launch-"+mode, func(t *testing.T) {
			if runtime.GOOS == "windows" {
				t.Skip("fixture uses the Unix system Git")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_worktree_launch.mjs"), mode)
			cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
			out, err := cmd.CombinedOutput()
			rejectOfficialSDKChildRace(t, out)
			if err != nil {
				t.Fatalf("official SDK WorktreeCreate launch: %v\n%s", err, out)
			}
			t.Logf("%s", out)
		})
	}
	t.Run("worktree-catalog", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_worktree_catalog.mjs"))
		cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary, "GOKIN_USE_CLAUDE_REFERENCE=0")
		out, err := cmd.CombinedOutput()
		rejectOfficialSDKChildRace(t, out)
		if err != nil {
			t.Fatalf("official SDK worktree catalog: %v\n%s", err, out)
		}
		t.Logf("%s", out)
	})
	t.Run("read-file", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_read_file.mjs"))
		cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
		out, err := cmd.CombinedOutput()
		rejectOfficialSDKChildRace(t, out)
		if err != nil {
			t.Fatalf("official SDK readFile: %v\n%s", err, out)
		}
		t.Logf("%s", out)
	})
	t.Run("reload-plugins", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_plugin_reload.mjs"))
		cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
		out, err := cmd.CombinedOutput()
		rejectOfficialSDKChildRace(t, out)
		if err != nil {
			t.Fatalf("official SDK reloadPlugins: %v\n%s", err, out)
		}
		t.Logf("%s", out)
	})
	for _, mode := range []string{"mcp-read-resource", "mcp-call"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_mcp_resource.mjs"), mode)
			cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
			out, err := cmd.CombinedOutput()
			rejectOfficialSDKChildRace(t, out)
			if err != nil {
				t.Fatalf("official SDK %s: %v\n%s", mode, err, out)
			}
			t.Logf("%s", out)
		})
	}
	t.Run("mcp-call-cold", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_mcp_cold.mjs"))
		cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
		out, err := cmd.CombinedOutput()
		rejectOfficialSDKChildRace(t, out)
		if err != nil {
			t.Fatalf("official SDK cold MCP call: %v\n%s", err, out)
		}
		t.Logf("%s", out)
	})
	for _, mode := range []string{"file-agents", "inline-agents-flag", "inline-agents-path", "inline-agents-sdk", "inline-agents-precedence", "inline-agents-invalid", "worktree-agent", "worktree-task", "worktree-agent-dirty", "worktree-agent-hook", "worktree-agent-hook-http", "worktree-agent-hook-sdk", "worktree-agent-hook-sdk-invalid"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_file_agents.mjs"), mode)
			cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
			out, err := cmd.CombinedOutput()
			rejectOfficialSDKChildRace(t, out)
			if err != nil {
				t.Fatalf("official SDK %s: %v\n%s", mode, err, out)
			}
			t.Logf("%s", out)
		})
	}
	for _, mode := range []string{"main-agent-cli", "main-agent-sdk", "main-agent-sdk-override", "main-agent-resume", "main-agent-settings"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_main_agent.mjs"), mode)
			cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
			out, err := cmd.CombinedOutput()
			rejectOfficialSDKChildRace(t, out)
			if err != nil {
				t.Fatalf("official SDK %s: %v\n%s", mode, err, out)
			}
			t.Logf("%s", out)
		})
	}
	t.Run("main-agent-allowlist", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_agent_allowlist.mjs"))
		cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
		out, err := cmd.CombinedOutput()
		rejectOfficialSDKChildRace(t, out)
		if err != nil {
			t.Fatalf("official SDK main agent allow-list: %v\n%s", err, out)
		}
		t.Logf("%s", out)
	})
	for _, mode := range []string{"sources-default", "sources-empty", "sources-user", "sources-project", "sources-local", "sources-reverse", "sources-invalid"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_setting_sources.mjs"), mode)
			cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
			out, err := cmd.CombinedOutput()
			rejectOfficialSDKChildRace(t, out)
			if err != nil {
				t.Fatalf("official SDK %s: %v\n%s", mode, err, out)
			}
			t.Logf("%s", out)
		})
	}
	for _, mode := range []string{"path-rules", "path-rules-excluded"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_path_rules.mjs"), mode)
			cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
			out, err := cmd.CombinedOutput()
			rejectOfficialSDKChildRace(t, out)
			if err != nil {
				t.Fatalf("official SDK %s: %v\n%s", mode, err, out)
			}
			t.Logf("%s", out)
		})
	}
	for _, mode := range []string{
		"agents-md-default", "agents-md-claude-default", "agents-md-local-default", "agents-md-both",
		"agents-md-claude-only", "agents-md-managed-only", "agents-md-excluded", "agents-md-glob-excluded",
		"agents-md-project-only", "agents-md-project-agents", "agents-md-root-claude-excluded",
	} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_agents_md.mjs"), mode)
			cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
			out, err := cmd.CombinedOutput()
			rejectOfficialSDKChildRace(t, out)
			if err != nil {
				t.Fatalf("official SDK %s: %v\n%s", mode, err, out)
			}
			t.Logf("%s", out)
		})
	}
	for _, mode := range []string{
		"worktree-local-nested", "worktree-local-linked", "worktree-local-excluded", "worktree-local-legacy", "worktree-local-untrusted",
	} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_worktree_local.mjs"), mode)
			cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
			out, err := cmd.CombinedOutput()
			rejectOfficialSDKChildRace(t, out)
			if err != nil {
				t.Fatalf("official SDK %s: %v\n%s", mode, err, out)
			}
			t.Logf("%s", out)
		})
	}
	t.Run("file-suggestions", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_file_suggestions.mjs"))
		cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
		out, err := cmd.CombinedOutput()
		rejectOfficialSDKChildRace(t, out)
		if err != nil {
			t.Fatalf("official SDK file suggestions: %v\n%s", err, out)
		}
		t.Logf("%s", out)
	})
	for _, mode := range []string{"crossing", "exact", "clear"} {
		t.Run("query-budget-"+mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_budget.mjs"), mode)
			cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
			out, err := cmd.CombinedOutput()
			rejectOfficialSDKChildRace(t, out)
			if err != nil {
				t.Fatalf("official SDK query budget %s: %v\n%s", mode, err, out)
			}
			t.Logf("%s", out)
		})
	}
	for _, mode := range []string{"session-title", "usage-persistence"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_title.mjs"), mode)
			cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
			out, err := cmd.CombinedOutput()
			rejectOfficialSDKChildRace(t, out)
			if err != nil {
				t.Fatalf("official SDK %s: %v\n%s", mode, err, out)
			}
			t.Logf("%s", out)
		})
	}
	t.Run("hooks-listing", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_hooks_listing.mjs"))
		cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
		out, err := cmd.CombinedOutput()
		rejectOfficialSDKChildRace(t, out)
		if err != nil {
			t.Fatalf("official SDK hooks listing: %v\n%s", err, out)
		}
		t.Logf("%s", out)
	})
	for _, feature := range []string{"permissions", "hooks"} {
		t.Run("flag-"+feature+"-live", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_flag_"+feature+".mjs"))
			cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
			out, err := cmd.CombinedOutput()
			rejectOfficialSDKChildRace(t, out)
			if err != nil {
				t.Fatalf("official SDK live flag %s: %v\n%s", feature, err, out)
			}
			t.Logf("%s", out)
		})
	}
	for _, mode := range []string{"files", "bash-files"} {
		name := "file-permissions"
		if mode == "bash-files" {
			name = "bash-file-permissions"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_flag_permissions.mjs"), mode)
			cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
			out, err := cmd.CombinedOutput()
			rejectOfficialSDKChildRace(t, out)
			if err != nil {
				t.Fatalf("official SDK %s permissions: %v\n%s", mode, err, out)
			}
			t.Logf("%s", out)
		})
	}
	for _, mode := range []string{"permission-grants", "file-permission-grants"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_permission_grants.mjs"), mode)
			cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
			out, err := cmd.CombinedOutput()
			rejectOfficialSDKChildRace(t, out)
			if err != nil {
				t.Fatalf("official SDK permission grants: %v\n%s", err, out)
			}
			t.Logf("%s", out)
		})
	}
	t.Run("directory-permission-grants", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_directory_grants.mjs"))
		cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
		out, err := cmd.CombinedOutput()
		rejectOfficialSDKChildRace(t, out)
		if err != nil {
			t.Fatalf("official SDK directory grants: %v\n%s", err, out)
		}
		t.Logf("%s", out)
	})
	for _, mode := range []string{"flag-settings-object", "flag-settings-inline", "flag-settings-file", "flag-settings-report",
		"flag-settings-initialize", "flag-settings-initialize-both", "flag-settings-initialize-denies", "flag-settings-initialize-invalid",
		"update-settings-persistence", "output-styles-reload"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_flag_settings.mjs"), mode)
			cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
			out, err := cmd.CombinedOutput()
			rejectOfficialSDKChildRace(t, out)
			if err != nil {
				t.Fatalf("official SDK %s: %v\n%s", mode, err, out)
			}
			t.Logf("%s", out)
		})
	}
	for _, mode := range []string{"set-model", "context-usage", "session-usage", "thinking-budget", "thinking-disabled", "thinking-adaptive", "thinking-deepseek"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_model.mjs"), mode)
			cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
			out, err := cmd.CombinedOutput()
			rejectOfficialSDKChildRace(t, out)
			if err != nil {
				t.Fatalf("official SDK %s: %v\n%s", mode, err, out)
			}
			t.Logf("%s", out)
		})
	}
	for _, mode := range []string{"single", "multiple", "error", "interrupt", "interrupt-queued", "interrupt-cancel-queued", "tools", "tools-partial", "tools-no-id", "permission-allow", "permission-deny", "permission-changed", "permission-cancel", "permission-hard-deny", "permission-dont-ask", "permission-deny-interrupt"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk.mjs"), mode)
			cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
			out, err := cmd.CombinedOutput()
			rejectOfficialSDKChildRace(t, out)
			if err != nil {
				t.Fatalf("official SDK %s: %v\n%s", mode, err, out)
			}
			t.Logf("%s", out)
		})
	}
	for _, mode := range []string{"allow", "deny", "updated", "error-block", "error-continue", "invalid-block", "cancel", "hard-deny", "tool-failure", "unsupported", "disabled"} {
		t.Run("hooks-"+mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_hooks.mjs"), mode)
			cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
			out, err := cmd.CombinedOutput()
			rejectOfficialSDKChildRace(t, out)
			if err != nil {
				t.Fatalf("official SDK hooks %s: %v\n%s", mode, err, out)
			}
			t.Logf("%s", out)
		})
	}
	for _, mode := range []string{"allow", "hyphen", "namespace", "error", "deny", "capability-deny", "ask-allow", "ask-deny", "cancel", "timeout", "unsupported-setting", "bare", "policy-ask", "policy-ask-deny", "policy-ask-bypass", "policy-ask-dont-ask", "policy-deny", "policy-deny-bypass", "policy-unknown", "policy-allow-native-ask", "policy-updated", "status"} {
		t.Run("mcp-"+mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_mcp.mjs"), mode)
			cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
			out, err := cmd.CombinedOutput()
			rejectOfficialSDKChildRace(t, out)
			if err != nil {
				t.Fatalf("official SDK MCP %s: %v\n%s", mode, err, out)
			}
			t.Logf("%s", out)
		})
	}
	for _, mode := range []string{"add", "remove", "clear", "retain", "deny", "ask", "pending-deny", "reconnect", "disable", "reenable", "pending-reconnect", "disable-running", "external-argv", "external-http", "external-sse", "external-set-http", "external-set-stdio", "external-set-sse", "external-set-configured", "configured-control"} {
		t.Run("mcp-set-"+mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_mcp_set.mjs"), mode)
			cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
			out, err := cmd.CombinedOutput()
			rejectOfficialSDKChildRace(t, out)
			if err != nil {
				t.Fatalf("official SDK MCP set %s: %v\n%s", mode, err, out)
			}
			t.Logf("%s", out)
		})
	}
	for _, mode := range []string{"default", "acceptEdits", "dontAsk", "plan", "pending", "bypassPermissions"} {
		t.Run("permission-mode-"+mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_permission_mode.mjs"), mode)
			cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
			out, err := cmd.CombinedOutput()
			rejectOfficialSDKChildRace(t, out)
			if err != nil {
				t.Fatalf("official SDK permission mode %s: %v\n%s", mode, err, out)
			}
			t.Logf("%s", out)
		})
	}
	for _, name := range []string{"permission-mode-callback", "permission-mode-plan-review", "permission-mode-plan-shell", "permission-mode-plan-git", "permission-mode-plan-git-worktree", "permission-mode-plan-notebook"} {
		t.Run(name, func(t *testing.T) {
			if name != "permission-mode-callback" && name != "permission-mode-plan-review" && runtime.GOOS == "windows" {
				t.Skip("uses standard Unix Bash readers")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			defer cancel()
			mode := "acceptEdits"
			switch name {
			case "permission-mode-plan-review":
				mode = "plan"
			case "permission-mode-plan-shell":
				mode = "plan-shell"
			case "permission-mode-plan-git":
				mode = "plan-git"
			case "permission-mode-plan-git-worktree":
				mode = "plan-git-worktree"
			case "permission-mode-plan-notebook":
				mode = "plan-notebook"
			}
			cmd := exec.CommandContext(ctx, node, filepath.Join("testdata", "reference_agent_sdk_permission_mode_callback.mjs"), mode)
			cmd.Env = append(os.Environ(), "GOKIN_AGENT_SDK_REFERENCE="+root, "GOKIN_REFERENCE_BINARY="+binary)
			out, err := cmd.CombinedOutput()
			rejectOfficialSDKChildRace(t, out)
			if err != nil {
				t.Fatalf("official SDK callback mode: %v\n%s", err, out)
			}
			t.Logf("%s", out)
		})
	}
}
