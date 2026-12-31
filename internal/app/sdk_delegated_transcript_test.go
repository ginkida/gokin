package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"google.golang.org/genai"

	"gokin/internal/client"
)

func TestSDKDelegatedTranscriptOrdersEventsAcrossTurns(t *testing.T) {
	var store []json.RawMessage
	save := func(frames []json.RawMessage) error {
		store = append(store, frames...)
		return nil
	}
	var transcript sdkDelegatedTranscript
	var out bytes.Buffer
	lineage := conversationLineage{sessionID: "active", epoch: 1}
	first := newSDKJSONPresenter(&out, lineage.sessionID, false, false)
	second := newSDKJSONPresenter(&out, lineage.sessionID, false, false)
	for _, presenter := range []*sdkJSONPresenter{first, second} {
		presenter.delegated, presenter.lineage = &transcript, lineage
		presenter.forwardSubagentText = true
	}
	observe := func(presenter *sdkJSONPresenter, agentID, content string) {
		presenter.Observe(client.MessageEvent{Kind: "content", AgentID: agentID, ParentToolUseID: "task",
			Content: genai.NewContentFromText(content, genai.RoleModel)})
	}
	transcript.begin(lineage, save)
	observe(first, "older", "first turn")
	if err := transcript.finish(true); err != nil {
		t.Fatal(err)
	}
	observe(first, "older", "between turns")
	if len(store) != 2 {
		t.Fatalf("between-turn frame was not saved immediately: %d frames", len(store))
	}
	transcript.begin(lineage, save)
	observe(second, "newer", "second turn")
	observe(first, "older", "late during second turn")
	if err := transcript.finish(true); err != nil {
		t.Fatal(err)
	}
	lineage.epoch++
	transcript.begin(lineage, save)
	observe(first, "older", "stale lineage")
	if err := transcript.finish(true); err != nil {
		t.Fatal(err)
	}
	if len(store) != 4 {
		t.Fatalf("saved %d frames, want 4", len(store))
	}
	decode := json.NewDecoder(&out)
	var savedIDs, liveIDs []string
	for _, record := range store {
		var row struct{ UUID string }
		if err := json.Unmarshal(record, &row); err != nil {
			t.Fatal(err)
		}
		savedIDs = append(savedIDs, row.UUID)
	}
	for decode.More() {
		var row struct{ UUID string }
		if err := decode.Decode(&row); err != nil {
			t.Fatal(err)
		}
		liveIDs = append(liveIDs, row.UUID)
	}
	if !reflect.DeepEqual(liveIDs, savedIDs) {
		t.Fatalf("live UUIDs %v, saved UUIDs %v", liveIDs, savedIDs)
	}
}

func TestSDKDelegatedTranscriptReportsLatePersistenceFailure(t *testing.T) {
	var transcript sdkDelegatedTranscript
	lineage := conversationLineage{sessionID: "active", epoch: 1}
	saveErr := errors.New("fixture journal error")
	transcript.begin(lineage, func([]json.RawMessage) error { return saveErr })
	if err := transcript.finish(true); err != nil {
		t.Fatal(err)
	}
	emitted := false
	transcript.record(lineage, func() (json.RawMessage, error) { return json.RawMessage("{}"), nil }, func() { emitted = true })
	if !emitted {
		t.Fatal("lost emitted frame")
	}
	if err := transcript.finish(false); !errors.Is(err, saveErr) {
		t.Fatalf("close returned %v, want %v", err, saveErr)
	}
}
