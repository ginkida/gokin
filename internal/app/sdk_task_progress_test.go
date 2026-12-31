package app

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"gokin/internal/agent"
)

func TestSDKTaskProgressAcrossPromotionAndCompletion(t *testing.T) {
	t.Setenv("CLAUDE_CODE_DISABLE_BACKGROUND_TASKS", "0")
	synctest.Test(t, func(t *testing.T) {
		var wire bytes.Buffer
		var tasks sdkBackgroundTasks
		presenter := newSDKJSONPresenter(&wire, "session", false, false)
		usage := agent.TaskProgress{TotalTokens: 37, ToolUses: 1, LastTool: "read"}
		finishAgent := tasks.start("session", agent.BackgroundTask{
			ID: "agent", ToolUseID: "start-agent", Type: agent.AgentTypeGeneral, Description: "Read files",
			Promote: func() bool { return true }, ReadProgress: func() agent.TaskProgress { return usage },
		}, presenter.emitTask, nil, nil)
		state := &HeadlessStreamState{}
		finishShell := state.background.start("session", agent.BackgroundTask{
			ID: "shell", ToolUseID: "start-shell", TaskType: "local_bash", Description: "Run tests",
			Promote: func() bool { return true },
		}, presenter.emitTask, nil, nil)

		time.Sleep(sdkTaskProgressInterval)
		synctest.Wait()
		tasks.mu.Lock()
		usage = agent.TaskProgress{TotalTokens: 55, ToolUses: 2, LastTool: "grep"}
		tasks.mu.Unlock()
		ctx := ContextWithSDKBackgroundTasks(t.Context(), state)
		if result, err := backgroundSDKTasks(ctx, json.RawMessage(`"start-shell"`)); err != nil || result["backgrounded"] != true {
			t.Fatalf("promote shell: %v, %v", result, err)
		}
		time.Sleep(sdkTaskProgressInterval)
		synctest.Wait()
		result := &agent.AgentResult{Status: agent.AgentStatusCompleted}
		finishAgent(result)
		finishShell(result)
		time.Sleep(2 * sdkTaskProgressInterval)
		synctest.Wait()

		type counts struct {
			Tokens   int   `json:"total_tokens"`
			Tools    int   `json:"tool_uses"`
			Duration int64 `json:"duration_ms"`
		}
		decoder := json.NewDecoder(&wire)
		runs := map[string]string{}
		ended := map[string]bool{}
		got := map[string][]counts{}
		for decoder.More() {
			var frame struct {
				Subtype  string `json:"subtype"`
				TaskID   string `json:"task_id"`
				RunID    string `json:"run_id"`
				ToolID   string `json:"tool_use_id"`
				LastTool string `json:"last_tool_name"`
				Type     string `json:"subagent_type"`
				Usage    counts `json:"usage"`
				Patch    struct {
					Status string `json:"status"`
				} `json:"patch"`
			}
			if err := decoder.Decode(&frame); err != nil {
				t.Fatal(err)
			}
			switch frame.Subtype {
			case "task_started":
				runs[frame.TaskID] = frame.RunID
			case "task_updated":
				if frame.Patch.Status != "" {
					ended[frame.TaskID] = true
				}
			case "task_progress":
				if ended[frame.TaskID] {
					t.Fatalf("progress arrived after terminal update: %+v", frame)
				}
				if frame.RunID == "" || frame.RunID != runs[frame.TaskID] || frame.ToolID != "start-"+frame.TaskID {
					t.Fatalf("progress identity = %+v", frame)
				}
				if frame.TaskID == "agent" {
					want := "Read"
					if len(got["agent"]) > 0 {
						want = "Grep"
					}
					if frame.LastTool != want || frame.Type != "general-purpose" {
						t.Fatalf("agent progress = %+v", frame)
					}
				} else if frame.LastTool != "" || frame.Type != "" {
					t.Fatalf("shell progress = %+v", frame)
				}
				got[frame.TaskID] = append(got[frame.TaskID], frame.Usage)
			}
		}
		intervalMS := sdkTaskProgressInterval.Milliseconds()
		if !slices.Equal(got["agent"], []counts{{37, 1, intervalMS}, {55, 2, 2 * intervalMS}}) ||
			!slices.Equal(got["shell"], []counts{{0, 0, 2 * intervalMS}}) {
			t.Fatalf("progress usage = %+v", got)
		}
	})
}
