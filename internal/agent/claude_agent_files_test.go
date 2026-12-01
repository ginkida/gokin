package agent

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gokin/internal/tools"
)

func TestClaudeAgentTypeSelectors(t *testing.T) {
	definitions, err := DecodeClaudeSessionAgents([]byte(`{
		"main": {"description":"Main","prompt":"main","tools":["Agent(reviewer, Explore)","Task(Plan, local:ops:worker)", "Read"]},
		"all": {"description":"All","prompt":"all","tools":["Agent(reviewer)","Task"]},
		"deny": {"description":"Deny","prompt":"deny","disallowedTools":["Task(reviewer)"]}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	registry := NewAgentTypeRegistry()
	registry.SetClaudeSessionAgents(definitions, false)
	main, _ := registry.MainSessionDefinition("main")
	if !slices.Equal(main.AllowedTools, []string{"task", "read"}) ||
		!slices.Equal(main.AllowedAgentTypes, []string{"explore", "local:ops:worker", "plan", "reviewer"}) {
		t.Fatalf("unexpected main profile: %+v", main)
	}
	all, _ := registry.MainSessionDefinition("all")
	if all.AllowedAgentTypes != nil {
		t.Fatalf("bare Task did not open the catalog: %+v", all)
	}
	deny, _ := registry.MainSessionDefinition("deny")
	if !slices.Equal(deny.DisallowedTools, []string{"task"}) || deny.AllowedAgentTypes != nil {
		t.Fatalf("scoped deny did not remove the whole tool: %+v", deny)
	}
	for _, rule := range []string{"Agent()", "Agent(reviewer,)", "Agent(ns::reviewer)", "Agent(*)"} {
		raw := []byte(`{"main":{"description":"Main","prompt":"main","tools":["` + rule + `"]}}`)
		if _, err := DecodeClaudeSessionAgents(raw); err == nil {
			t.Fatalf("accepted invalid agent type selector %q", rule)
		}
	}
}

func TestWorktreeAgentCatalogSwitchesAtDirectoryBoundary(t *testing.T) {
	repo := initGitRepo(t, map[string]string{"module/tracked.txt": "base\n"})
	checkout := filepath.Join(t.TempDir(), "linked")
	runGit(t, repo, "worktree", "add", "--detach", checkout)
	writeAgentFile(t, filepath.Join(repo, ".claude", "agents"), "parent.md",
		"---\nname: parent-agent\ndescription: Parent definition\n---\nParent instructions")
	writeAgentFile(t, filepath.Join(checkout, "module", ".claude", "agents"), "nested.md",
		"---\nname: nested-agent\ndescription: Nested definition\n---\nNested instructions")
	registry := NewAgentTypeRegistry()
	registry.ConfigureClaudeAgentFiles(filepath.Join(checkout, "module"), "", "", nil)
	if !registry.Exists("parent-agent") || !registry.Exists("nested-agent") {
		t.Fatal("registered checkout did not retain its nested definition and inherit the parent root")
	}
	local := filepath.Join(checkout, ".claude", "agents")
	if err := os.MkdirAll(local, 0700); err != nil {
		t.Fatal(err)
	}
	registry.claudeFiles.nextScan = time.Time{}
	if registry.Exists("parent-agent") || !registry.Exists("nested-agent") {
		t.Fatal("an empty worktree root should shadow only the parent root")
	}
	if err := os.Remove(local); err != nil {
		t.Fatal(err)
	}
	registry.claudeFiles.nextScan = time.Time{}
	if !registry.Exists("parent-agent") {
		t.Fatal("removing the local directory should restore parent definitions")
	}
	if err := os.WriteFile(filepath.Join(checkout, ".git"), []byte("gitdir: "+filepath.Join(repo, ".git")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	registry.claudeFiles.nextScan = time.Time{}
	if registry.Exists("parent-agent") {
		t.Fatal("a one-way Git pointer selected parent definitions")
	}
}

func TestClaudeAgentFilesManagedPolicy(t *testing.T) {
	root := t.TempDir()
	work := filepath.Join(root, "work")
	user := filepath.Join(root, "user")
	additional := filepath.Join(root, "additional")
	managed := filepath.Join(root, "managed")
	for _, entry := range []struct{ dir, name string }{
		{filepath.Join(work, ".claude", "agents"), "project-only"},
		{filepath.Join(user, "agents"), "user-only"},
		{filepath.Join(additional, ".claude", "agents"), "extra-only"},
		{filepath.Join(managed, ".claude", "agents"), "managed-only"},
	} {
		writeAgentFile(t, entry.dir, "definition.md", "---\nname: "+entry.name+"\ndescription: Review files\ntools: Read\n---\nReview the request.")
	}
	writeAgentFile(t, filepath.Join(user, "agents"), "duplicate.md",
		"---\nname: managed-only\ndescription: Shadowed definition\n---\nUser body")
	writeAgentFile(t, user, "settings.json", `{"strictPluginOnlyCustomization": false}`)
	for _, tt := range []struct {
		name, policy, override string
		locked                 bool
	}{
		{name: "other surface", policy: `{"strictPluginOnlyCustomization":["hooks","future"]}`},
		{name: "agent lock", policy: `{"strictPluginOnlyCustomization":["agents"]}`, locked: true},
		{name: "all locks", policy: `{"strictPluginOnlyCustomization":true}`, locked: true},
		{name: "invalid field", policy: `{"strictPluginOnlyCustomization":{}}`, locked: true},
		{name: "later managed file", policy: `{"strictPluginOnlyCustomization":true}`, override: `{"strictPluginOnlyCustomization":false}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			writeAgentFile(t, managed, "managed-settings.json", tt.policy)
			if tt.override != "" {
				writeAgentFile(t, filepath.Join(managed, "managed-settings.d"), "override.json", tt.override)
			}
			registry := NewAgentTypeRegistry()
			registry.ConfigureClaudeAgentFiles(work, user, managed, []string{additional})
			if warnings := registry.claudeFiles.warnings; len(warnings) != 0 {
				t.Fatalf("warnings: %v", warnings)
			}
			definition, ok := registry.GetDynamic("managed-only")
			if !ok || definition.Source != "claude:managed" || definition.SystemPrompt != "Review the request." {
				t.Fatalf("managed agent: %+v", definition)
			}
			for _, name := range []string{"project-only", "user-only", "extra-only"} {
				if registry.Exists(name) == tt.locked {
					t.Fatalf("agent %q visibility with managed lock %t", name, tt.locked)
				}
			}
		})
	}
}

func TestClaudeAgentEmptyToolCeiling(t *testing.T) {
	for _, fields := range []string{"tools: []", "tools: Read\ndisallowedTools: [Read]"} {
		t.Run(fields, func(t *testing.T) {
			definition, err := parseClaudeAgent([]byte("---\nname: text-only\ndescription: Answer without tools\n"+
				fields+"\n---\nTEXT_ONLY_SYSTEM_PROMPT"), "", "", nil)
			if err != nil {
				t.Fatal(err)
			}
			work := t.TempDir()
			base := tools.NewRegistry()
			base.MustRegister(tools.NewReadTool(work))
			base.MustRegister(tools.NewWriteTool(work))
			child := NewAgentWithDynamicType(definition, nil, base, work, 3, "", nil, nil)
			child.SetProjectContext("PROJECT_CONTEXT")
			if child.definitionError != nil || len(child.registry.List()) != 0 || len(child.baseRegistry.List()) != 0 {
				t.Fatalf("unexpected tools or definition error: %v %v", child.registry.Names(), child.definitionError)
			}
			if !strings.Contains(child.projectContext, "TEXT_ONLY_SYSTEM_PROMPT") || !strings.Contains(child.projectContext, "PROJECT_CONTEXT") {
				t.Fatal("agent definition system prompt did not survive project context")
			}
		})
	}
}

func TestClaudeAgentFilesRefreshReplacesCatalog(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "repo")
	work := filepath.Join(project, "module")
	user := filepath.Join(root, "user")
	additional := filepath.Join(root, "extra")
	managed := filepath.Join(root, "managed")
	writeAgentFile(t, project, ".git", "gitdir: fixture")
	projectAgents := filepath.Join(work, ".claude", "agents")
	additionalAgents := filepath.Join(additional, ".claude", "agents")
	writeDefinition := func(dir, file, name, body string) {
		writeAgentFile(t, dir, file, "---\nname: "+name+"\ndescription: Review files\ntools: Read\n---\n"+body)
	}
	writeDefinition(projectAgents, "first.md", "reviewer", "project initial")
	writeDefinition(filepath.Join(user, "agents"), "first.md", "reviewer", "user backup")
	writeDefinition(additionalAgents, "extra.md", "extra-reviewer", "additional at launch")
	writeDefinition(filepath.Join(managed, ".claude", "agents"), "managed.md", "managed-reviewer", "managed at launch")
	registry := NewAgentTypeRegistry()
	registry.ConfigureClaudeAgentFiles(work, user, managed, []string{additional})
	refresh := func() uint64 {
		registry.claudeFilesMu.Lock()
		registry.claudeFiles.nextScan = time.Time{}
		registry.claudeFilesMu.Unlock()
		return registry.AgentTypeRevision()
	}
	check := func(name, prompt string) {
		t.Helper()
		if value := registry.GetPromptForType(name); value != prompt {
			t.Fatalf("prompt for %q = %q, want %q", name, value, prompt)
		}
	}
	initial := registry.AgentTypeRevision()
	if current := refresh(); initial != current {
		t.Fatalf("unchanged snapshot incremented revision from %d to %d", initial, current)
	}
	check("reviewer", "project initial")
	retained, _ := registry.GetDynamic("reviewer")
	writeDefinition(projectAgents, "first.md", "reviewer", "project edited")
	writeDefinition(additionalAgents, "extra.md", "extra-reviewer", "modified after launch")
	if current := refresh(); initial == current {
		t.Fatal("changed definition did not invalidate the schema revision")
	}
	check("reviewer", "project edited")
	check("extra-reviewer", "additional at launch")
	if retained.SystemPrompt != "project initial" {
		t.Fatal("refresh mutated a previously returned definition")
	}
	if err := os.Remove(filepath.Join(projectAgents, "first.md")); err != nil {
		t.Fatal(err)
	}
	refresh()
	check("reviewer", "user backup")
	writeAgentFile(t, managed, "managed-settings.json", `{"strictPluginOnlyCustomization":["agents"]}`)
	refresh()
	if registry.Exists("reviewer") || registry.Exists("extra-reviewer") {
		t.Fatal("ordinary imports remained visible after a managed lock")
	}
	check("managed-reviewer", "managed at launch")
	writeAgentFile(t, managed, "managed-settings.json", "{broken-json")
	refresh()
	if registry.Exists("managed-reviewer") {
		t.Fatal("managed imports survived a configuration read failure")
	}
	writeAgentFile(t, managed, "managed-settings.json", "{}")
	refresh()
	check("reviewer", "user backup")
	check("extra-reviewer", "additional at launch")
	if err := registry.UnregisterDynamic("reviewer"); err != nil {
		t.Fatal(err)
	}
	writeDefinition(projectAgents, "first.md", "reviewer", "reintroduced from disk")
	refresh()
	if registry.Exists("reviewer") {
		t.Fatal("refresh restored a session-unregistered name")
	}
}

func TestClaudeAgentDefinitionMissingAtDispatchCannotRun(t *testing.T) {
	work := t.TempDir()
	base := tools.NewRegistry()
	base.MustRegister(tools.NewWriteTool(work))
	registry := NewAgentTypeRegistry()
	runner := NewRunner(t.Context(), nil, base, work)
	runner.SetTypeRegistry(registry)
	child := runner.newConfiguredAgent(t.Context(), runner.snapshotAgentDeps(), "removed-reviewer", 1, "", nil)
	if child.definitionError == nil || len(child.registry.List()) != 0 {
		t.Fatalf("missing definition yielded tools %v or no error", child.registry.Names())
	}
	result, err := child.Run(t.Context(), "Do not run")
	if err == nil || result.Status != AgentStatusFailed {
		t.Fatalf("missing definition resumed: result=%+v err=%v", result, err)
	}
}

func TestClaudeSessionAgentsPrecedenceAndManagedSideloadPolicy(t *testing.T) {
	root := t.TempDir()
	work := filepath.Join(root, "work")
	managed := filepath.Join(root, "managed")
	writeAgentFile(t, filepath.Join(work, ".claude", "agents"), "local.md",
		"---\nname: reviewer\ndescription: File reviewer\n---\nLOCAL_FILE_PROMPT")
	writeAgentFile(t, filepath.Join(managed, ".claude", "agents"), "locked.md",
		"---\nname: locked\ndescription: Managed reviewer\n---\nMANAGED_PROMPT")
	registry := NewAgentTypeRegistry()
	registry.ConfigureClaudeAgentFiles(work, "", managed, nil)
	cli, err := DecodeClaudeSessionAgents([]byte(`{
		"reviewer": {"description":"CLI reviewer","prompt":"CLI_PROMPT"},
		"locked": {"description":"CLI shadowed","prompt":"CLI_SHADOWED"},
		"ephemeral": {"description":"Session only","prompt":""}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	sdk, err := DecodeClaudeSessionAgents([]byte(`{"reviewer":{"description":"SDK reviewer","prompt":"SDK_PROMPT","tools":[]}}`))
	if err != nil {
		t.Fatal(err)
	}
	registry.SetClaudeSessionAgents(cli, false)
	registry.SetClaudeSessionAgents(sdk, true)
	got, ok := registry.GetDynamic("reviewer")
	if !ok || got.Source != "claude:sdk" || got.SystemPrompt != "SDK_PROMPT" || !got.ToolsSpecified {
		t.Fatalf("explicit source did not win: %+v", got)
	}
	if got, _ := registry.GetDynamic("locked"); got.Source != "claude:managed" {
		t.Fatalf("managed source was shadowed: %+v", got)
	}
	writeAgentFile(t, managed, "managed-settings.json", `{"disableSideloadFlags":true}`)
	if err := CheckClaudeAgentSideloads(managed); err == nil || !strings.Contains(err.Error(), "disableSideloadFlags") {
		t.Fatalf("managed policy allowed a sideload: %v", err)
	}
	registry.claudeFilesMu.Lock()
	registry.claudeFiles.nextScan = time.Time{}
	registry.claudeFilesMu.Unlock()
	if got, _ := registry.GetDynamic("reviewer"); got.Source != "claude:project" {
		t.Fatalf("explicit source visible after managed refresh: %+v", got)
	}
	if registry.Exists("ephemeral") {
		t.Fatal("sideload-only name is still visible")
	}
}

func TestDecodeClaudeSessionAgentsInvalidBatchPublishesNothing(t *testing.T) {
	for _, raw := range []string{
		`{"ok":{"description":"Valid","prompt":""},"bad":{"description":"Invalid","prompt":"","permissionMode":"bypassPermissions"}}`,
		`{"ok":{"description":"Valid","prompt":""},"ok":{"description":"Duplicate","prompt":""}}`,
		`{"ok":{"description":"Valid","prompt":"","tools":["Bash(echo fixture)"]}}`,
		`{"bad":{"description":"Missing prompt"}}`,
		`[{"description":"No key","prompt":""}]`,
	} {
		definitions, err := DecodeClaudeSessionAgents([]byte(raw))
		if err == nil || !definitions.Empty() {
			t.Fatalf("invalid input accepted: %s (err=%v)", raw, err)
		}
	}
}
