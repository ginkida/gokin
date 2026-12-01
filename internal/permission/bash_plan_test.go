package permission

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestSDKPlanBashApprovalChecksReadPolicyAndCurrentPaths(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses standard Unix Bash readers")
	}
	work, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"public.txt", "denied.txt", "ask.txt", "skill.txt", ".env"} {
		if err := os.WriteFile(filepath.Join(work, name), []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	listed := filepath.Join(work, "listing")
	if err := os.Mkdir(listed, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(work, "!"), 0700); err != nil {
		t.Fatal(err)
	}
	manager := NewManager(DefaultRules(), true)
	manager.SetSDKMode("plan")
	manager.SetLaunchToolRules(RunToolRules{
		Allow: []string{"bash"}, Ask: []string{"read(./ask.txt)"}, Deny: []string{"read(./denied.txt)", "read(./listing/new.txt)"},
	})
	ctx := ContextWithLocalSDKPlanMode(ContextWithWorkDir(t.Context(), work))
	ctx = WithScopedBashBoundary(ctx, func(path string) bool {
		rel, err := filepath.Rel(work, path)
		return err == nil && filepath.IsLocal(rel)
	})
	for _, test := range []struct {
		command string
		allowed bool
	}{
		{"pwd", true},
		{"cat public.txt | grep -F fixture", true},
		{"ls -a listing", true},
		{"ls -a .", false},
		{"ls -R listing", false},
		{"sed -n '1,2p' public.txt", true},
		{"sed -n '1p' denied.txt", false},
		{"sed -n '1w output.txt' public.txt", false},
		{"sed -n '1p' -f public.txt", false},
		{"find listing -maxdepth 1 -name '*.txt'", true},
		{"find listing -maxdepth 1 -name '*.txt' -delete", false},
		{"find listing -maxdepth 2 -name '*.txt'", false},
		{"find '!' -maxdepth 1 -name '*.txt'", false},
		{"grep -F fixture denied.txt", false},
		{"cat ask.txt", false},
		{"grep -F fixture skill.txt", false},
		{"cat .env", false},
		{"cat public.txt > other.txt", false},
		{"tail -f public.txt", false},
		{"grep -r fixture .", false},
		{"git status", false},
		{"cat public.txt && touch other.txt", false},
	} {
		args := map[string]any{"command": test.command, ExecutionScopeArg: map[string]any{"cwd": work}}
		response, err := manager.CheckWithTemporaryToolRules(ctx, "bash", args, nil, []string{"read(./skill.txt)"})
		if err != nil || response.Allowed != test.allowed {
			t.Errorf("%q: allowed=%t error=%v, want %t", test.command, response.Allowed, err, test.allowed)
		}
	}
	listingArgs := map[string]any{"command": "ls -a listing", ExecutionScopeArg: map[string]any{"cwd": work}}
	listingApproval, err := manager.Check(ctx, "bash", listingArgs)
	if err != nil || !listingApproval.Allowed {
		t.Fatalf("initial directory inspection failed: %+v (%v)", listingApproval, err)
	}
	if err := os.WriteFile(filepath.Join(listed, "new.txt"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if ScopedBashApprovalCurrent(listingApproval.WithScopedBashApproval(ctx)) {
		t.Fatal("directory approval survived addition of a denied entry")
	}
	args := map[string]any{"command": "cat public.txt", ExecutionScopeArg: map[string]any{"cwd": work}}
	response, err := manager.Check(ctx, "bash", args)
	if err != nil || !response.Allowed || !HasScopedBashApproval(response.WithScopedBashApproval(ctx)) {
		t.Fatalf("initial scoped reading failed: %+v (%v)", response, err)
	}
	if err := os.Rename(filepath.Join(work, "public.txt"), filepath.Join(work, "old.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("denied.txt", filepath.Join(work, "public.txt")); err != nil {
		t.Fatal(err)
	}
	if ScopedBashApprovalCurrent(response.WithScopedBashApproval(ctx)) {
		t.Fatal("read approval survived the replacement with a symlink")
	}
}
