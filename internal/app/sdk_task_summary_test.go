package app

import (
	"context"
	"encoding/json"
	"testing"
	"testing/synctest"
	"time"

	"gokin/internal/agent"
)

func TestSDKAgentProgressSummaryOptInAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream := NewHeadlessStreamState()
		ctx := ContextWithSDKBackgroundTasks(t.Context(), stream)
		a := &App{}
		initialize := func(field string) error {
			_, err := a.HandleSDKControl(ctx, json.RawMessage(`{"subtype":"initialize"`+field+`}`))
			return err
		}
		usage := agent.TaskProgress{TotalTokens: 5, ToolUses: 1, LastTool: "read"}
		observed, cancelled := make(chan struct{}, 2), make(chan struct{}, 1)
		var progressSummaries []string
		finish := stream.background.start("session", agent.BackgroundTask{
			ID: "agent", ReadProgress: func() agent.TaskProgress { return usage },
			SummarizeProgress: func(ctx context.Context, progress agent.TaskProgress) string {
				observed <- struct{}{}
				if progress.ToolUses > 1 {
					<-ctx.Done()
					cancelled <- struct{}{}
					return "stale summary"
				}
				return "Read the relevant files."
			},
		}, func(frame map[string]any) {
			if frame["subtype"] == "task_progress" {
				summary, _ := frame["summary"].(string)
				progressSummaries = append(progressSummaries, summary)
			}
		}, nil, nil)
		defer finish(&agent.AgentResult{Status: agent.AgentStatusCompleted})
		tick := func() {
			time.Sleep(sdkTaskProgressInterval)
			synctest.Wait()
		}
		if err := initialize(`,"agentProgressSummaries":"true"`); err == nil {
			t.Fatal("accepted a string progress setting")
		}
		tick()
		if len(observed) != 0 {
			t.Fatal("requested a summary with the default setting")
		}
		if err := initialize(`,"agentProgressSummaries":true`); err != nil {
			t.Fatal(err)
		}
		tick()
		tick()
		if len(observed) != 1 || len(progressSummaries) != 3 || progressSummaries[2] != "Read the relevant files." {
			t.Fatalf("requests = %d, progress summaries = %q", len(observed), progressSummaries)
		}
		stream.background.mu.Lock()
		usage.ToolUses++
		stream.background.mu.Unlock()
		tick()
		if len(observed) != 2 {
			t.Fatal("new activity did not request an updated summary")
		}
		if err := initialize(`,"agentProgressSummaries":false`); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if len(cancelled) != 1 {
			t.Fatal("disabling summaries did not cancel the in-flight request")
		}
		tick()
		if len(progressSummaries) != 5 || progressSummaries[4] != "" {
			t.Fatalf("progress summaries after disable = %q", progressSummaries)
		}
	})
}
