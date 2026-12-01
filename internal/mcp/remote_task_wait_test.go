package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gokin/internal/tools"
)

func TestRemoteTaskForegroundPolicy(t *testing.T) {
	for _, test := range []struct {
		name, native, compatibility string
		wait, invalid               bool
	}{
		{name: "default background"},
		{name: "native foreground", native: "foreground", wait: true},
		{name: "compatibility zero", compatibility: "0", wait: true},
		{name: "native overrides compatibility", native: "background", compatibility: "0"},
		{name: "ordinary threshold does not delay server task", compatibility: "2000"},
		{name: "invalid native mode", native: "sometimes", invalid: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("GOKIN_MCP_TASK_MODE", test.native)
			t.Setenv("CLAUDE_CODE_MCP_AUTO_BACKGROUND_MS", test.compatibility)
			t.Setenv("CLAUDE_CODE_DISABLE_BACKGROUND_TASKS", "1")
			wait, err := taskWaitPolicyFromEnvironment()
			if wait != test.wait || (err != nil) != test.invalid {
				t.Fatalf("wait=%t err=%v", wait, err)
			}
		})
	}
}

type foregroundToolReply struct {
	result tools.ToolResult
	err    error
}

func startForegroundTool(ctx context.Context, manager *Manager) <-chan foregroundToolReply {
	ready := make(chan foregroundToolReply, 1)
	go func() {
		result, err := manager.GetTools()[0].Execute(ctx, map[string]any{})
		ready <- foregroundToolReply{result, err}
	}()
	return ready
}

func foregroundReply(t *testing.T, replies <-chan foregroundToolReply) foregroundToolReply {
	t.Helper()
	select {
	case reply := <-replies:
		return reply
	case <-time.After(5 * time.Second):
		t.Fatal("foreground tool did not return")
		return foregroundToolReply{}
	}
}

func TestRemoteTaskForegroundDeliversFinalStructuredResultOnce(t *testing.T) {
	t.Setenv("GOKIN_MCP_TASK_MODE", "foreground")
	var calls, notices atomic.Int32
	var finish atomic.Bool
	polled := make(chan struct{}, 1)
	server := taskFixture(t, func(w http.ResponseWriter, r *http.Request, message *JSONRPCMessage) {
		switch message.Method {
		case MethodToolsCall:
			calls.Add(1)
			state := taskState("working")
			state["resultType"] = "task"
			writeRPCResult(w, message, state)
		case "tasks/get":
			select {
			case polled <- struct{}{}:
			default:
			}
			if finish.Load() {
				state := taskComplete("finished")
				state["result"].(map[string]any)["structuredContent"] = map[string]any{"exact": json.Number("9007199254740993")}
				writeRPCResult(w, message, state)
			} else {
				writeRPCResult(w, message, taskState("working"))
			}
		default:
			t.Errorf("unexpected method %s", message.Method)
		}
	})
	manager := taskManager(t, server, t.TempDir(), "foreground-owner", nil, func(tools.RemoteTaskInfo) { notices.Add(1) })
	// The configured policy is immutable even if the environment later changes.
	t.Setenv("GOKIN_MCP_TASK_MODE", "background")
	replies := startForegroundTool(t.Context(), manager)
	select {
	case <-polled:
	case <-time.After(4 * time.Second):
		t.Fatal("task was not polled")
	}
	select {
	case reply := <-replies:
		t.Fatalf("returned before completion: %#v", reply)
	default:
	}
	finish.Store(true)
	reply := foregroundReply(t, replies)
	if reply.err != nil || !reply.result.Success || !strings.Contains(reply.result.Content, "finished") || !strings.Contains(reply.result.Content, "9007199254740993") {
		t.Fatalf("missing final result: %#v", reply)
	}
	data := reply.result.Data.(map[string]any)
	structured := data["structured_content"].(map[string]any)
	if structured["exact"] != json.Number("9007199254740993") || calls.Load() != 1 || notices.Load() != 0 {
		t.Fatalf("result or delivery mismatch: %#v, calls=%d notices=%d", structured, calls.Load(), notices.Load())
	}
	infos := manager.TaskRuntime().ListRemoteTasks()
	if len(infos) != 1 || !infos[0].Completed {
		t.Fatalf("lost retained task: %#v", infos)
	}
}

func TestRemoteTaskForegroundInterruptionCancelsWithFreshAuthority(t *testing.T) {
	for _, scenario := range []string{"cancel", "deadline", "authority changed", "shutdown"} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv("GOKIN_MCP_TASK_MODE", "foreground")
			var calls, cancels, notices atomic.Int32
			var finish atomic.Bool
			polled := make(chan struct{}, 1)
			server := taskFixture(t, func(w http.ResponseWriter, r *http.Request, message *JSONRPCMessage) {
				switch message.Method {
				case MethodToolsCall:
					calls.Add(1)
					state := taskState("working")
					state["resultType"] = "task"
					writeRPCResult(w, message, state)
				case "tasks/get":
					select {
					case polled <- struct{}{}:
					default:
					}
					if finish.Load() {
						writeRPCResult(w, message, taskState("cancelled"))
					} else {
						writeRPCResult(w, message, taskState("working"))
					}
				case "tasks/cancel":
					cancels.Add(1)
					if r.Context().Err() != nil {
						t.Error("cancel inherited expired context")
					}
					writeRPCResult(w, message, map[string]any{"resultType": "complete"})
				default:
					t.Errorf("unexpected method %s", message.Method)
				}
			})
			manager := taskManager(t, server, t.TempDir(), "interrupted-owner", nil, func(tools.RemoteTaskInfo) { notices.Add(1) })
			ctx, cancel := context.WithCancel(t.Context())
			if scenario == "deadline" {
				cancel()
				ctx, cancel = context.WithTimeout(t.Context(), 750*time.Millisecond)
			}
			defer cancel()
			replies := startForegroundTool(ctx, manager)
			select {
			case <-polled:
			case <-time.After(4 * time.Second):
				t.Fatal("task was not polled")
			}
			if scenario == "authority changed" {
				manager.mu.Lock()
				copy := *manager.servers["tasks"]
				copy.URL += "/replacement"
				manager.servers["tasks"] = &copy
				manager.mu.Unlock()
			}
			if scenario == "shutdown" {
				if err := manager.Shutdown(t.Context()); err != nil {
					t.Fatal(err)
				}
			} else if scenario != "deadline" {
				cancel()
			}
			reply := foregroundReply(t, replies)
			infos := manager.TaskRuntime().ListRemoteTasks()
			if len(infos) != 1 || infos[0].Completed || reply.result.Success || !strings.Contains(reply.result.Error, infos[0].ID) || !strings.Contains(reply.result.Error, "do not repeat") {
				t.Fatalf("lost task or claimed completion: %#v %#v", reply, infos)
			}
			wantCancel := int32(1)
			if scenario == "authority changed" || scenario == "shutdown" {
				wantCancel = 0
			}
			if calls.Load() != 1 || cancels.Load() != wantCancel {
				t.Fatalf("calls=%d cancels=%d", calls.Load(), cancels.Load())
			}
			if scenario == "authority changed" || scenario == "shutdown" {
				return
			}
			if !infos[0].CancelRequested {
				t.Fatal("missing cooperative cancellation intent")
			}
			finish.Store(true)
			awaitTask(t, manager.TaskRuntime(), infos[0].ID, func(info tools.RemoteTaskInfo) bool { return info.Completed })
			// Fence delivery through the observation lock before checking it.
			deadline := time.Now().Add(time.Second)
			for notices.Load() == 0 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if notices.Load() != 1 {
				t.Fatalf("completion notices=%d", notices.Load())
			}
		})
	}
}

func TestRemoteTaskForegroundFailureRetainsDetails(t *testing.T) {
	for _, status := range []string{"failed", "cancelled", "tool error"} {
		t.Run(status, func(t *testing.T) {
			t.Setenv("GOKIN_MCP_TASK_MODE", "foreground")
			server := taskFixture(t, func(w http.ResponseWriter, r *http.Request, message *JSONRPCMessage) {
				if message.Method == MethodToolsCall {
					state := taskState("working")
					state["resultType"] = "task"
					writeRPCResult(w, message, state)
					return
				}
				state := taskState(status)
				if status == "failed" {
					state["error"] = map[string]any{"code": -32603, "message": "service failed", "data": map[string]any{"details": "retained"}}
				}
				if status == "tool error" {
					state = taskComplete("operation failed")
					state["result"].(map[string]any)["isError"] = true
				}
				writeRPCResult(w, message, state)
			})
			manager := taskManager(t, server, t.TempDir(), "failure-owner", nil, nil)
			reply := foregroundReply(t, startForegroundTool(t.Context(), manager))
			if reply.err != nil || reply.result.Success {
				t.Fatalf("failure claimed success: %#v", reply)
			}
			infos := manager.TaskRuntime().ListRemoteTasks()
			if len(infos) != 1 || !infos[0].Completed {
				t.Fatalf("missing terminal state: %#v", infos)
			}
			if status == "failed" {
				info, _ := manager.TaskRuntime().RemoteTask(infos[0].ID)
				if !strings.Contains(info.Output, "retained") {
					t.Fatalf("lost failure details: %#v", info)
				}
			}
		})
	}
}

func TestRemoteTaskLatestStatusMessageReplacesAndClears(t *testing.T) {
	state, err := parseRemoteTask(taskState("working"), false)
	if err != nil {
		t.Fatal(err)
	}
	id := "mcp_00000000-0000-0000-0000-000000000001"
	runtime := &TaskRuntime{root: t.TempDir(), tasks: map[string]*remoteTaskRecord{id: {
		Owner: "status-owner", State: state, Info: tools.RemoteTaskInfo{ID: id, Status: "working"},
	}}}
	state.StatusMessage = "Compiling 40 of 212 files"
	_, info, err := runtime.observeTaskState(id, state, 1)
	if err != nil || info.StatusMessage != state.StatusMessage || !strings.Contains(tools.RemoteTaskResult(info).Content, state.StatusMessage) {
		t.Fatalf("missing server progress: %#v %v", info, err)
	}
	state.StatusMessage = ""
	_, info, err = runtime.observeTaskState(id, state, 2)
	if err != nil || info.StatusMessage != "" || runtime.ListRemoteTasks()[0].StatusMessage != "" {
		t.Fatalf("stale status message: %#v %v", info, err)
	}
}

func TestMCPStructuredOnlyToolResultPreservesExactNumbers(t *testing.T) {
	t.Setenv("GOKIN_MCP_TASK_MODE", "background")
	for _, isError := range []bool{false, true} {
		server := taskFixture(t, func(w http.ResponseWriter, r *http.Request, message *JSONRPCMessage) {
			if message.Method != MethodToolsCall {
				t.Errorf("unexpected method %s", message.Method)
			}
			writeRPCResult(w, message, map[string]any{
				"resultType": "complete", "content": []any{}, "isError": isError,
				"structuredContent": map[string]any{"exact": json.Number("9007199254740993")},
			})
		})
		manager := taskManager(t, server, t.TempDir(), "structured-owner", nil, nil)
		result, err := manager.GetTools()[0].Execute(t.Context(), map[string]any{})
		if err != nil || result.Success == isError {
			t.Fatalf("unexpected status: %#v %v", result, err)
		}
		text := result.Content
		if isError {
			text = result.Error
		}
		if text != `{"exact":9007199254740993}` {
			t.Fatalf("lost structured output: %#v", result)
		}
	}
}
