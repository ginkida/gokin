package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"testing"

	"gokin/internal/app"
)

type failedSDKWriter struct{}

func (failedSDKWriter) Write([]byte) (int, error) { return 0, errors.New("connection closed") }

func TestClaudeStreamTextResultsAndWriteFailure(t *testing.T) {
	var output bytes.Buffer
	writer := &claudeStreamWriter{out: &output, model: "fixture-model", permission: "default", tools: []string{}}
	control := []byte(`{"type":"control_response","response":{"subtype":"success","request_id":"first","response":{}}}`)
	if _, err := writer.Write(control); err != nil {
		t.Fatal(err)
	}
	progress := []byte(`{"type":"assistant_delta","data":{"text":"unvalidated partial"}}`)
	if n, err := writer.Write(progress); err != nil || n != len(progress) {
		t.Fatal("progress was not consumed")
	}
	success := app.HeadlessResult{Type: "result", Status: "success", Result: "final answer", SessionID: "session", Cost: app.HeadlessCost{EstimatedUSD: 0.25, Tracked: true}, Usage: app.HeadlessUsage{InputTokens: 12, OutputTokens: 4, ModelRounds: 1}}
	failure := app.HeadlessResult{Type: "result", Status: "error", SessionID: "session", Error: &app.HeadlessError{Kind: "execution", Message: "provider denied"}}
	for _, result := range []app.HeadlessResult{success, failure} {
		data, _ := json.Marshal(result)
		if _, err := writer.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	decoder := json.NewDecoder(&output)
	var messages []map[string]any
	for {
		var message map[string]any
		err := decoder.Decode(&message)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		messages = append(messages, message)
	}
	if len(messages) != 5 || messages[0]["type"] != "control_response" || messages[1]["subtype"] != "init" || messages[2]["type"] != "assistant" || messages[3]["is_error"] != false || messages[4]["is_error"] != true {
		t.Fatalf("unexpected envelopes: %#v", messages)
	}
	if messages[4]["subtype"] != "error_during_execution" || messages[4]["errors"].([]any)[0] != "provider denied" {
		t.Fatal("error was lost")
	}
	if messages[3]["total_cost_usd"] != float64(0.25) || messages[4]["total_cost_usd"] != float64(0.25) {
		t.Fatal("cost must be cumulative across results")
	}
	writer = &claudeStreamWriter{out: failedSDKWriter{}}
	data, _ := json.Marshal(success)
	if _, err := writer.Write(data); err == nil {
		t.Fatal("output failure ignored")
	}
}

func TestClaudeStreamForwardsToolProgressUnchanged(t *testing.T) {
	var output bytes.Buffer
	writer := &claudeStreamWriter{out: &output}
	frame := `{"type":"tool_progress","tool_use_id":"toolu_1","tool_name":"Bash","elapsed_time_seconds":30}` + "\n"
	if n, err := writer.Write([]byte(frame)); err != nil || n != len(frame) || output.String() != frame {
		t.Fatalf("wrote %d bytes, %v: %q", n, err, output.String())
	}
}
