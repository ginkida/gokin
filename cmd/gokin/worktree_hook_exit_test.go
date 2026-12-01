package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gokin/internal/chat"
	"gokin/internal/config"
	"gokin/internal/hooks"
	"gokin/internal/testkit"
)

func TestForegroundHookWorktreeExit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses Unix command hooks")
	}
	for _, test := range []struct {
		label, name, hook, answer string
		dirty, shared, replace    bool
		prompt, called, removed   bool
	}{
		{label: "empty auto removes", hook: "rmdir ../checkout", called: true, removed: true},
		{label: "named keeps", name: "candidate", hook: "rmdir ../checkout", answer: "\n", prompt: true},
		{label: "dirty removes by choice", hook: "unlink ../checkout/item; rmdir ../checkout", answer: "remove\n", dirty: true, prompt: true, called: true, removed: true},
		{label: "success with path left", hook: ":", called: true},
		{label: "failure with path left", hook: "exit 9", called: true},
		{label: "failure after removal", hook: "rmdir ../checkout; exit 9", called: true, removed: true},
		{label: "checkout in use", hook: "rmdir ../checkout", shared: true},
		{label: "replaced during prompt", name: "candidate", hook: "rmdir ../checkout", answer: "remove\n", replace: true, prompt: true},
	} {
		t.Run(test.label, func(t *testing.T) {
			root := testkit.ResolvedTempDir(t)
			t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "user"))
			t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
			t.Setenv("GOKIN_NO_PLUGINS", "1")
			launch, target := filepath.Join(root, "launch"), filepath.Join(root, "checkout")
			for _, dir := range []string{launch, target} {
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
			}
			if test.dirty {
				if err := os.WriteFile(filepath.Join(target, "item"), []byte("changed\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			binding, err := chat.NewHookWorktreeBinding(launch, target)
			if err != nil {
				t.Fatal(err)
			}
			work, err := openForegroundHookWorktree(t.Context(), target, binding)
			if err != nil {
				t.Fatal(err)
			}
			defer work.release()
			if test.shared {
				reader, err := openForegroundHookWorktree(t.Context(), target, binding)
				if err != nil {
					t.Fatal(err)
				}
				defer reader.release()
			}
			flagData, err := json.Marshal(map[string]any{"WorktreeRemove": []any{map[string]any{"hooks": []any{
				map[string]any{"type": "command", "command": "cat > removal-input; " + test.hook},
			}}}})
			if err != nil {
				t.Fatal(err)
			}
			flags, err := hooks.PrepareClaudeFlagHooks(flagData)
			if err != nil {
				t.Fatal(err)
			}
			manager, err := worktreeHookManager(launch, 0, flags, &config.Config{Hooks: config.HooksConfig{Enabled: true}})
			if err != nil {
				t.Fatal(err)
			}
			var in io.Reader = strings.NewReader(test.answer)
			if test.replace {
				in = worktreeExitReader(func(p []byte) (int, error) {
					if err := os.Rename(target, target+"-original"); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(target, 0700); err != nil {
						t.Fatal(err)
					}
					return copy(p, test.answer), nil
				})
			}
			info := hooks.RuntimeInfo{SessionID: "fixture", TranscriptPath: filepath.Join(root, "transcript.json"), ProjectDir: launch}
			var out bytes.Buffer
			work.finish(hooks.ContextWithRuntimeInfo(t.Context(), info), manager, test.name, info.SessionID, in, &out)
			if strings.Contains(out.String(), "[keep/REMOVE]") != test.prompt || missingHookCheckout(target) != test.removed {
				t.Fatalf("unexpected removal result: %s", out.String())
			}
			payload, err := os.ReadFile(filepath.Join(launch, "removal-input"))
			if !test.called {
				if !os.IsNotExist(err) {
					t.Fatalf("unexpected hook call: %s (%v)", payload, err)
				}
				return
			}
			var input map[string]any
			if err != nil || json.Unmarshal(payload, &input) != nil || input["session_id"] != info.SessionID ||
				input["cwd"] != launch || input["worktree_path"] != target || input["hook_event_name"] != "WorktreeRemove" ||
				input["transcript_path"] != info.TranscriptPath {
				t.Fatalf("unexpected hook input: %s (%v)", payload, err)
			}
		})
	}
}
