package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gokin/internal/mcpauth"
	"gokin/internal/tools"
)

const fixtureTaskCreated = "2026-11-13T00:00:00Z"

func taskState(status string) map[string]any {
	return map[string]any{"resultType": "complete", "taskId": "remote-task-1", "status": status, "createdAt": fixtureTaskCreated, "lastUpdatedAt": fixtureTaskCreated, "ttlMs": nil, "pollIntervalMs": 100}
}

func taskComplete(text string) map[string]any {
	state := taskState("completed")
	state["result"] = map[string]any{"resultType": "complete", "content": []any{map[string]any{"type": "text", "text": text}}}
	return state
}

func taskFixture(t *testing.T, handle func(http.ResponseWriter, *http.Request, *JSONRPCMessage)) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var message JSONRPCMessage
		decoder := json.NewDecoder(r.Body)
		decoder.UseNumber()
		if r.Method != "POST" || decoder.Decode(&message) != nil {
			t.Error("invalid task RPC")
			w.WriteHeader(400)
			return
		}
		switch message.Method {
		case MethodDiscover:
			result := discoverResult()
			caps := result["capabilities"].(map[string]any)
			caps["extensions"] = map[string]any{tasksExtension: map[string]any{}}
			writeRPCResult(w, &message, result)
		case MethodToolsList:
			writeRPCResult(w, &message, map[string]any{"resultType": "complete", "tools": []any{map[string]any{"name": "slow", "inputSchema": map[string]any{"type": "object"}}}})
		case MethodSubscriptionsListen:
			_ = json.NewEncoder(w).Encode(&JSONRPCMessage{JSONRPC: "2.0", ID: message.ID, Error: &Error{Code: -32601, Message: "poll only"}})
		default:
			if strings.HasPrefix(message.Method, "tasks/") {
				params, _ := message.Params.(map[string]any)
				if r.Header.Get("Mcp-Name") != params["taskId"] {
					t.Errorf("task routing header does not match %s", message.Method)
				}
			}
			handle(w, r, &message)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func taskManager(t *testing.T, server *httptest.Server, root, owner string, handler ElicitationHandler, complete func(tools.RemoteTaskInfo)) *Manager {
	t.Helper()
	t.Setenv("MCP_PROTOCOL_NEGOTIATION", "")
	manager := NewManager([]*ServerConfig{{Name: "tasks", Transport: "http", URL: server.URL, Timeout: time.Second}})
	if err := manager.ConfigureTasks(t.Context(), root, func(context.Context) (string, bool) { return owner, true }, complete); err != nil {
		t.Fatal(err)
	}
	manager.SetElicitationHandler(handler)
	if err := manager.Connect(t.Context(), "tasks"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Shutdown(context.Background()) })
	return manager
}

func callBackgroundTask(t *testing.T, manager *Manager) tools.RemoteTaskInfo {
	t.Helper()
	result, err := manager.GetTools()[0].Execute(t.Context(), map[string]any{"private_argument": "do-not-journal"})
	if err != nil || !result.Success {
		t.Fatalf("tool: %#v, %v", result, err)
	}
	data, ok := result.Data.(map[string]any)
	id, _ := data["task_id"].(string)
	info, known := manager.TaskRuntime().RemoteTask(id)
	if !ok || !known || !validLocalTaskID(info.ID) || !strings.Contains(result.Content, "do not repeat") {
		t.Fatalf("missing task handle: %#v", result)
	}
	return info
}

func awaitTask(t *testing.T, runtime *TaskRuntime, id string, predicate func(tools.RemoteTaskInfo) bool) tools.RemoteTaskInfo {
	t.Helper()
	deadline := time.NewTimer(4 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		info, ok := runtime.RemoteTask(id)
		if ok && predicate(info) {
			return info
		}
		select {
		case <-deadline.C:
			t.Fatalf("task did not reach expected state: %#v", info)
		case <-ticker.C:
		}
	}
}

func assertTasksCapability(t *testing.T, message *JSONRPCMessage, expected bool) {
	t.Helper()
	params, _ := message.Params.(map[string]any)
	metadata, _ := params["_meta"].(map[string]any)
	caps, _ := metadata[metaClientCapabilities].(map[string]any)
	extensions, _ := caps["extensions"].(map[string]any)
	_, enabled := extensions[tasksExtension]
	if enabled != expected {
		t.Errorf("task capability for %s=%v; want %v", message.Method, enabled, expected)
	}
}

func TestRemoteTasksReturnHandleThenDeliverActualResult(t *testing.T) {
	var calls, polls atomic.Int32
	var finish atomic.Bool
	completed := make(chan tools.RemoteTaskInfo, 1)
	server := taskFixture(t, func(w http.ResponseWriter, r *http.Request, message *JSONRPCMessage) {
		assertTasksCapability(t, message, true)
		switch message.Method {
		case MethodToolsCall:
			calls.Add(1)
			state := taskState("working")
			state["resultType"] = "task"
			writeRPCResult(w, message, state)
		case "tasks/get":
			polls.Add(1)
			if finish.Load() {
				writeRPCResult(w, message, taskComplete("verified remote result"))
			} else {
				writeRPCResult(w, message, taskState("working"))
			}
		default:
			t.Errorf("unexpected task method %s", message.Method)
		}
	})
	root := t.TempDir()
	manager := taskManager(t, server, root, "session-one", nil, func(info tools.RemoteTaskInfo) { completed <- info })
	info := callBackgroundTask(t, manager)
	if info.Completed {
		t.Fatal("creation acknowledged as completion")
	}
	output := tools.NewTaskOutputTool()
	output.SetRemoteRunner(manager.TaskRuntime())
	result, err := output.Execute(t.Context(), map[string]any{"action": "list"})
	if err != nil || !strings.Contains(result.Content, info.ID) {
		t.Fatalf("unreachable via task_output: %#v %v", result, err)
	}
	finish.Store(true)
	final := awaitTask(t, manager.TaskRuntime(), info.ID, func(info tools.RemoteTaskInfo) bool { return info.Completed })
	if final.Output != "verified remote result" || final.Status != "completed" || calls.Load() != 1 || polls.Load() == 0 {
		t.Fatalf("incorrect outcome: %#v, calls=%d polls=%d", final, calls.Load(), polls.Load())
	}
	select {
	case delivered := <-completed:
		if delivered.ID != info.ID {
			t.Fatal("wrong completion")
		}
	case <-time.After(time.Second):
		t.Fatal("no completion callback")
	}
	result, _ = output.Execute(t.Context(), map[string]any{"task_id": info.ID})
	if !strings.Contains(result.Content, "verified remote result") {
		t.Fatal(result.Content)
	}
	journal := filepath.Join(manager.TaskRuntime().ownerDir("session-one"), info.ID+".json")
	data, err := os.ReadFile(journal)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "do-not-journal") || strings.Contains(string(data), "private_argument") {
		t.Fatal("original arguments persisted")
	}
	stat, _ := os.Stat(journal)
	if stat.Mode().Perm() != 0600 {
		t.Fatalf("journal mode %o", stat.Mode().Perm())
	}
}

func TestRemoteTaskCancellationIsCooperativeAndDoesNotReplayTool(t *testing.T) {
	var calls, cancels atomic.Int32
	var finish atomic.Bool
	server := taskFixture(t, func(w http.ResponseWriter, r *http.Request, message *JSONRPCMessage) {
		switch message.Method {
		case MethodToolsCall:
			calls.Add(1)
			state := taskState("working")
			state["resultType"] = "task"
			writeRPCResult(w, message, state)
		case "tasks/get":
			if finish.Load() {
				writeRPCResult(w, message, taskState("cancelled"))
			} else {
				writeRPCResult(w, message, taskState("working"))
			}
		case "tasks/cancel":
			cancels.Add(1)
			writeRPCResult(w, message, map[string]any{"resultType": "complete"})
		default:
			t.Errorf("unexpected method %s", message.Method)
		}
	})
	manager := taskManager(t, server, t.TempDir(), "cancel-owner", nil, nil)
	info := callBackgroundTask(t, manager)
	stop := tools.NewTaskStopTool()
	stop.SetRemoteRunner(manager.TaskRuntime())
	result, err := stop.Execute(t.Context(), map[string]any{"task_id": info.ID})
	if err != nil || !result.Success {
		t.Fatalf("cancel: %#v %v", result, err)
	}
	latest, _ := manager.TaskRuntime().RemoteTask(info.ID)
	if latest.Completed || !latest.CancelRequested || strings.Contains(result.Content, "stopped: true") {
		t.Fatalf("acknowledgement claimed termination: %#v", latest)
	}
	finish.Store(true)
	awaitTask(t, manager.TaskRuntime(), info.ID, func(info tools.RemoteTaskInfo) bool { return info.Completed && info.Status == "cancelled" })
	if calls.Load() != 1 || cancels.Load() != 1 {
		t.Fatalf("replayed work calls=%d cancels=%d", calls.Load(), cancels.Load())
	}
}

func TestRemoteTasksSurviveMonitorRestartAndStayWithOriginalSession(t *testing.T) {
	var calls, cancels atomic.Int32
	var finish atomic.Bool
	server := taskFixture(t, func(w http.ResponseWriter, r *http.Request, message *JSONRPCMessage) {
		switch message.Method {
		case MethodToolsCall:
			calls.Add(1)
			state := taskState("working")
			state["resultType"] = "task"
			writeRPCResult(w, message, state)
		case "tasks/get":
			if finish.Load() {
				writeRPCResult(w, message, taskComplete("resumed actual result"))
			} else {
				writeRPCResult(w, message, taskState("working"))
			}
		case "tasks/cancel":
			cancels.Add(1)
			writeRPCResult(w, message, map[string]any{"resultType": "complete"})
		}
	})
	root := t.TempDir()
	first := taskManager(t, server, root, "original", nil, nil)
	info := callBackgroundTask(t, first)
	if err := first.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if cancels.Load() != 0 {
		t.Fatal("exit cancelled remote work")
	}
	second := taskManager(t, server, root, "new-or-fork", nil, nil)
	if err := second.TaskRuntime().Resume("new-or-fork"); err != nil {
		t.Fatal(err)
	}
	if len(second.TaskRuntime().ListRemoteTasks()) != 0 {
		t.Fatal("new session adopted another session's work")
	}
	finish.Store(true)
	if err := second.TaskRuntime().Resume("original"); err != nil {
		t.Fatal(err)
	}
	final := awaitTask(t, second.TaskRuntime(), info.ID, func(info tools.RemoteTaskInfo) bool { return info.Completed })
	if final.Output != "resumed actual result" || calls.Load() != 1 {
		t.Fatalf("resume repeated original work: %#v, %d", final, calls.Load())
	}
}

func TestRemoteTasksLeaseAndAuthorityBinding(t *testing.T) {
	var misdirected atomic.Int32
	server := taskFixture(t, func(w http.ResponseWriter, r *http.Request, message *JSONRPCMessage) {
		// A poll that the first manager sent before its shutdown may be handled
		// after it, so only the reconfigured manager's requests count.
		if r.Header.Get("X-Authority") != "" && strings.HasPrefix(message.Method, "tasks/") {
			misdirected.Add(1)
		}
		switch message.Method {
		case MethodToolsCall:
			state := taskState("working")
			state["resultType"] = "task"
			writeRPCResult(w, message, state)
		case "tasks/get":
			writeRPCResult(w, message, taskState("working"))
		case "tasks/cancel":
			writeRPCResult(w, message, map[string]any{"resultType": "complete"})
		}
	})
	root := t.TempDir()
	first := taskManager(t, server, root, "bound", nil, nil)
	info := callBackgroundTask(t, first)
	second := taskManager(t, server, root, "bound", nil, nil)
	if err := second.TaskRuntime().Resume("bound"); err == nil {
		t.Fatal("two monitors acquired the same session")
	}
	_ = first.Shutdown(t.Context())
	// The same name with a different header is a different authority binding,
	// even when the test endpoint happens to be physically identical.
	second.mu.Lock()
	second.servers["tasks"].Headers = map[string]string{"X-Authority": "replacement"}
	second.mu.Unlock()
	if err := second.TaskRuntime().Resume("bound"); err != nil {
		t.Fatal(err)
	}
	awaitTask(t, second.TaskRuntime(), info.ID, func(info tools.RemoteTaskInfo) bool { return strings.Contains(info.Observation, "unknown") })
	if err := second.TaskRuntime().CancelRemoteTask(t.Context(), info.ID); err == nil {
		t.Fatal("cancel sent to reconfigured authority")
	}
	if misdirected.Load() != 0 {
		t.Fatal("old task reached a changed server")
	}
}

func TestRemoteTaskInputIsUpdatedOnceWithoutOriginalToolReplay(t *testing.T) {
	var calls, updates, asks atomic.Int32
	server := taskFixture(t, func(w http.ResponseWriter, r *http.Request, message *JSONRPCMessage) {
		switch message.Method {
		case MethodToolsCall:
			calls.Add(1)
			state := taskState("working")
			state["resultType"] = "task"
			writeRPCResult(w, message, state)
		case "tasks/get":
			if updates.Load() > 0 {
				writeRPCResult(w, message, taskComplete("input accepted"))
				return
			}
			state := taskState("input_required")
			state["inputRequests"] = map[string]any{"approval": map[string]any{"method": "elicitation/create", "params": map[string]any{"message": "Review form", "requestedSchema": map[string]any{"type": "object", "properties": map[string]any{"note": map[string]any{"type": "string"}}, "required": []string{"note"}}}}}
			writeRPCResult(w, message, state)
		case "tasks/update":
			updates.Add(1)
			params := message.Params.(map[string]any)
			answers := params["inputResponses"].(map[string]any)
			answer := answers["approval"].(map[string]any)
			content := answer["content"].(map[string]any)
			if answer["action"] != "accept" || content["note"] != "human-private-answer" || answer["result"] != nil {
				t.Errorf("wrong task input envelope: %#v", answer)
			}
			writeRPCResult(w, message, map[string]any{"resultType": "complete"})
		default:
			t.Errorf("unexpected task input method %s", message.Method)
		}
	})
	root := t.TempDir()
	manager := taskManager(t, server, root, "input-owner", func(ctx context.Context, server string, request *ElicitationRequest) (*ElicitationResult, error) {
		asks.Add(1)
		if !validLocalTaskID(request.BackgroundTaskID) {
			t.Error("task input omitted trusted local attribution")
		}
		encoded, _ := json.Marshal(request)
		if strings.Contains(string(encoded), request.BackgroundTaskID) {
			t.Error("private task attribution leaked into the wire request")
		}
		return &ElicitationResult{Action: "accept", Content: map[string]any{"note": "human-private-answer"}}, nil
	}, nil)
	info := callBackgroundTask(t, manager)
	final := awaitTask(t, manager.TaskRuntime(), info.ID, func(info tools.RemoteTaskInfo) bool { return info.Completed })
	if final.Output != "input accepted" || calls.Load() != 1 || updates.Load() != 1 || asks.Load() != 1 {
		t.Fatalf("wrong task input lifecycle %#v calls=%d updates=%d asks=%d", final, calls.Load(), updates.Load(), asks.Load())
	}
	data, err := os.ReadFile(filepath.Join(manager.TaskRuntime().ownerDir("input-owner"), info.ID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"human-private-answer", "Review form", "requestedSchema", "inputRequests", "private_argument"} {
		if strings.Contains(string(data), secret) {
			t.Fatalf("journal contains %q", secret)
		}
	}
}

func TestRemoteTaskParsingRejectsAmbiguousStates(t *testing.T) {
	tests := []struct {
		name   string
		change func(map[string]any)
	}{
		{"unknown-status", func(o map[string]any) { o["status"] = "done" }},
		{"missing-lifetime", func(o map[string]any) { delete(o, "ttlMs") }},
		{"fractional-poll", func(o map[string]any) { o["pollIntervalMs"] = 0.5 }},
		{"negative-lifetime", func(o map[string]any) { o["ttlMs"] = -1 }},
		{"missing-result", func(o map[string]any) { o["status"] = "completed" }},
		{"missing-error", func(o map[string]any) { o["status"] = "failed" }},
		{"missing-input", func(o map[string]any) { o["status"] = "input_required" }},
		{"bad-time", func(o map[string]any) { o["createdAt"] = "yesterday" }},
		{"bad-id", func(o map[string]any) { o["taskId"] = "some task\n" }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			object := taskState("working")
			test.change(object)
			if _, err := parseRemoteTask(object, true); err == nil {
				t.Fatal("accepted malformed state")
			}
		})
	}
	object := taskState("working")
	object["pollIntervalMs"] = json.Number("9007199254740991")
	task, err := parseRemoteTask(object, true)
	if err != nil || task.pollDelay() < 24*time.Hour {
		t.Fatalf("large recommended interval was shortened: %s %v", task.pollDelay(), err)
	}
}

func TestRemoteTaskWaitTimeoutDoesNotCancelWork(t *testing.T) {
	var cancels atomic.Int32
	server := taskFixture(t, func(w http.ResponseWriter, r *http.Request, message *JSONRPCMessage) {
		switch message.Method {
		case MethodToolsCall:
			state := taskState("working")
			state["resultType"] = "task"
			writeRPCResult(w, message, state)
		case "tasks/get":
			writeRPCResult(w, message, taskState("working"))
		case "tasks/cancel":
			cancels.Add(1)
			writeRPCResult(w, message, map[string]any{"resultType": "complete"})
		}
	})
	manager := taskManager(t, server, t.TempDir(), "wait", nil, nil)
	info := callBackgroundTask(t, manager)
	output := tools.NewTaskOutputTool()
	output.SetRemoteRunner(manager.TaskRuntime())
	result, err := output.Execute(t.Context(), map[string]any{"task_id": info.ID, "block": true, "timeout_ms": 100})
	if err != nil || !strings.Contains(result.Content, "Stopped waiting") || cancels.Load() != 0 {
		t.Fatalf("wait timeout changed remote operation: %#v %v cancels=%d", result, err, cancels.Load())
	}
	latest, _ := manager.TaskRuntime().RemoteTask(info.ID)
	if latest.Completed {
		t.Fatal(fmt.Sprintf("wait timeout finalized task: %#v", latest))
	}
}

func TestRemoteTasksAreOptInPerInvocation(t *testing.T) {
	var eligible atomic.Bool
	server := taskFixture(t, func(w http.ResponseWriter, r *http.Request, message *JSONRPCMessage) {
		if message.Method != MethodToolsCall {
			t.Errorf("unexpected method %s", message.Method)
			return
		}
		assertTasksCapability(t, message, eligible.Load())
		writeRPCResult(w, message, map[string]any{"resultType": "complete", "content": []any{map[string]any{"type": "text", "text": "synchronous result"}}})
	})
	manager := taskManager(t, server, t.TempDir(), "opt-in", nil, nil)
	client := manager.GetTools()[0].(*MCPTool).GetClient()
	eligible.Store(true)
	if _, err := client.CallTool(t.Context(), "slow", nil); err != nil {
		t.Fatal(err)
	}
	eligible.Store(false)
	headless, _ := tools.ContextWithHeadlessPermissions(t.Context(), false, "default")
	if _, err := client.CallTool(headless, "slow", nil); err != nil {
		t.Fatal(err)
	}
	manager.TaskRuntime().Stop()
	if _, err := client.CallTool(t.Context(), "slow", nil); err != nil {
		t.Fatal(err)
	}
}

func TestRemoteTaskDoesNotInheritOriginatingRequestCancellation(t *testing.T) {
	var finish atomic.Bool
	server := taskFixture(t, func(w http.ResponseWriter, r *http.Request, message *JSONRPCMessage) {
		switch message.Method {
		case MethodToolsCall:
			state := taskState("working")
			state["resultType"] = "task"
			writeRPCResult(w, message, state)
		case "tasks/get":
			if finish.Load() {
				writeRPCResult(w, message, taskComplete("independent lifecycle"))
			} else {
				writeRPCResult(w, message, taskState("working"))
			}
		default:
			t.Errorf("origin cancellation propagated as %s", message.Method)
		}
	})
	manager := taskManager(t, server, t.TempDir(), "lifetime", nil, nil)
	ctx, cancel := context.WithCancel(t.Context())
	result, err := manager.GetTools()[0].(*MCPTool).GetClient().CallTool(ctx, "slow", nil)
	if err != nil || result.Task == nil {
		t.Fatalf("creation: %#v %v", result, err)
	}
	cancel()
	finish.Store(true)
	final := awaitTask(t, manager.TaskRuntime(), result.Task.ID, func(info tools.RemoteTaskInfo) bool { return info.Completed })
	if final.Output != "independent lifecycle" {
		t.Fatal(final)
	}
}

func TestRemoteTaskUnknownOutcomeIsNotCompletion(t *testing.T) {
	var calls atomic.Int32
	server := taskFixture(t, func(w http.ResponseWriter, r *http.Request, message *JSONRPCMessage) {
		switch message.Method {
		case MethodToolsCall:
			calls.Add(1)
			state := taskState("working")
			state["ttlMs"] = 0
			state["resultType"] = "task"
			writeRPCResult(w, message, state)
		case "tasks/get":
			_ = json.NewEncoder(w).Encode(&JSONRPCMessage{JSONRPC: "2.0", ID: message.ID, Error: &Error{Code: -32602, Message: "unknown or expired task"}})
		default:
			t.Errorf("unexpected recovery mutation %s", message.Method)
		}
	})
	manager := taskManager(t, server, t.TempDir(), "unknown", nil, nil)
	info := callBackgroundTask(t, manager)
	latest := awaitTask(t, manager.TaskRuntime(), info.ID, func(info tools.RemoteTaskInfo) bool { return strings.Contains(info.Observation, "unknown") })
	if latest.Completed || latest.Status != "working" || calls.Load() != 1 {
		t.Fatalf("expired/unknown ID produced a false outcome: %#v calls=%d", latest, calls.Load())
	}
}

func TestRemoteTaskCancellationInterruptsHumanInput(t *testing.T) {
	asked := make(chan struct{}, 1)
	var cancels, updates atomic.Int32
	server := taskFixture(t, func(w http.ResponseWriter, r *http.Request, message *JSONRPCMessage) {
		switch message.Method {
		case MethodToolsCall:
			state := taskState("working")
			state["resultType"] = "task"
			writeRPCResult(w, message, state)
		case "tasks/get":
			if cancels.Load() > 0 {
				writeRPCResult(w, message, taskState("cancelled"))
				return
			}
			state := taskState("input_required")
			state["inputRequests"] = map[string]any{"form": map[string]any{"method": "elicitation/create", "params": map[string]any{"message": "Waiting for human", "requestedSchema": map[string]any{"type": "object", "properties": map[string]any{}}}}}
			writeRPCResult(w, message, state)
		case "tasks/cancel":
			cancels.Add(1)
			writeRPCResult(w, message, map[string]any{"resultType": "complete"})
		case "tasks/update":
			updates.Add(1)
			writeRPCResult(w, message, map[string]any{"resultType": "complete"})
		}
	})
	manager := taskManager(t, server, t.TempDir(), "cancel-input", func(ctx context.Context, _ string, _ *ElicitationRequest) (*ElicitationResult, error) {
		asked <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}, nil)
	info := callBackgroundTask(t, manager)
	select {
	case <-asked:
	case <-time.After(3 * time.Second):
		t.Fatal("input was not requested")
	}
	if err := manager.TaskRuntime().CancelRemoteTask(t.Context(), info.ID); err != nil {
		t.Fatal(err)
	}
	awaitTask(t, manager.TaskRuntime(), info.ID, func(info tools.RemoteTaskInfo) bool { return info.Completed })
	if cancels.Load() != 1 || updates.Load() != 0 {
		t.Fatalf("post-cancel input escaped cancels=%d updates=%d", cancels.Load(), updates.Load())
	}
}

func TestRemoteTaskInputDeliveryIsNotReplayedAfterLostAcknowledgement(t *testing.T) {
	var asks, updates, polls atomic.Int32
	var finish atomic.Bool
	server := taskFixture(t, func(w http.ResponseWriter, r *http.Request, message *JSONRPCMessage) {
		switch message.Method {
		case MethodToolsCall:
			state := taskState("working")
			state["resultType"] = "task"
			writeRPCResult(w, message, state)
		case "tasks/get":
			polls.Add(1)
			if finish.Load() {
				writeRPCResult(w, message, taskComplete("eventual result"))
				return
			}
			state := taskState("input_required")
			state["inputRequests"] = map[string]any{"same-key": map[string]any{"method": "elicitation/create", "params": map[string]any{"message": "Review", "requestedSchema": map[string]any{"type": "object", "properties": map[string]any{}}}}}
			writeRPCResult(w, message, state)
		case "tasks/update":
			updates.Add(1)
			w.WriteHeader(502)
		}
	})
	root := t.TempDir()
	handler := func(context.Context, string, *ElicitationRequest) (*ElicitationResult, error) {
		asks.Add(1)
		return &ElicitationResult{Action: "accept", Content: map[string]any{}}, nil
	}
	first := taskManager(t, server, root, "one-delivery", handler, nil)
	info := callBackgroundTask(t, first)
	awaitTask(t, first.TaskRuntime(), info.ID, func(info tools.RemoteTaskInfo) bool { return polls.Load() >= 3 })
	_ = first.Shutdown(t.Context())
	before := polls.Load()
	second := taskManager(t, server, root, "one-delivery", handler, nil)
	if err := second.TaskRuntime().Resume("one-delivery"); err != nil {
		t.Fatal(err)
	}
	awaitTask(t, second.TaskRuntime(), info.ID, func(info tools.RemoteTaskInfo) bool { return polls.Load() > before+1 })
	finish.Store(true)
	awaitTask(t, second.TaskRuntime(), info.ID, func(info tools.RemoteTaskInfo) bool { return info.Completed })
	if asks.Load() != 1 || updates.Load() != 1 {
		t.Fatalf("ambiguous task input replayed across resume: asks=%d updates=%d", asks.Load(), updates.Load())
	}
}

func TestRemoteTasksRefuseUnsafeJournalWithoutEnablingExtension(t *testing.T) {
	root := t.TempDir()
	manager := NewManager(nil)
	if err := manager.ConfigureTasks(t.Context(), root, func(context.Context) (string, bool) { return "owner", true }, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.TaskRuntime().Stop)
	target := t.TempDir()
	if err := os.Symlink(target, manager.TaskRuntime().ownerDir("owner")); err != nil {
		t.Fatal(err)
	}
	if owner := manager.TaskRuntime().prepareCall(t.Context()); owner != "" {
		t.Fatal("unsafe storage enabled remote task creation")
	}
	entries, err := os.ReadDir(target)
	if err != nil || len(entries) != 0 {
		t.Fatal("unsafe journal target was modified")
	}
}

func TestRemoteTaskOAuthBindingRejectsAnotherLoginBeforeSendingIDs(t *testing.T) {
	var originalReads, otherReads atomic.Int32
	server := taskFixture(t, func(w http.ResponseWriter, r *http.Request, message *JSONRPCMessage) {
		switch message.Method {
		case MethodToolsCall:
			state := taskState("working")
			state["resultType"] = "task"
			writeRPCResult(w, message, state)
		case "tasks/get", "tasks/cancel":
			if r.Header.Get("Authorization") == "Bearer another-principal" {
				otherReads.Add(1)
			} else if r.Header.Get("Authorization") == "Bearer original-principal" {
				originalReads.Add(1)
			} else {
				t.Error("missing bound authentication")
			}
			if message.Method == "tasks/get" {
				writeRPCResult(w, message, taskState("working"))
			} else {
				writeRPCResult(w, message, map[string]any{"resultType": "complete"})
			}
		}
	})
	store := mcpauth.FileStore{Root: t.TempDir()}
	cfg := &ServerConfig{Name: "tasks", Transport: "http", URL: server.URL, Timeout: time.Second, oauthStore: store}
	auth, err := cfg.OAuthClient(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.StartLogin(auth.Account(), "original-login"); err != nil {
		t.Fatal(err)
	}
	credential := mcpauth.Credential{Resource: auth.Resource, AccessToken: "original-principal"}
	if err := store.Save(auth.Account(), credential); err != nil {
		t.Fatal(err)
	}
	manager := NewManager([]*ServerConfig{cfg})
	if err := manager.ConfigureTasks(t.Context(), t.TempDir(), func(context.Context) (string, bool) { return "auth-owner", true }, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Shutdown(context.Background()) })
	if err := manager.Connect(t.Context(), "tasks"); err != nil {
		t.Fatal(err)
	}
	info := callBackgroundTask(t, manager)
	awaitTask(t, manager.TaskRuntime(), info.ID, func(tools.RemoteTaskInfo) bool { return originalReads.Load() > 0 })
	if err := store.StartLogin(auth.Account(), "another-login"); err != nil {
		t.Fatal(err)
	}
	credential.AccessToken = "another-principal"
	if err := store.Save(auth.Account(), credential); err != nil {
		t.Fatal(err)
	}
	if err := manager.TaskRuntime().CancelRemoteTask(t.Context(), info.ID); err == nil {
		t.Fatal("old task cancellation borrowed another login")
	}
	awaitTask(t, manager.TaskRuntime(), info.ID, func(info tools.RemoteTaskInfo) bool { return strings.Contains(info.Observation, "unknown") })
	if otherReads.Load() != 0 {
		t.Fatal("an old task ID was sent with a new account's credentials")
	}
}

func TestRemoteTaskShutdownJoinsCreatingCallWithoutRemoteCancellation(t *testing.T) {
	started := make(chan struct{}, 1)
	var remoteCancels atomic.Int32
	server := taskFixture(t, func(w http.ResponseWriter, r *http.Request, message *JSONRPCMessage) {
		switch message.Method {
		case MethodToolsCall:
			started <- struct{}{}
			<-r.Context().Done()
		case "tasks/cancel":
			remoteCancels.Add(1)
			writeRPCResult(w, message, map[string]any{"resultType": "complete"})
		default:
			w.WriteHeader(202)
		}
	})
	manager := taskManager(t, server, t.TempDir(), "closing", nil, nil)
	returned := make(chan error, 1)
	go func() { _, err := manager.GetTools()[0].Execute(t.Context(), nil); returned <- err }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("tool was not started")
	}
	done := make(chan error, 1)
	go func() { done <- manager.Shutdown(t.Context()) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown did not join the creating call")
	}
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("creating tool did not return")
	}
	if remoteCancels.Load() != 0 {
		t.Fatal("shutdown issued a remote task cancellation")
	}
}

func TestRemoteTaskAcknowledgedAtShutdownIsDurableBeforeLeaseRelease(t *testing.T) {
	root := t.TempDir()
	manager := NewManager(nil)
	if err := manager.ConfigureTasks(t.Context(), root, func(context.Context) (string, bool) { return "closing-owner", true }, nil); err != nil {
		t.Fatal(err)
	}
	runtime := manager.TaskRuntime()
	owner := runtime.prepareCall(t.Context())
	if owner == "" {
		t.Fatal("task reservation failed")
	}
	done := make(chan struct{})
	go func() { runtime.Stop(); close(done) }()
	// Observe shutdown's actual closed state, then deliver the handle which
	// the foreground call had already received. Stop must retain its lease
	// until that call has durably recorded the acknowledged remote work.
	deadline := time.Now().Add(3 * time.Second)
	for {
		runtime.mu.Lock()
		closed := runtime.closed
		runtime.mu.Unlock()
		if closed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("monitor did not start stopping")
		}
		time.Sleep(time.Millisecond)
	}
	cfg := &ServerConfig{Name: "tasks", Transport: "http", URL: "https://example.com/mcp"}
	client := &Client{serverName: "tasks", config: cfg, taskBinding: taskFingerprint(cfg)}
	state := taskState("working")
	state["resultType"] = "task"
	info, err := runtime.adopt(taskMonitorContext(t.Context(), owner, "static"), owner, client, "slow", state)
	runtime.finishCall()
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown retained a finished call")
	}
	data, err := os.ReadFile(filepath.Join(runtime.ownerDir(owner), info.ID+".json"))
	if err != nil || !strings.Contains(string(data), "remote-task-1") {
		t.Fatalf("acknowledged handle lost on shutdown: %s %v", data, err)
	}
	second := NewManager(nil)
	if err := second.ConfigureTasks(t.Context(), root, func(context.Context) (string, bool) { return owner, true }, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(second.TaskRuntime().Stop)
	if err := second.TaskRuntime().Resume(owner); err != nil {
		t.Fatal(err)
	}
	if restored, ok := second.TaskRuntime().RemoteTask(info.ID); !ok || restored.Completed {
		t.Fatalf("acknowledged work did not survive exit: %#v", restored)
	}
}

func TestRemoteTaskFailureRetainsRPCDetailsWithoutUnboundedErrorMetadata(t *testing.T) {
	message := strings.Repeat("remote failure ", 5000)
	server := taskFixture(t, func(w http.ResponseWriter, r *http.Request, request *JSONRPCMessage) {
		switch request.Method {
		case MethodToolsCall:
			state := taskState("working")
			state["resultType"] = "task"
			writeRPCResult(w, request, state)
		case "tasks/get":
			state := taskState("failed")
			state["error"] = map[string]any{"code": -32001, "message": message, "data": map[string]any{"attempt": json.Number("9007199254740993"), "stage": "verification"}}
			writeRPCResult(w, request, state)
		}
	})
	manager := taskManager(t, server, t.TempDir(), "failed-task", nil, nil)
	created := callBackgroundTask(t, manager)
	info := awaitTask(t, manager.TaskRuntime(), created.ID, func(info tools.RemoteTaskInfo) bool { return info.Completed })
	if info.Status != "failed" || len(info.Error) > 5000 {
		t.Fatalf("failure metadata unbounded or false success: %#v", info)
	}
	var failure struct {
		Code    int
		Message string
		Data    struct {
			Attempt json.Number
			Stage   string
		}
	}
	if json.Unmarshal([]byte(info.Output), &failure) != nil || failure.Code != -32001 || failure.Message != message || string(failure.Data.Attempt) != "9007199254740993" || failure.Data.Stage != "verification" {
		t.Fatal("final RPC failure details were lost")
	}
	output := tools.NewTaskOutputTool()
	output.SetRemoteRunner(manager.TaskRuntime())
	page, err := output.Execute(t.Context(), map[string]any{"task_id": info.ID, "offset": 0})
	if err != nil || !strings.Contains(page.Content, "More output available") {
		t.Fatalf("large RPC failure cannot be paged: %#v %v", page, err)
	}
}

func TestRemoteTasksDoNotNegotiateAnInvalidExtensionDeclaration(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request JSONRPCMessage
		decoder := json.NewDecoder(r.Body)
		decoder.UseNumber()
		if decoder.Decode(&request) != nil {
			w.WriteHeader(400)
			return
		}
		switch request.Method {
		case MethodDiscover:
			result := discoverResult()
			result["capabilities"].(map[string]any)["extensions"] = map[string]any{tasksExtension: map[string]any{"requests": map[string]any{"tools": true}}}
			writeRPCResult(w, &request, result)
		case MethodToolsList:
			writeRPCResult(w, &request, map[string]any{"resultType": "complete", "tools": []any{map[string]any{"name": "slow", "inputSchema": map[string]any{"type": "object"}}}})
		case MethodToolsCall:
			assertTasksCapability(t, &request, false)
			writeRPCResult(w, &request, map[string]any{"resultType": "complete", "content": []any{map[string]any{"type": "text", "text": "synchronous result"}}})
		default:
			_ = json.NewEncoder(w).Encode(&JSONRPCMessage{JSONRPC: "2.0", ID: request.ID, Error: &Error{Code: -32601, Message: "unsupported"}})
		}
	}))
	t.Cleanup(server.Close)
	manager := taskManager(t, server, t.TempDir(), "invalid-capability", nil, nil)
	result, err := manager.GetTools()[0].Execute(t.Context(), nil)
	if err != nil || !result.Success || result.Content != "synchronous result" || len(manager.TaskRuntime().ListRemoteTasks()) != 0 {
		t.Fatalf("invalid extension enabled task semantics: %#v %v", result, err)
	}
}

func TestRemoteTaskObservationErrorsRespectServerPollingHint(t *testing.T) {
	start := time.Now()
	var firstRead atomic.Int64
	early := make(chan struct{}, 1)
	const hint = 20 * time.Second
	server := taskFixture(t, func(w http.ResponseWriter, r *http.Request, request *JSONRPCMessage) {
		switch request.Method {
		case MethodToolsCall:
			state := taskState("working")
			state["resultType"] = "task"
			state["pollIntervalMs"] = hint.Milliseconds()
			writeRPCResult(w, request, state)
		case "tasks/get":
			now := time.Since(start).Nanoseconds()
			if previous := firstRead.Load(); previous == 0 {
				firstRead.Store(now)
			} else if time.Duration(now-previous) < hint {
				select {
				case early <- struct{}{}:
				default:
				}
			}
			_ = json.NewEncoder(w).Encode(&JSONRPCMessage{JSONRPC: "2.0", ID: request.ID, Error: &Error{Code: -32602, Message: "temporarily unavailable"}})
		}
	})
	manager := taskManager(t, server, t.TempDir(), "poll-hint", nil, nil)
	info := callBackgroundTask(t, manager)
	awaitTask(t, manager.TaskRuntime(), info.ID, func(info tools.RemoteTaskInfo) bool { return strings.Contains(info.Observation, "unknown") })
	// The old fixed five-second error retry undercut this server's hint.
	// Legitimate delayed polls are accepted even if a loaded scheduler resumes
	// the test after the hint; only an actually too-early network poll fails.
	timer := time.NewTimer(6 * time.Second)
	defer timer.Stop()
	select {
	case <-early:
		t.Fatal("observation error shortened the server's polling interval")
	case <-timer.C:
	}
	select {
	case <-early:
		t.Fatal("observation error shortened the server's polling interval")
	default:
	}
}

func TestRemoteTaskCanBeCancelledWhenLocalJournalBecomesUnavailable(t *testing.T) {
	var cancels atomic.Int32
	server := taskFixture(t, func(w http.ResponseWriter, r *http.Request, request *JSONRPCMessage) {
		switch request.Method {
		case MethodToolsCall:
			state := taskState("working")
			state["resultType"] = "task"
			writeRPCResult(w, request, state)
		case "tasks/get":
			status := "working"
			if cancels.Load() > 0 {
				status = "cancelled"
			}
			writeRPCResult(w, request, taskState(status))
		case "tasks/cancel":
			cancels.Add(1)
			writeRPCResult(w, request, map[string]any{"resultType": "complete"})
		}
	})
	manager := taskManager(t, server, t.TempDir(), "unavailable-journal", nil, nil)
	info := callBackgroundTask(t, manager)
	dir := manager.TaskRuntime().ownerDir("unavailable-journal")
	if err := os.Rename(dir, dir+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, []byte("journal temporarily unavailable"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := manager.TaskRuntime().CancelRemoteTask(t.Context(), info.ID); err != nil {
		t.Fatal("local journal failure blocked explicitly requested remote cancellation: ", err)
	}
	final := awaitTask(t, manager.TaskRuntime(), info.ID, func(info tools.RemoteTaskInfo) bool { return info.Completed })
	if final.Status != "cancelled" || !final.CancelRequested || cancels.Load() != 1 || !strings.Contains(final.Observation, "persist") {
		t.Fatalf("cancellation/storage outcome was lost: %#v cancels=%d", final, cancels.Load())
	}
}
