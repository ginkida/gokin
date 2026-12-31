package app

import (
	"slices"
	"testing"

	"gokin/internal/chat"
	"gokin/internal/commands"
)

func TestRecoverySkipsInlineLoginWithoutLosingLiveQueue(t *testing.T) {
	journal, err := NewExecutionJournal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := &App{session: chat.NewSession(), journal: journal, commandHandler: commands.NewHandler()}
	login := "/LOGIN kimi synthetic-opaque-key"
	if a.requestJournalPreview(login) != "/login" || a.requestJournalPreview("/model list") != "/model list" {
		t.Fatal("login preview was not isolated")
	}
	a.enqueuePending(login)
	a.enqueuePending("next question")
	if err := a.saveRecoverySnapshot(); err != nil {
		t.Fatal(err)
	}
	got, err := journal.LoadRecovery()
	if err != nil || got == nil || got.PendingMessage != "next question" ||
		!slices.Equal(got.PendingMessages, []string{"next question"}) {
		t.Fatalf("wrong persisted queue: %+v, err=%v", got, err)
	}
	if !slices.Equal(a.pendingSnapshot(), []string{login, "next question"}) {
		t.Fatal("saving recovery modified the live queue")
	}
}
