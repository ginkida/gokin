//go:build unix

package plugins

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"gokin/internal/claudesources"
)

func TestPluginStartupAndEnablementMergeWorktreeLocalSettings(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	nested := filepath.Join(repo, "child")
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "init", "-q")
	writeTestJSON(t, filepath.Join(nested, ".claude", "settings.local.json"), map[string]any{
		"enabledPlugins": map[string]any{"fixture@market": true, "legacy@market": true},
		"env":            map[string]string{"DISABLE_UPDATES": "1", "DISABLE_AUTOUPDATER": "1"},
	})
	writeTestJSON(t, filepath.Join(repo, ".claude", "settings.local.json"), map[string]any{
		"enabledPlugins": map[string]any{"fixture@market": false},
		"env":            map[string]string{"DISABLE_UPDATES": "0"},
	})
	opts := Options{UserDir: filepath.Join(root, "user"), WorkDir: nested, ManagedDir: filepath.Join(root, "managed"), Trusted: true}
	manager, err := NewManager(opts)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := manager.startupPlan(t.Context())
	if err != nil || plan.Plugins["fixture@market"].Enabled || !plan.Plugins["legacy@market"].Enabled ||
		plan.Env["DISABLE_UPDATES"] != "0" || plan.Env["DISABLE_AUTOUPDATER"] != "1" {
		t.Fatalf("unexpected startup plan %+v, %v", plan, err)
	}
	flags := map[string]bool{}
	if err := manager.mergeScopedPluginEnable(flags, "local"); err != nil || flags["fixture@market"] || !flags["legacy@market"] {
		t.Fatalf("unexpected enablement %v, %v", flags, err)
	}
	opts.SettingSources, err = claudesources.Parse("project")
	if err != nil {
		t.Fatal(err)
	}
	manager, err = NewManager(opts)
	if err != nil {
		t.Fatal(err)
	}
	plan, err = manager.startupPlan(t.Context())
	if err != nil || len(plan.Plugins) != 0 || len(plan.Env) != 0 {
		t.Fatalf("local scope exclusion failed: %+v, %v", plan, err)
	}
}

func TestLocalPluginChangesUseMainCheckoutAndKeepLegacyFields(t *testing.T) {
	fixtureManager, market, _ := fixture(t)
	repo := fixtureManager.opts.WorkDir
	linked := filepath.Join(t.TempDir(), "linked")
	nested := filepath.Join(repo, "nested")
	gitTest(t, repo, "init", "-q")
	gitTest(t, repo, "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "--no-gpg-sign", "-qm", "fixture")
	gitTest(t, repo, "-c", "core.hooksPath=/dev/null", "worktree", "add", "-qb", "fixture-linked", linked)
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	opts := fixtureManager.opts
	opts.WorkDir = nested
	manager, err := NewManager(opts)
	if err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(manager.opts.WorkDir, ".claude", "settings.local.json")
	main := filepath.Join(repo, ".claude", "settings.local.json")
	writeTestJSON(t, legacy, map[string]any{"unrelated": "keep", "enabledPlugins": map[string]bool{"alpha@acme": true}})
	before, err := os.ReadFile(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.AddMarketplace(t.Context(), market, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Install(t.Context(), "alpha", InstallOptions{Scope: "local"}); err != nil {
		t.Fatal(err)
	}
	checkMain := func(want bool) {
		t.Helper()
		doc, err := readObject(main)
		if err != nil {
			t.Fatal(err)
		}
		flags, err := enabledEntries(doc)
		if value, exists := flags["alpha@acme"]; err != nil || !exists || value != want {
			t.Fatalf("main enablement = %v (%v), want alpha=%t", flags, err, want)
		}
	}
	checkMain(true)
	opts.WorkDir = linked
	worktree, err := NewManager(opts)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := worktree.List()
	if err != nil || len(rows) != 1 || !rows[0].Enabled || rows[0].ProjectPath != repo {
		t.Fatalf("linked checkout could not see the local installation: %+v %v", rows, err)
	}
	if selected := runtimePlugins(t, worktree); len(selected) != 1 {
		t.Fatalf("linked runtime selected %d plugins, want one", len(selected))
	}
	if _, err := worktree.SetEnabled(t.Context(), "alpha", "local", false); err != nil {
		t.Fatal(err)
	}
	checkMain(false)
	if after, err := os.ReadFile(legacy); err != nil || !bytes.Equal(after, before) {
		t.Fatalf("legacy settings changed during installation or enablement: %v", err)
	}
	if _, err := manager.Uninstall(t.Context(), "alpha", RemoveOptions{Scope: "local", KeepData: true}); err != nil {
		t.Fatal(err)
	}
	doc, err := readObject(legacy)
	if err != nil || string(doc["unrelated"]) != `"keep"` {
		t.Fatalf("unrelated legacy setting changed: %v %v", doc, err)
	}
	flags, err := enabledEntries(doc)
	if _, stillDeclared := flags["alpha@acme"]; err != nil || stillDeclared {
		t.Fatalf("removed plugin remains in legacy settings: %v %v", flags, err)
	}
}

func TestSDKPreferenceWritesMainCheckoutAndRejectsSymlink(t *testing.T) {
	manager, _, _ := fixture(t)
	repo := manager.opts.WorkDir
	gitTest(t, repo, "init", "-q")
	gitTest(t, repo, "-c", "core.hooksPath=/dev/null", "commit", "--allow-empty", "--no-gpg-sign", "-qm", "fixture")
	linked := filepath.Join(t.TempDir(), "linked")
	gitTest(t, repo, "-c", "core.hooksPath=/dev/null", "worktree", "add", "-qb", "fixture-linked", linked)
	opts := manager.opts
	opts.WorkDir = linked
	opts.UserDir = filepath.Join(t.TempDir(), "user")
	worktree, err := NewManager(opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := worktree.UpdateSDKPreference(t.Context(), "local", "", "Concise"); err != nil {
		t.Fatal(err)
	}
	if got := claudesources.ReadLocalOutputStyle(linked); got != "Concise" {
		t.Fatalf("linked worktree output style = %q", got)
	}
	main := filepath.Join(repo, ".claude", "settings.local.json")
	if document, err := readObject(main); err != nil || string(document["outputStyle"]) != `"Concise"` {
		t.Fatalf("main checkout settings = %s (%v)", document, err)
	}
	if _, err := os.Lstat(filepath.Join(linked, ".claude")); !os.IsNotExist(err) {
		t.Fatalf("linked worktree gained its own settings directory: %v", err)
	}

	userSettings := filepath.Join(worktree.opts.UserDir, "settings.json")
	if err := os.Symlink(main, userSettings); err != nil {
		t.Fatal(err)
	}
	if err := worktree.UpdateSDKPreference(t.Context(), "user", "fixture-model", "low"); err == nil {
		t.Fatal("updating settings followed a symlink")
	}
	if document, err := readObject(main); err != nil || len(document) != 1 || string(document["outputStyle"]) != `"Concise"` {
		t.Fatalf("symlink target changed: %s (%v)", document, err)
	}
	if err := worktree.AppendSDKLocalPermission(t.Context(), "Bash(git status)", func() bool { return false }); err == nil {
		t.Fatal("revoked approval was accepted")
	}
	if document, err := readObject(main); err != nil || len(document) != 1 || string(document["outputStyle"]) != `"Concise"` {
		t.Fatalf("revoked approval changed main settings: %s (%v)", document, err)
	}
	if err := worktree.AppendSDKLocalPermission(t.Context(), "Bash(git status)", func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	if document, err := readObject(main); err != nil || len(document) != 2 ||
		string(document["outputStyle"]) != `"Concise"` || !bytes.Contains(document["permissions"], []byte(`"Bash(git status)"`)) {
		t.Fatalf("main checkout grant or previous setting missing: %s (%v)", document, err)
	}
	rules := []string{"Bash(git status)"}
	if err := worktree.RemoveSDKLocalPermissions(t.Context(), rules, func() bool { return false }); err == nil {
		t.Fatal("stale removal was accepted")
	}
	if document, err := readObject(main); err != nil || !bytes.Contains(document["permissions"], []byte(`"Bash(git status)"`)) {
		t.Fatalf("stale removal changed the grant: %s (%v)", document, err)
	}
	if err := worktree.RemoveSDKLocalPermissions(t.Context(), rules, func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	if document, err := readObject(main); err != nil || string(document["outputStyle"]) != `"Concise"` ||
		bytes.Contains(document["permissions"], []byte(`"Bash(git status)"`)) {
		t.Fatalf("main checkout rule removal changed unrelated settings or left the rule: %s (%v)", document, err)
	}
}
