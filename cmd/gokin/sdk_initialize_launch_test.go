package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"gokin/internal/app"
)

func TestSDKInitializeBootstrapReplaysBufferedRecords(t *testing.T) {
	const wire = `
{"type":"control_request","request_id":"boot","request":{"subtype":"initialize","settings":{"effortLevel":"medium"},"disallowedTools":["Write"],"title":"session title"}}
{"type":"user","message":{"role":"user","content":"queued prompt"}}
`
	input := strings.NewReader(wire)
	fields, err := parseSDKInitializeFields("settings,disallowedTools")
	if err != nil {
		t.Fatal(err)
	}
	boot, err := readSDKInitializeBootstrap(input, fields)
	if err != nil {
		t.Fatal(err)
	}
	if boot.settings.EffortLevel == nil || *boot.settings.EffortLevel != "high" ||
		strings.Join(boot.disallowedTools, ",") != "Write" {
		t.Fatalf("bootstrap settings = %+v; denies = %v", boot.settings, boot.disallowedTools)
	}
	initialized := false
	runner := &sdkStreamTestRunner{
		control: func(_ context.Context, data json.RawMessage) (map[string]any, error) {
			if !strings.Contains(string(data), `"title":"session title"`) {
				t.Errorf("replayed initialize lost other fields: %s", data)
			}
			initialized = true
			return map[string]any{"custom": "preserved"}, nil
		},
		run: func(_ context.Context, prompt string, _ app.HeadlessOptions) (app.HeadlessResult, error) {
			if !initialized || prompt != "queued prompt" {
				t.Errorf("turn started with initialized=%t prompt=%q", initialized, prompt)
			}
			return app.HeadlessResult{}, nil
		},
	}
	var output bytes.Buffer
	err = runHeadlessInputStream(t.Context(), runner, input, app.HeadlessOptions{Stdout: &output, SDKProtocol: true},
		"fixture", &sdkMCPLaunchOptions{awaitInitialize: true, bootstrap: boot})
	if err != nil {
		t.Fatal(err)
	}
	var response struct {
		Response struct {
			ID      string         `json:"request_id"`
			Payload map[string]any `json:"response"`
		} `json:"response"`
	}
	if err := json.Unmarshal(output.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Response.ID != "boot" || response.Response.Payload["settings_applied"] != true ||
		response.Response.Payload["disallowed_tools_applied"] != true || response.Response.Payload["custom"] != "preserved" {
		t.Fatalf("response = %s", output.Bytes())
	}
}

func TestSDKInitializeBootstrapRejectsMissingAndAmbiguousFields(t *testing.T) {
	for _, tc := range []struct {
		fields string
		input  string
		want   string
	}{
		{"settings", "", "stdin ended"},
		{"settings", `{"type":"user"}`, "must be initialize"},
		{"settings", `{"type":"control_request","request_id":"boot","request":{"subtype":"initialize"}}`, "settings must be a JSON object"},
		{"settings", `{"type":"control_request","request_id":"boot","request":{"subtype":"initialize","settings":{"model":"haiku","model":"default"}}}`, "duplicate JSON key"},
		{"disallowedTools", `{"type":"control_request","request_id":"boot","request":{"subtype":"initialize","disallowedTools":null}}`, "must be an array"},
		{"disallowedTools", `{"type":"control_request","request_id":"boot","request":{"subtype":"initialize","disallowedTools":[null]}}`, "empty or null"},
	} {
		fields, err := parseSDKInitializeFields(tc.fields)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := readSDKInitializeBootstrap(strings.NewReader(tc.input), fields); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("initialize %s = %v, want %q", tc.input, err, tc.want)
		}
	}
}
