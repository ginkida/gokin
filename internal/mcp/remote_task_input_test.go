package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gokin/internal/tools"
)

func taskInputState(id string) map[string]any {
	state := taskState("input_required")
	state["taskId"] = id
	state["inputRequests"] = map[string]any{"form": map[string]any{"method": "elicitation/create", "params": map[string]any{"message": "Review task input", "requestedSchema": map[string]any{"type": "object", "properties": map[string]any{"note": map[string]any{"type": "string"}}, "required": []string{"note"}}}}}
	return state
}

func TestRemoteTaskExplicitInputRecoveryUsesFreshAnswersAndNoToolReplay(t *testing.T) {
	var calls, updates, asks atomic.Int32
	server := taskFixture(t, func(w http.ResponseWriter, r *http.Request, message *JSONRPCMessage) {
		switch message.Method {
		case MethodToolsCall:
			calls.Add(1)
			state := taskState("working")
			state["resultType"] = "task"
			writeRPCResult(w, message, state)
		case "tasks/get":
			if updates.Load() >= 2 {
				writeRPCResult(w, message, taskComplete("fresh input accepted"))
			} else {
				writeRPCResult(w, message, taskInputState("remote-task-1"))
			}
		case "tasks/update":
			count := updates.Add(1)
			params := message.Params.(map[string]any)
			answer := params["inputResponses"].(map[string]any)["form"].(map[string]any)
			note := answer["content"].(map[string]any)["note"]
			if count == 1 {
				if note != "first-private" {
					t.Error("first input changed")
				}
				w.WriteHeader(502)
				return
			}
			if count != 2 || note != "fresh-private" {
				t.Error("input retry reused an old answer or repeated a batch")
			}
			writeRPCResult(w, message, map[string]any{"resultType": "complete"})
		}
	})
	root := t.TempDir()
	manager := taskManager(t, server, root, "recovery", func(context.Context, string, *ElicitationRequest) (*ElicitationResult, error) {
		value := "first-private"
		if asks.Add(1) > 1 {
			value = "fresh-private"
		}
		return &ElicitationResult{Action: "accept", Content: map[string]any{"note": value}}, nil
	}, nil)
	info := callBackgroundTask(t, manager)
	awaitTask(t, manager.TaskRuntime(), info.ID, func(info tools.RemoteTaskInfo) bool { return info.InputRecovery && !info.InputActive })
	headless, _ := tools.ContextWithHeadlessPermissions(t.Context(), false, "default")
	if err := manager.TaskRuntime().ResumeRemoteTaskInput(headless, info.ID); err == nil {
		t.Fatal("headless invocation reopened human input")
	}
	if asks.Load() != 1 || updates.Load() != 1 {
		t.Fatal("input was automatically replayed")
	}
	if err := manager.TaskRuntime().ResumeRemoteTaskInput(t.Context(), info.ID); err != nil {
		t.Fatal(err)
	}
	final := awaitTask(t, manager.TaskRuntime(), info.ID, func(info tools.RemoteTaskInfo) bool { return info.Completed })
	if final.Output != "fresh input accepted" || calls.Load() != 1 || asks.Load() != 2 || updates.Load() != 2 {
		t.Fatalf("input recovery did not preserve exactly one tool execution: %#v calls=%d asks=%d updates=%d", final, calls.Load(), asks.Load(), updates.Load())
	}
	data, err := os.ReadFile(filepath.Join(manager.TaskRuntime().ownerDir("recovery"), info.ID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "first-private") || strings.Contains(string(data), "fresh-private") || strings.Contains(string(data), "requestedSchema") {
		t.Fatal("human input escaped into the task journal")
	}
}

func TestRemoteTaskObservationContinuesWhileInputIsOpen(t *testing.T) {
	var completed atomic.Bool
	var updates atomic.Int32
	requested := make(chan struct{}, 1)
	server := taskFixture(t, func(w http.ResponseWriter, r *http.Request, message *JSONRPCMessage) {
		switch message.Method {
		case MethodToolsCall:
			state := taskState("working")
			state["resultType"] = "task"
			writeRPCResult(w, message, state)
		case "tasks/get":
			if completed.Load() {
				writeRPCResult(w, message, taskComplete("finished elsewhere"))
			} else {
				writeRPCResult(w, message, taskInputState("remote-task-1"))
			}
		case "tasks/update":
			updates.Add(1)
			writeRPCResult(w, message, map[string]any{"resultType": "complete"})
		}
	})
	manager := taskManager(t, server, t.TempDir(), "withdrawn-input", func(ctx context.Context, _ string, _ *ElicitationRequest) (*ElicitationResult, error) {
		requested <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}, nil)
	info := callBackgroundTask(t, manager)
	select {
	case <-requested:
	case <-time.After(3 * time.Second):
		t.Fatal("input did not open")
	}
	if err := manager.TaskRuntime().ResumeRemoteTaskInput(t.Context(), info.ID); err == nil {
		t.Fatal("duplicate input interaction was allowed")
	}
	completed.Store(true)
	final := awaitTask(t, manager.TaskRuntime(), info.ID, func(info tools.RemoteTaskInfo) bool { return info.Completed && !info.InputActive })
	if final.Output != "finished elsewhere" || final.Observation != "" || updates.Load() != 0 {
		t.Fatalf("withdrawn input escaped or replaced the remote result: %#v updates=%d", final, updates.Load())
	}
}

func TestRemoteTaskConcurrentInputsRemainIndependent(t *testing.T) {
	var created atomic.Int32
	seen := make(chan string, 2)
	proceed := make(chan struct{})
	server := taskFixture(t, func(w http.ResponseWriter, r *http.Request, message *JSONRPCMessage) {
		params := message.Params.(map[string]any)
		switch message.Method {
		case MethodToolsCall:
			id := "task-A"
			if created.Add(1) == 2 {
				id = "task-B"
			}
			state := taskState("working")
			state["taskId"] = id
			state["resultType"] = "task"
			writeRPCResult(w, message, state)
		case "tasks/get":
			writeRPCResult(w, message, taskInputState(params["taskId"].(string)))
		case "tasks/update":
			writeRPCResult(w, message, map[string]any{"resultType": "complete"})
		}
	})
	manager := taskManager(t, server, t.TempDir(), "parallel", func(ctx context.Context, _ string, request *ElicitationRequest) (*ElicitationResult, error) {
		seen <- request.BackgroundTaskID
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-proceed:
			return &ElicitationResult{Action: "decline"}, nil
		}
	}, nil)
	first, second := callBackgroundTask(t, manager), callBackgroundTask(t, manager)
	ids := map[string]bool{}
	for len(ids) < 2 {
		select {
		case id := <-seen:
			ids[id] = true
		case <-time.After(3 * time.Second):
			t.Fatal("one pending interaction blocked observation/handling of another")
		}
	}
	if !ids[first.ID] || !ids[second.ID] {
		t.Fatal("input ownership crossed task IDs")
	}
	close(proceed)
}

func TestRemoteTaskOlderPollCannotReplaceFreshInputSnapshot(t *testing.T) {
	manager := NewManager(nil)
	if err := manager.ConfigureTasks(t.Context(), t.TempDir(), func(context.Context) (string, bool) { return "ordering", true }, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.TaskRuntime().Stop)
	r := manager.TaskRuntime()
	if err := r.Resume("ordering"); err != nil {
		t.Fatal(err)
	}
	state, _ := parseRemoteTask(taskInputState("remote-task-1"), true)
	id := "mcp_00000000-0000-0000-0000-000000000010"
	r.mu.Lock()
	r.tasks[id] = &remoteTaskRecord{Version: 1, Owner: "ordering", Fingerprint: strings.Repeat("0", 64), Authentication: "static", State: state, Info: tools.RemoteTaskInfo{ID: id, Server: "fixture", Tool: "slow", Status: state.Status}, Answered: map[string]bool{}}
	r.mu.Unlock()
	newer := state
	newer.Inputs = map[string]any{"new": state.Inputs["form"]}
	if _, _, err := r.observeTaskState(id, newer, 2); err != nil {
		t.Fatal(err)
	}
	actual, _, err := r.observeTaskState(id, state, 1)
	if err != nil || actual.Inputs["new"] == nil {
		t.Fatal("delayed poll restored stale input")
	}
	// Journal still contains no request payload despite the in-memory ordering.
	data, _ := json.Marshal(r.tasks[id])
	if strings.Contains(string(data), "requestedSchema") {
		t.Fatal("pending input was persisted")
	}
}
