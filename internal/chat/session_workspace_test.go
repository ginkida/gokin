package chat

import (
	"path/filepath"
	"testing"
)

func TestSessionBindWorkspaceKeepsHistoryAndRetiresOldRetries(t *testing.T) {
	session := NewSession()
	old, next := t.TempDir(), t.TempDir()
	session.SetWorkDir(old)
	session.AddUserMessage("keep this conversation")
	session.SetToolCheckpoints([]SerializedToolCheckpoint{{CallID: "previous-write"}})
	session.BindWorkspace(old, "old-repository", nil)
	before := session.GetState()
	if len(before.ToolCheckpoints) != 1 {
		t.Fatal("binding startup metadata removed an in-workspace checkpoint")
	}
	binding := &HookWorktreeBinding{LaunchDir: old, LaunchIdentity: "origin", CheckoutIdentity: "checkout"}
	session.BindWorkspace(next, "", binding)
	binding.LaunchDir = "modified by caller"
	after := session.GetState()
	if after.ID != before.ID || after.WorkDir != next || after.HookWorktree == nil || after.HookWorktree.LaunchDir != old ||
		after.WorktreeRepositoryID != "" || len(after.ToolCheckpoints) != 0 ||
		len(after.History) != 1 || after.History[0].Parts[0].Text != "keep this conversation" {
		t.Fatalf("unexpected relocated session: %+v", after)
	}
}

func TestActiveWorktreeStateKeepsTranscriptAnchorAndChecksShellScope(t *testing.T) {
	session := NewSession()
	temp := t.TempDir()
	launch, selected := filepath.Join(temp, "launch"), filepath.Join(temp, "selected")
	nested := filepath.Join(selected, "nested")
	session.SetWorkDir(launch)
	session.SetActiveWorktree(&ActiveWorktree{Path: selected, RepositoryID: "repo", CheckoutID: "checkout"})
	session.UpdateActiveWorktreeShellDirectory(nested)
	session.UpdateActiveWorktreeShellDirectory(filepath.Join(launch, "nested"))
	snapshot := session.GetState()
	if snapshot.WorkDir != launch || snapshot.ActiveWorktree == nil || snapshot.ActiveWorktree.ShellDir != nested {
		t.Fatalf("saved workspace state: dir %q, active %+v", snapshot.WorkDir, snapshot.ActiveWorktree)
	}
	restored := NewSession()
	if err := restored.RestoreFromState(snapshot); err != nil {
		t.Fatal(err)
	}
	snapshot.ActiveWorktree.Path = filepath.Join(temp, "replacement")
	if binding := restored.ActiveWorktree(); binding == nil || binding.Path != selected {
		t.Fatalf("restored selection shares the snapshot: %+v", binding)
	}
	restored.SetToolCheckpoints([]SerializedToolCheckpoint{{CallID: "pending", ToolName: "write"}})
	restored.SetActiveWorktree(restored.ActiveWorktree())
	if len(restored.GetToolCheckpoints()) != 1 {
		t.Fatal("restoring the same checkout dropped its retry lineage")
	}
	restored.SetActiveWorktree(nil)
	if restored.ActiveWorktree() != nil || len(restored.GetToolCheckpoints()) != 0 {
		t.Fatal("leaving the checkout retained selection or retry lineage")
	}
}
