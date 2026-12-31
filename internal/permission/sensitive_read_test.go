package permission

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gokin/internal/testkit"
)

func TestSensitiveReadFloor(t *testing.T) {
	work := testkit.ResolvedTempDir(t)
	if err := os.WriteFile(filepath.Join(work, ".env"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := ContextWithWorkDir(context.Background(), work)
	for _, enabled := range []bool{true, false} {
		for _, tc := range []struct {
			name string
			args map[string]any
		}{
			{"read", map[string]any{"file_path": ".env"}},
			{"diff", map[string]any{"file1": "ordinary", "file2": ".env"}},
			{"git_diff", map[string]any{"file": ".env"}},
			{"git_blame", map[string]any{"file": ".env"}},
			{"lsp", map[string]any{"filePath": ".env"}},
			{"go_to_definition", map[string]any{"file": ".env"}},
			{"find_references", map[string]any{"file": ".env"}},
			{"grep", map[string]any{"path": ".env", "pattern": "fixture"}},
		} {
			t.Run(tc.name+map[bool]string{true: "/allow", false: "/bypass"}[enabled], func(t *testing.T) {
				rules := DefaultRules()
				rules.SetPolicy(tc.name, LevelAllow)
				m := NewManager(rules, enabled)
				response, _ := m.Check(ctx, tc.name, tc.args)
				if response.Allowed || !strings.Contains(response.Reason, "--allowed-tools 'Read(./.env)'") {
					t.Fatalf("credential read: %+v", response)
				}
			})
		}
	}
}

func TestSensitiveReadExplicitApproval(t *testing.T) {
	work := testkit.ResolvedTempDir(t)
	ctx := ContextWithWorkDir(context.Background(), work)
	for _, rule := range []string{"", "Read", "Read(./other)", "Read(./.env)"} {
		t.Run(rule, func(t *testing.T) {
			m := NewManager(nil, true)
			if rule != "" {
				rules, err := ParseTemporaryToolGrantList(rule)
				if err != nil {
					t.Fatal(err)
				}
				m.SetRunToolRules(rules, nil)
			}
			calls := 0
			m.SetPromptHandler(func(context.Context, *Request) (Decision, error) { calls++; return DecisionAllowSession, nil })
			for _, offset := range []int{0, 10} {
				r, err := m.Check(ctx, "read", map[string]any{"file_path": ".env", "offset": offset})
				if err != nil || !r.Allowed {
					t.Fatalf("approval: %+v %v", r, err)
				}
			}
			want := 1
			if rule == "Read(./.env)" {
				want = 0
			}
			if calls != want {
				t.Fatalf("prompts=%d want=%d", calls, want)
			}
			r, _ := m.Check(ctx, "read", map[string]any{"file_path": ".env.local"})
			if !r.Allowed || calls != want+1 {
				t.Fatalf("approval leaked to another path: %+v prompts=%d", r, calls)
			}
		})
	}
}

func TestSensitiveReadBoundaries(t *testing.T) {
	work := testkit.ResolvedTempDir(t)
	ctx := ContextWithWorkDir(context.Background(), work)
	if err := os.Mkdir(filepath.Join(work, ".env"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"grep", map[string]any{"path": ".env"}},
		{"read", map[string]any{"file_path": ".env.example"}},
		{"write", map[string]any{"file_path": "credentials.json"}},
		{"edit", map[string]any{"file_path": "credentials.json"}},
	} {
		rules := DefaultRules()
		rules.SetPolicy(tc.name, LevelAllow)
		m := NewManager(rules, true)
		if r, err := m.Check(ctx, tc.name, tc.args); err != nil || !r.Allowed {
			t.Errorf("non-file/non-read unexpectedly gated: %+v %v", r, err)
		}
	}
	if err := os.Symlink(filepath.Join(work, "private.key"), filepath.Join(work, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "private.key"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	m := NewManager(nil, true)
	if r, _ := m.Check(ctx, "read", map[string]any{"file_path": "alias"}); r.Allowed {
		t.Error("symlink alias bypassed sensitive classification")
	}
	rules := DefaultRules()
	rules.SetPolicy("read", LevelDeny)
	m = NewManager(rules, true)
	allows, _ := ParseTemporaryToolGrantList("Read(./private.key)")
	m.SetRunToolRules(allows, nil)
	if r, _ := m.Check(ctx, "read", map[string]any{"file_path": "private.key"}); r.Allowed {
		t.Error("path preapproval overrode config deny")
	}
	m = NewManager(nil, true)
	m.SetDontAsk(true)
	if r, _ := m.Check(ctx, "read", map[string]any{"file_path": "private.key"}); r.Allowed || !strings.Contains(r.Reason, "--allowed-tools") {
		t.Errorf("dontAsk floor: %+v", r)
	}
}

func TestCredentialUploadFloor(t *testing.T) {
	work := testkit.ResolvedTempDir(t)
	for _, name := range []string{".env", "app.txt"} {
		if err := os.WriteFile(filepath.Join(work, name), []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx := ContextWithWorkDir(context.Background(), work)
	upload := func(path, host string) map[string]any {
		return map[string]any{"action": "upload", "host": host, "local_path": path, "remote_path": "/tmp/x"}
	}

	bypass := NewManager(nil, false)
	if r, _ := bypass.Check(ctx, "ssh", upload(".env", "a")); r.Allowed {
		t.Fatal("bypass mode uploaded a credential file without approval")
	}
	if r, _ := bypass.Check(ctx, "ssh", upload("app.txt", "a")); !r.Allowed {
		t.Fatalf("ordinary upload was gated in bypass mode: %+v", r)
	}
	download := upload(".env", "a")
	download["action"] = "download"
	if r, _ := bypass.Check(ctx, "ssh", download); !r.Allowed {
		t.Fatalf("download was gated as an upload: %+v", r)
	}

	// A Read rule releases the file only where the upload is itself permitted.
	allows, err := ParseTemporaryToolGrantList("Read(./.env)")
	if err != nil {
		t.Fatal(err)
	}
	bypass.SetRunToolRules(allows, nil)
	if r, _ := bypass.Check(ctx, "ssh", upload(".env", "a")); !r.Allowed {
		t.Fatalf("explicit Read rule did not release the upload: %+v", r)
	}
	asking := NewManager(nil, true)
	asking.SetRunToolRules(allows, nil)
	if r, _ := asking.Check(ctx, "ssh", upload(".env", "a")); r.Allowed {
		t.Fatal("a Read rule authorized an ssh upload")
	}

	// A session approval covers one destination.
	prompts := 0
	asking = NewManager(nil, true)
	asking.SetPromptHandler(func(context.Context, *Request) (Decision, error) { prompts++; return DecisionAllowSession, nil })
	for _, host := range []string{"a", "a", "b"} {
		if r, _ := asking.Check(ctx, "ssh", upload(".env", host)); !r.Allowed {
			t.Fatalf("approved upload refused: %+v", r)
		}
	}
	if prompts != 2 {
		t.Fatalf("prompts = %d, want one per destination", prompts)
	}
}

func TestCredentialCopyFloor(t *testing.T) {
	work := testkit.ResolvedTempDir(t)
	if err := os.WriteFile(filepath.Join(work, ".env"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(work, "config"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx := ContextWithWorkDir(context.Background(), work)
	calls := map[string]map[string]any{
		"copy":  {"source": ".env", "destination": "notes.txt"},
		"move":  {"source": ".env", "destination": "notes.txt"},
		"batch": {"operation": "rename", "files": []any{".env"}, "rename_from": ".env", "rename_to": "notes.txt"},
	}
	for tool, args := range calls {
		for _, enabled := range []bool{true, false} {
			rules := DefaultRules()
			rules.SetPolicy(tool, LevelAllow)
			m := NewManager(rules, enabled)
			response, _ := m.Check(ctx, tool, args)
			if response.Allowed || !strings.Contains(response.Reason, "--allowed-tools 'Read(./.env)'") {
				t.Errorf("%s enabled=%v: %+v", tool, enabled, response)
			}
			m.SetRunToolRules([]string{"read(./.env)"}, nil)
			if response, _ = m.Check(ctx, tool, args); !response.Allowed {
				t.Errorf("%s enabled=%v: the suggested rule does not help: %+v", tool, enabled, response)
			}
		}
		// The Read rule releases the file, not the tool.
		rules := DefaultRules()
		rules.SetPolicy(tool, LevelAsk)
		m := NewManager(rules, true)
		m.SetRunToolRules([]string{"read(./.env)"}, nil)
		if response, _ := m.Check(ctx, tool, args); response.Allowed {
			t.Errorf("%s ran without its own approval", tool)
		}
	}
	// One approval names one destination.
	m := NewManager(nil, true)
	prompts := 0
	m.SetPromptHandler(func(context.Context, *Request) (Decision, error) { prompts++; return DecisionAllowSession, nil })
	for _, destination := range []string{"a", "a", "b"} {
		if response, err := m.Check(ctx, "copy", map[string]any{"source": ".env", "destination": destination}); err != nil || !response.Allowed {
			t.Fatalf("%+v %v", response, err)
		}
	}
	if prompts != 2 {
		t.Errorf("prompts=%d want 2", prompts)
	}
	rules := DefaultRules()
	rules.SetPolicy("copy", LevelAllow)
	m = NewManager(rules, true)
	for _, source := range []string{"main.go", "config", ".env.example"} {
		if response, _ := m.Check(ctx, "copy", map[string]any{"source": source, "destination": "x"}); !response.Allowed {
			t.Errorf("ordinary copy of %s: %+v", source, response)
		}
	}
}
