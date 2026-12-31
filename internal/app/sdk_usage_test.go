package app

import (
	"bytes"
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"gokin/internal/chat"
	"gokin/internal/client"
	"gokin/internal/commands"
	"gokin/internal/testkit"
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

func TestSDKUsageSlashCommandReportsNativeUsageWithoutAddingATurn(t *testing.T) {
	const model = "glm-5.3-flash"
	mock := testkit.NewMockClient()
	mock.SetModel(model)
	mock.EnqueueScript(testkit.ResponseScript{Chunks: []client.ResponseChunk{
		{Text: "Fixture reply."},
		{Done: true, InputTokens: 19, CacheReadInputTokens: 7, CacheCreationInputTokens: 5, OutputTokens: 4},
	}})
	a, _ := newHeadlessPolicyTestApp(t, mock, &appHeadlessScriptedTool{name: "read"})
	a.commandHandler = commands.NewHandler()
	normal, err := a.RunHeadlessWithOptions(t.Context(), "This turn records usage.", HeadlessOptions{
		OutputFormat: HeadlessOutputJSON, Stdout: io.Discard, Stderr: io.Discard, NoSelfReview: true,
	})
	if err != nil || normal.Status != "success" {
		t.Fatalf("native turn = %+v, %v", normal, err)
	}
	before := a.session.SDKUsage()
	row := before.Models[model]
	if row.InputTokens != 19 || row.OutputTokens != 4 || row.CacheReadInputTokens != 7 || row.CacheCreationInputTokens != 5 {
		t.Fatalf("native session usage = %+v", before)
	}
	control, err := a.sdkGetUsage()
	if err != nil {
		t.Fatal(err)
	}
	canonicalSession, err := json.Marshal(control["session"])
	if err != nil {
		t.Fatal(err)
	}
	interactive, err := a.commandHandler.Execute(t.Context(), "usage", nil, a)
	if err != nil {
		t.Fatal(err)
	}
	history, _, _ := a.session.GetHistoryWithIdentity()
	var wire bytes.Buffer
	report, err := a.RunHeadlessWithOptions(t.Context(), "/usage", HeadlessOptions{
		SDKProtocol: true, OutputFormat: HeadlessOutputStreamJSON, Stdout: &wire, Stderr: io.Discard,
	})
	if err != nil || report.Status != "success" || report.Result != interactive || report.Usage.ModelRounds != 0 ||
		!strings.Contains(report.Result, "Cache creation") || !strings.Contains(report.Result, model) {
		t.Fatalf("usage command result = %+v, err = %v, stream = %s", report, err, &wire)
	}
	afterHistory, _, _ := a.session.GetHistoryWithIdentity()
	if len(mock.Calls()) != 1 || !reflect.DeepEqual(before, a.session.SDKUsage()) || len(history) != len(afterHistory) {
		t.Fatal("usage inspection changed conversation history or usage")
	}
	assistants := 0
	decoder := json.NewDecoder(&wire)
	for decoder.More() {
		var frame struct {
			Type   string  `json:"type"`
			Parent *string `json:"parent_tool_use_id"`
			Report struct {
				Session json.RawMessage `json:"session"`
				Limits  json.RawMessage `json:"rate_limits"`
			} `json:"usage_report"`
		}
		if err := decoder.Decode(&frame); err != nil {
			t.Fatal(err)
		}
		if frame.Type == "assistant" {
			assistants++
			if frame.Parent != nil || !bytes.Equal(frame.Report.Session, canonicalSession) || string(frame.Report.Limits) != "null" {
				t.Fatalf("usage frame = %+v, control session = %s", frame, canonicalSession)
			}
		}
	}
	if assistants != 1 {
		t.Fatalf("assistant report count = %d", assistants)
	}
}
