package permission

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestAcceptEditsBashRespectsScopeAndPolicy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses standard Unix Bash filesystem utilities")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	work, outside := filepath.Join(root, "work"), filepath.Join(root, "outside")
	for _, dir := range []string{work, outside, filepath.Join(work, "sub"), filepath.Join(work, "sub", "dest"), filepath.Join(work, "sub", "empty"), filepath.Join(work, ".git")} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{"secret.txt", "source.txt"} {
		if err := os.WriteFile(filepath.Join(work, "sub", file), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	manager := NewManager(NewRulesFromConfig("ask", nil), true)
	manager.SetSDKMode("acceptEdits")
	manager.SetLaunchToolRules(RunToolRules{
		Deny: []string{"read(./sub/secret.txt)", "edit(./sub/dest/source.txt)", "edit(./sub/blocked)"},
		Ask:  []string{"edit(./sub/reviewed.txt)"},
	})
	ctx := ContextWithWorkDir(t.Context(), work)
	for _, test := range []struct {
		command string
		allowed bool
	}{
		{`touch "a file.txt"`, true},
		{"cp source.txt destination.txt", true},
		{"mv source.txt destination.txt", true},
		{"cp secret.txt destination.txt", false},
		{"touch secret.txt", false},
		{"touch reviewed.txt", false},
		{"touch $FILE", false},
		{"touch *.txt", false},
		{"touch -a file.txt", false},
		{"touch file.txt > output.txt", false},
		{"touch file.txt && mkdir directory", false},
		{"cp source.txt dest/", false},
		{"mv source.txt dest", false},
		{"mkdir -p blocked/child", false},
		{"mkdir -p new/child", true},
		{"rmdir -- dest", false},
		{"rmdir -- empty", true},
		{"rm -f source.txt", true},
		{"rm -rf dest", false},
		{"touch file.txt --", false},
		{"touch " + filepath.Join(work, ".git", "config"), false},
		{"touch " + filepath.Join(outside, "file.txt"), false},
	} {
		args := map[string]any{"command": test.command, ExecutionScopeArg: map[string]any{"cwd": filepath.Join(work, "sub")}}
		response, err := manager.Preflight(ctx, "bash", args, nil, nil, false)
		if err != nil || response.Allowed != test.allowed {
			t.Errorf("%q: allowed=%t error=%v, want %t", test.command, response.Allowed, err, test.allowed)
		}
	}
	args := map[string]any{"command": "cp sub/source.txt pending", ExecutionScopeArg: map[string]any{"cwd": work}}
	response, err := manager.Check(ctx, "bash", args)
	if err != nil || !response.Allowed {
		t.Fatalf("initial copy approval failed: %v, %v", response, err)
	}
	if err := os.Mkdir(filepath.Join(work, "pending"), 0700); err != nil {
		t.Fatal(err)
	}
	if ScopedBashApprovalCurrent(response.WithScopedBashApproval(ctx)) {
		t.Fatal("automatic copy approval survived the destination becoming a directory")
	}
	args = map[string]any{"command": "touch sub/changed.txt", ExecutionScopeArg: map[string]any{"cwd": work}}
	response, err = manager.Check(ctx, "bash", args)
	if err != nil || !response.Allowed {
		t.Fatalf("initial approval failed: %v, %v", response, err)
	}
	if err := os.Rename(filepath.Join(work, "sub"), filepath.Join(work, "old")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(work, "sub")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if ScopedBashApprovalCurrent(response.WithScopedBashApproval(ctx)) {
		t.Fatal("automatic edit approval survived a symlink replacement")
	}
}
