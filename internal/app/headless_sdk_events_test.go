package app

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"gokin/internal/chat"
	"gokin/internal/client"
	"google.golang.org/genai"
)

func TestSDKObservedMessagesPreserveToolIdentityAndRedactSplitSecrets(t *testing.T) {
	var out bytes.Buffer
	p := newSDKJSONPresenter(&out, "session", true, false)
	secret := "sk-" + strings.Repeat("A", 28)
	p.Observe(client.MessageEvent{Kind: "start", ID: "message", Model: "fixture"})
	p.Observe(client.MessageEvent{Kind: "delta", ID: "message", Text: "sk-"})
	p.Observe(client.MessageEvent{Kind: "delta", ID: "message", Text: strings.Repeat("A", 28)})
	response := &client.Response{FunctionCalls: []*genai.FunctionCall{{ID: "call-a", Name: "read", Args: map[string]any{"file_path": "a"}}, {ID: "call-b", Name: "read", Args: map[string]any{"file_path": "b"}}}}
	p.Observe(client.MessageEvent{Kind: "end", ID: "message", Model: "fixture", Response: response})
	p.Observe(client.MessageEvent{Kind: "content", ID: "message", Model: "fixture", Response: response, Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{FunctionCall: response.FunctionCalls[0]}, {FunctionCall: response.FunctionCalls[1]}}}})
	// Reversed result order must still join by original ID, never by tool name.
	p.Observe(client.MessageEvent{Kind: "content", Content: &genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{ID: "call-b", Name: "read", Response: map[string]any{"success": false, "error": "file missing"}}}, {FunctionResponse: &genai.FunctionResponse{ID: "call-a", Name: "read", Response: map[string]any{"success": true, "content": "file a"}}}}}})
	if err := p.Complete(HeadlessResult{Type: "result", Status: "error", Result: secret, Error: &HeadlessError{Kind: "execution", Message: secret}, SessionID: "session"}, chat.SDKSessionUsage{}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), secret) || !strings.Contains(out.String(), "REDACTED") {
		t.Fatalf("split secret was not redacted: %s", &out)
	}
	decoder := json.NewDecoder(&out)
	results := map[string]map[string]any{}
	for decoder.More() {
		var frame map[string]any
		if err := decoder.Decode(&frame); err != nil {
			t.Fatal(err)
		}
		if frame["type"] != "user" {
			continue
		}
		for _, block := range frame["message"].(map[string]any)["content"].([]any) {
			b := block.(map[string]any)
			if b["type"] == "tool_result" {
				results[b["tool_use_id"].(string)] = b
			}
		}
	}
	if len(results) != 2 || results["call-a"]["content"] != "file a" || results["call-b"]["is_error"] != true {
		t.Fatalf("lost call identity: %#v", results)
	}
}

func TestSDKMessageUsageSeparatesCacheCounters(t *testing.T) {
	usage := sdkUsage(&client.Response{InputTokens: 100, OutputTokens: 5, CacheReadInputTokens: 70, CacheCreationInputTokens: 20})
	if usage["input_tokens"] != 100 || usage["output_tokens"] != 5 || usage["cache_read_input_tokens"] != 70 || usage["cache_creation_input_tokens"] != 20 {
		t.Fatalf("overlapping cache accounting: %#v", usage)
	}
}

func TestSDKToolImagePayloadIsNotTreatedAsSecretText(t *testing.T) {
	encoded := "AIza" + strings.Repeat("A", 36)
	image, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	p := newSDKJSONPresenter(&out, "session", false, false)
	pending, err := json.Marshal(map[string]string{"file_path": "image.png"})
	if err != nil {
		t.Fatal(err)
	}
	p.pending["\x00image-call"] = sdkPendingCall{id: "image-call", result: pending}
	p.pending["\x00next-call"] = sdkPendingCall{id: "next-call", result: pending}
	session := chat.NewSession()
	session.SetID("session")
	p.bindMessageUUID = func(message *genai.Content, id string, endPart int) {
		session.BindResultFrameUUID("session", message, id, endPart)
	}
	resultMessage := &genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{
		{FunctionResponse: &genai.FunctionResponse{ID: "image-call", Name: "read", Response: map[string]any{"success": true, "content": "image"}}},
		{InlineData: &genai.Blob{MIMEType: "image/png", Data: image}},
		{FunctionResponse: &genai.FunctionResponse{ID: "next-call", Name: "read", Response: map[string]any{"success": true, "content": "next"}}},
	}}
	p.Observe(client.MessageEvent{Kind: "content", Content: resultMessage})
	session.AddContent(resultMessage)
	decoder := json.NewDecoder(&out)
	var frame map[string]any
	if err := decoder.Decode(&frame); err != nil {
		t.Fatal(err)
	}
	firstID := frame["uuid"]
	result := frame["message"].(map[string]any)["content"].([]any)[0].(map[string]any)
	source := result["content"].([]any)[1].(map[string]any)["source"].(map[string]any)
	if source["data"] != encoded {
		t.Fatal("binary image payload was changed by text redaction")
	}
	if err := decoder.Decode(&frame); err != nil {
		t.Fatal(err)
	}
	saved := session.GetState().History[0].SDKResultFrames
	if len(saved) != 2 || saved[0].UUID != firstID || saved[0].EndPart != 2 ||
		saved[1].UUID != frame["uuid"] || saved[1].EndPart != 3 {
		t.Fatalf("wrong image/result frame boundaries: %+v", saved)
	}
}

func TestSDKNotebookResultKeepsApprovalPayloadOutOfOtherToolFrames(t *testing.T) {
	var out bytes.Buffer
	p := newSDKJSONPresenter(&out, "session", false, false)
	p.Observe(client.MessageEvent{Kind: "content", Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
		{FunctionCall: &genai.FunctionCall{ID: "read", Name: "read"}},
		{FunctionCall: &genai.FunctionCall{ID: "notebook", Name: "notebook_edit"}},
		{FunctionCall: &genai.FunctionCall{ID: "failure", Name: "notebook_edit"}},
	}}})
	secret := "sk-" + strings.Repeat("B", 28)
	payload, err := json.Marshal(map[string]string{"new_source": "changed", "original_file": secret})
	if err != nil {
		t.Fatal(err)
	}
	p.Observe(client.MessageEvent{Kind: "tool_result_metadata", ID: "notebook", ToolResult: payload})
	p.Observe(client.MessageEvent{Kind: "tool_result_metadata", ID: "failure", ToolResult: payload})
	p.Observe(client.MessageEvent{Kind: "content", Content: &genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{
		{FunctionResponse: &genai.FunctionResponse{ID: "read", Response: map[string]any{"success": true, "content": "read"}}},
		{FunctionResponse: &genai.FunctionResponse{ID: "notebook", Response: map[string]any{"success": true, "content": "changed"}}},
		{FunctionResponse: &genai.FunctionResponse{ID: "failure", Response: map[string]any{"success": false, "error": "denied"}}},
	}}})
	if strings.Contains(out.String(), secret) || !strings.Contains(out.String(), "REDACTED") {
		t.Fatal("structured result was not redacted")
	}
	decoder := json.NewDecoder(&out)
	var ids []string
	for decoder.More() {
		var frame map[string]any
		if err := decoder.Decode(&frame); err != nil {
			t.Fatal(err)
		}
		if frame["type"] != "user" {
			continue
		}
		blocks := frame["message"].(map[string]any)["content"].([]any)
		if len(blocks) != 1 {
			t.Fatalf("expected a single tool result in frame: %#v", frame)
		}
		id := blocks[0].(map[string]any)["tool_use_id"].(string)
		ids = append(ids, id)
		result, hasResult := frame["tool_use_result"].(map[string]any)
		if hasResult != (id == "notebook") || hasResult && result["new_source"] != "changed" {
			t.Fatalf("incorrect structured result for %s: %#v", id, result)
		}
	}
	if got := strings.Join(ids, ","); got != "read,notebook,failure" {
		t.Fatalf("unexpected tool result order: %s", got)
	}
}
