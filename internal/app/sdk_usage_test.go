package app

import (
	"testing"
	"time"

	"gokin/internal/chat"
	"gokin/internal/client"
)

func TestSDKSessionUsageIncludesAuxiliaryAndRejectsStaleSession(t *testing.T) {
	a := &App{session: chat.NewSession()}
	first := conversationLineage{sessionID: a.session.GetID()}
	a.observeSDKSessionUsage(first, client.MessageEvent{
		Kind: "end", Provider: "glm", Model: "glm-5.3-flash", Duration: 25 * time.Millisecond,
		Response: &client.Response{InputTokens: 10, OutputTokens: 4, CacheReadInputTokens: 6},
	})
	a.observeSDKSessionUsage(first, client.MessageEvent{
		Kind: "auxiliary_usage", Provider: "glm", Model: "unpriced-gateway-model",
		Response: &client.Response{InputTokens: 3, Text: "partial text"},
	})
	a.session.AddSDKTurnDuration(first.sessionID, 35)
	got := a.session.SDKUsage()
	if got.APITime != 25*time.Millisecond || got.DurationMS != 35 || len(got.Models) != 2 || !got.Incomplete || got.CostUSD <= 0 {
		t.Fatalf("session usage = %+v", got)
	}
	row := got.Models["unpriced-gateway-model"]
	if row.CostBasis != "unknown" || row.CostUSD != 0 || row.InputTokens != 3 || row.OutputTokens != 3 {
		t.Fatalf("unpriced row = %+v", row)
	}

	a.session.SetID("new-session")
	a.observeSDKSessionUsage(first, client.MessageEvent{
		Kind: "end", Provider: "glm", Model: "glm-5.3-flash",
		Response: &client.Response{OutputTokens: 300},
	})
	next := a.session.SDKUsage()
	if len(next.Models) != 0 || next.CostUSD != 0 || next.APITime != 0 || next.Incomplete {
		t.Fatalf("previous session usage leaked: %+v", next)
	}
}
