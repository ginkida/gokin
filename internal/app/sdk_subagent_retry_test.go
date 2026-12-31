package app

import (
	"bytes"
	"encoding/json"
	"io"
	"testing"
	"testing/synctest"

	"gokin/internal/agent"
	"gokin/internal/client"
	"gokin/internal/testkit"
	"gokin/internal/tools"

	"google.golang.org/genai"
)

func TestSDKSubagentRetryReportsBackoffAndClear(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const launchID = "launch-child"
		model := &sharedBudgetTestClient{MockClient: testkit.NewMockClient()}
		model.SetModel("glm-5.3-flash")
		model.EnqueueScript(testkit.ResponseScript{Chunks: []client.ResponseChunk{
			{FunctionCalls: []*genai.FunctionCall{{
				ID: launchID, Name: "task", Args: map[string]any{"prompt": "Read the fixture.", "subagent_type": "general"},
			}}},
			{Done: true, InputTokens: 10, OutputTokens: 5},
		}}).EnqueueStartupError(&client.APIError{StatusCode: 429, Message: "rate limit"}).
			EnqueueText("Child finished.").EnqueueText("Done.")
		task := tools.NewTaskTool()
		a, exec := newHeadlessPolicyTestApp(t, model.MockClient, task)
		a.client = model
		exec.SetClient(model)
		runner := agent.NewRunner(a.ctx, model, a.registry, a.workDir)
		a.agentRunner = runner
		types := agent.NewAgentTypeRegistry()
		runner.SetTypeRegistry(types)
		task.SetRunner(&agentRunnerAdapter{runner: runner})
		task.SetAgentTypeProvider(types)

		var wire bytes.Buffer
		result, err := a.RunHeadlessWithOptions(t.Context(), "Delegate this task.", HeadlessOptions{
			SDKProtocol: true, SDKBackgroundTasks: true, StreamState: NewHeadlessStreamState(),
			OutputFormat: HeadlessOutputStreamJSON, Stdout: &wire, Stderr: io.Discard, NoSelfReview: true,
		})
		if err != nil || result.Result != "Done." {
			t.Fatalf("SDK turn = %+v, %v; stream = %s", result, err, &wire)
		}
		type progress struct {
			ID        string                `json:"tool_use_id"`
			Parent    string                `json:"parent_tool_use_id"`
			TaskID    string                `json:"task_id"`
			Tool      string                `json:"tool_name"`
			AgentType string                `json:"subagent_type"`
			Heartbeat bool                  `json:"heartbeat"`
			Retry     *client.SubagentRetry `json:"subagent_retry"`
		}
		var frames []progress
		var taskID string
		dec := json.NewDecoder(&wire)
		for dec.More() {
			var frame struct {
				progress
				Type    string `json:"type"`
				Subtype string `json:"subtype"`
			}
			if err := dec.Decode(&frame); err != nil {
				t.Fatal(err)
			}
			if frame.Subtype == "task_started" && frame.ID == launchID {
				taskID = frame.TaskID
			}
			if frame.Type == "tool_progress" {
				frames = append(frames, frame.progress)
			}
		}
		if len(frames) != 2 || taskID == "" || frames[0].Retry == nil || frames[1].Retry != nil {
			t.Fatalf("progress = %+v, task = %q", frames, taskID)
		}
		for _, frame := range frames {
			if frame.ID != launchID || frame.Parent != launchID || frame.TaskID != taskID ||
				frame.Tool != "Agent" || frame.AgentType != "general-purpose" || frame.Heartbeat {
				t.Fatalf("unexpected progress identity: %+v", frame)
			}
		}
		retry := frames[0].Retry
		if retry.AgentID != taskID || retry.Attempt != 1 || retry.MaxRetries < 1 ||
			retry.RetryDelayMS <= 0 || retry.ErrorStatus == nil || *retry.ErrorStatus != 429 || retry.Category != "rate_limit" {
			t.Fatalf("retry = %+v", retry)
		}
	})
}
