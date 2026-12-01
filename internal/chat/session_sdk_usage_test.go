package chat

import (
	"testing"
	"time"
)

func TestSDKUsageBelongsToSavedConversation(t *testing.T) {
	source := NewSession()
	id := source.GetID()
	source.AddSDKModelUsage(id, "fixture", SDKModelUsage{InputTokens: 13, CostUSD: 0.01}, time.Millisecond)
	source.AddSDKTurnDuration(id, 3)

	snapshot := source.GetState()
	fork, err := PrepareSessionFork(snapshot, "usage-fork", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	restored := NewSession()
	if err := restored.RestoreFromState(fork); err != nil {
		t.Fatal(err)
	}
	restored.AddSDKModelUsage("usage-fork", "fixture", SDKModelUsage{InputTokens: 8, CostUSD: 0.01}, time.Millisecond)
	if got := restored.SDKUsage(); got.Models["fixture"].InputTokens != 21 || got.CostUSD != 0.02 || got.DurationMS != 3 {
		t.Fatalf("fork lost inherited usage: %+v", got)
	}
	if got := source.SDKUsage(); got.Models["fixture"].InputTokens != 13 || got.CostUSD != 0.01 {
		t.Fatalf("fork changed source usage: %+v", got)
	}
	restored.Clear()
	if got := restored.SDKUsage(); !got.empty() {
		t.Fatalf("usage survived clear: %+v", got)
	}
	if err := source.RestoreFromState(&SessionState{ID: id}); err != nil {
		t.Fatal(err)
	}
	if got := source.SDKUsage(); !got.empty() {
		t.Fatalf("legacy session inherited usage: %+v", got)
	}
}
