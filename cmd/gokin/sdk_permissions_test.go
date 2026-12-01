package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"
	"time"

	"gokin/internal/permission"
)

type sdkFrameWriter chan []byte

func (w sdkFrameWriter) Write(data []byte) (int, error) {
	w <- append([]byte(nil), data...)
	return len(data), nil
}

type sdkDecision struct {
	decision permission.Decision
	err      error
	updated  map[string]any
}

func sdkPending(t *testing.T, b *sdkPermissionBroker, ctx context.Context) (string, <-chan sdkDecision) {
	t.Helper()
	ctx = permission.ContextWithPromptInput(ctx, permission.PromptInput{ToolUseID: "tool-identity", ToolName: "bash", Args: map[string]any{"command": "pwd"}})
	done := make(chan sdkDecision, 1)
	go func() {
		req := permission.NewRequest("bash", map[string]any{"command": "pwd"})
		d, err := b.prompt(ctx, req)
		done <- sdkDecision{decision: d, err: err, updated: req.UpdatedInput}
	}()
	select {
	case data := <-b.out.(sdkFrameWriter):
		var frame map[string]any
		if json.Unmarshal(data, &frame) != nil {
			t.Fatal("invalid frame")
		}
		return frame["request_id"].(string), done
	case <-time.After(time.Second):
		t.Fatal("permission was not sent")
		return "", done
	}
}
func sdkReply(b *sdkPermissionBroker, id string, payload any) {
	data, _ := json.Marshal(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": id, "response": payload}})
	b.deliver(data)
}
func TestSDKPermissionBrokerExactReplyAndCancellation(t *testing.T) {
	b := newSDKPermissionBroker(make(sdkFrameWriter, 16))
	defer b.close(io.EOF)
	ctx, cancel := context.WithCancel(t.Context())
	id, first := sdkPending(t, b, ctx)
	cancel()
	if result := <-first; !errors.Is(result.err, context.Canceled) {
		t.Fatal(result)
	}
	// Drain best-effort cancellation notification.
	<-b.out.(sdkFrameWriter)
	fresh, second := sdkPending(t, b, t.Context())
	sdkReply(b, id, map[string]any{"behavior": "allow"})
	select {
	case <-second:
		t.Fatal("late reply authorized another invocation")
	default:
	}
	sdkReply(b, fresh, map[string]any{"behavior": "allow", "updatedInput": map[string]any{"command": "pwd"}})
	if result := <-second; result.err != nil || result.decision != permission.DecisionAllow {
		t.Fatal(result)
	}
}
func TestSDKPermissionBrokerRejectsInvalidAuthorityAndEOF(t *testing.T) {
	for _, mode := range []string{"wrong tool", "persistent", "invalid", "eof"} {
		t.Run(mode, func(t *testing.T) {
			b := newSDKPermissionBroker(make(sdkFrameWriter, 16))
			defer b.close(io.EOF)
			id, done := sdkPending(t, b, t.Context())
			reply := map[string]any{"behavior": "allow"}
			switch mode {
			case "changed":
				reply["updatedInput"] = map[string]any{"command": "rm important"}
			case "wrong tool":
				reply["toolUseID"] = "another"
			case "persistent":
				reply["updatedPermissions"] = []any{map[string]any{"type": "setMode", "mode": "bypassPermissions"}}
			case "invalid":
				reply["behavior"] = "accept"
			}
			if mode == "eof" {
				b.close(io.EOF)
			} else {
				sdkReply(b, id, reply)
			}
			select {
			case result := <-done:
				if result.err == nil || result.decision != permission.DecisionDeny {
					t.Fatal(result)
				}
			case <-time.After(time.Second):
				t.Fatal("permission did not fail closed")
			}
		})
	}
}

func TestSDKPermissionBrokerTransfersUpdatedInputForValidation(t *testing.T) {
	b := newSDKPermissionBroker(make(sdkFrameWriter, 16))
	defer b.close(io.EOF)
	id, done := sdkPending(t, b, t.Context())
	sdkReply(b, id, map[string]any{"behavior": "allow", "updatedInput": map[string]any{"command": "printf replacement"}})
	result := <-done
	if result.err != nil || result.decision != permission.DecisionAllow || result.updated["command"] != "printf replacement" {
		t.Fatalf("updated input was lost: %#v", result)
	}
}
