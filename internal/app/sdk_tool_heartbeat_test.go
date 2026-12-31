package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"gokin/internal/client"
	"gokin/internal/hooks"
	"gokin/internal/testkit"
	"gokin/internal/tools"

	"google.golang.org/genai"
)

type slowSDKRead struct{ appHeadlessScriptedTool }

func (*slowSDKRead) Execute(ctx context.Context, _ map[string]any) (tools.ToolResult, error) {
	select {
	case <-time.After(65 * time.Second):
		return tools.NewSuccessResult("finished reading"), nil
	case <-ctx.Done():
		return tools.ToolResult{}, ctx.Err()
	}
}

func TestSDKToolHeartbeatFollowsHookAndToolExecution(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mock := testkit.NewMockClient().EnqueueScript(testkit.ResponseScript{Chunks: []client.ResponseChunk{
			{FunctionCalls: []*genai.FunctionCall{{ID: "sdk-read-1", Name: "read", Args: map[string]any{"file_path": "file"}}}},
			{Done: true, InputTokens: 10, OutputTokens: 5},
		}}).EnqueueText("done")
		tool := &slowSDKRead{appHeadlessScriptedTool: appHeadlessScriptedTool{name: "read"}}
		a, exec := newHeadlessPolicyTestApp(t, mock, tool)
		a.hooksManager = hooks.NewManager(true, a.workDir)
		exec.SetHooks(a.hooksManager)
		exec.SetToolTimeout(2 * time.Minute)
		ctx := hooks.ContextWithSDKHooks(t.Context(), func(ctx context.Context, _ map[string]any) (json.RawMessage, error) {
			select {
			case <-time.After(35 * time.Second):
				return json.RawMessage(`{}`), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
		req := json.RawMessage(`{"PreToolUse":[{"matcher":"Read","hookCallbackIds":["wait"],"timeout":75}]}`)
		if err := hooks.RegisterSDKHooks(ctx, a.hooksManager, req); err != nil {
			t.Fatal(err)
		}
		var wire bytes.Buffer
		result, err := a.RunHeadlessWithOptions(ctx, "Read the fixture.", HeadlessOptions{
			SDKProtocol: true, OutputFormat: HeadlessOutputStreamJSON,
			Stdout: &wire, Stderr: io.Discard, Timeout: 3 * time.Minute,
		})
		if err != nil || result.Result != "done" {
			t.Fatalf("SDK turn = %+v, %v; stream = %s", result, err, &wire)
		}
		time.Sleep(60 * time.Second)
		synctest.Wait()
		var seconds []int
		var hookCount int
		dec := json.NewDecoder(&wire)
		finished := false
		for dec.More() {
			var frame map[string]any
			if err := dec.Decode(&frame); err != nil {
				t.Fatal(err)
			}
			switch frame["type"] {
			case "result":
				finished = true
			case "tool_progress":
				if finished || frame["heartbeat"] != true || frame["parent_tool_use_id"] != nil {
					t.Fatalf("invalid heartbeat: %+v", frame)
				}
				id, _ := frame["tool_use_id"].(string)
				elapsed, _ := frame["elapsed_time_seconds"].(float64)
				if strings.HasPrefix(id, "hook-") {
					if frame["tool_name"] != "PreToolUse" || elapsed != 30 || len(seconds) != 0 {
						t.Fatalf("invalid hook heartbeat: %+v", frame)
					}
					hookCount++
				} else {
					if id != "sdk-read-1" || frame["tool_name"] != "Read" {
						t.Fatalf("invalid tool heartbeat: %+v", frame)
					}
					seconds = append(seconds, int(elapsed))
				}
			}
		}
		if hookCount != 1 || !slices.Equal(seconds, []int{30, 60}) || !finished {
			t.Fatalf("hook heartbeats = %d, tool heartbeats = %v, result = %v", hookCount, seconds, finished)
		}
	})
}
