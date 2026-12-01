package chat

import (
	"strings"
	"testing"
)

func TestSessionTitleRoundTripsAndFollowsConversationOwnership(t *testing.T) {
	s := NewSession()
	s.SetTitle("  Review\n migration  ")
	state := s.GetState()
	if state.Title != "Review migration" || state.Summary != state.Title {
		t.Fatal("title not used in session preview", state)
	}
	restored := NewSession()
	if err := restored.RestoreFromState(state); err != nil || restored.GetTitle() != state.Title {
		t.Fatal("title lost on restore", err)
	}
	if restored.Fork("branch").GetTitle() != state.Title {
		t.Fatal("fork lost title")
	}
	restored.Clear()
	if restored.GetTitle() != "" {
		t.Fatal("clear retained old title")
	}
}

func TestResolveSessionByTitleKeepsWorkspaceAndIDBoundaries(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	work, other := t.TempDir(), t.TempDir()
	active := NewSession()
	active.SetWorkDir(work)
	manager, err := NewSessionManager(active, DefaultSessionManagerConfig())
	if err != nil {
		t.Fatal(err)
	}
	save := func(id, dir, title string) {
		t.Helper()
		s := NewSession()
		s.SetID(id)
		s.SetWorkDir(dir)
		s.SetTitle(title)
		s.AddUserMessage("First prompt is not a title")
		if err := manager.historyManager.SaveFull(s); err != nil {
			t.Fatal(err)
		}
	}

	save("one", work, "Review build")
	save("foreign", other, "Review build")
	state, err := manager.ResolveSession("Review  build")
	if err != nil || state.ID != "one" {
		t.Fatalf("resolve title: state=%v err=%v", state, err)
	}
	save("two", work, "Review build")
	if _, err := manager.ResolveSession("Review build"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("duplicate title: %v", err)
	}
	save("three", work, "foreign")
	if _, err := manager.ResolveSession("foreign"); err == nil {
		t.Fatal("foreign ID fell through to a title")
	} else if kind, _ := SessionLoadErrorKindOf(err); kind != SessionLoadKindForeignProject {
		t.Fatalf("foreign ID returned %v: %v", kind, err)
	}
	save("four", work, "one")
	if state, err := manager.ResolveSession("one"); err != nil || state.ID != "one" {
		t.Fatalf("exact ID did not take precedence: state=%v err=%v", state, err)
	}
	save("untitled", work, "")
	if _, err := manager.ResolveSession("First prompt is not a title"); err == nil {
		t.Fatal("selector matched an automatically generated summary")
	}
}
