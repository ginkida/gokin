package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Explicit opt-in, just like the server SDK acceptance test. The Node fixture
// validates actual Gokin requests and its responses with the official released
// Tasks V2 schemas. Its synthetic receiver is ours, not a real remote service.
func TestReferenceTasksExtensionV2Compatibility(t *testing.T) {
	root := os.Getenv("GOKIN_MCP_REFERENCE_SDK")
	if root == "" {
		t.Skip("set GOKIN_MCP_REFERENCE_SDK to a prefix containing @modelcontextprotocol/ext-tasks 0.2.x")
	}
	data, err := os.ReadFile(filepath.Join(root, "node_modules", "@modelcontextprotocol", "ext-tasks", "package.json"))
	if err != nil {
		t.Fatal("install @modelcontextprotocol/ext-tasks into the reference SDK prefix: ", err)
	}
	var pkg struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(data, &pkg) != nil {
		t.Fatal("invalid reference Tasks package")
	}
	t.Logf("Official @modelcontextprotocol/ext-tasks %s, released V2 schemas", pkg.Version)
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}
	script, err := filepath.Abs(filepath.Join("testdata", "reference_tasks_v2.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"http", "stdio"} {
		t.Run(mode, func(t *testing.T) { runReferenceTasksTransport(t, root, node, script, mode) })
	}
}

func runReferenceTasksTransport(t *testing.T, root, node, script, mode string) {
	t.Helper()
	t.Setenv("MCP_PROTOCOL_NEGOTIATION", "")
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cfg := &ServerConfig{Name: "reference-tasks", Transport: "stdio", Command: node, Args: []string{script, "stdio"}, Env: map[string]string{"GOKIN_MCP_REFERENCE_SDK": root}, Timeout: 5 * time.Second}
	if mode == "http" {
		processCtx, stop := context.WithCancel(ctx)
		command := exec.CommandContext(processCtx, node, script)
		command.Env = append(os.Environ(), "GOKIN_MCP_REFERENCE_SDK="+root)
		command.Stderr = os.Stderr
		stdout, err := command.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := command.Start(); err != nil {
			stop()
			t.Fatal(err)
		}
		t.Cleanup(func() { stop(); _ = command.Wait() })
		address := make(chan string, 1)
		go func() { line, _ := bufio.NewReader(stdout).ReadString('\n'); address <- strings.TrimSpace(line) }()
		var url string
		select {
		case url = <-address:
		case <-ctx.Done():
			t.Fatal("reference Tasks server did not start")
		}
		if !strings.HasPrefix(url, "http://127.0.0.1:") {
			t.Fatal("invalid reference Tasks address")
		}
		cfg = &ServerConfig{Name: "reference-tasks", Transport: "http", URL: url, Timeout: 5 * time.Second}
	}
	manager := NewManager([]*ServerConfig{cfg})
	t.Cleanup(func() { _ = manager.Shutdown(context.Background()) })
	var prompts atomic.Int32
	manager.SetElicitationHandler(func(context.Context, string, *ElicitationRequest) (*ElicitationResult, error) {
		prompts.Add(1)
		return &ElicitationResult{Action: "accept", Content: map[string]any{"approved": true}}, nil
	})
	if err := manager.ConfigureTasks(ctx, t.TempDir(), func(context.Context) (string, bool) { return "reference-task-session", true }, nil); err != nil {
		t.Fatal(err)
	}
	if err := manager.Connect(ctx, "reference-tasks"); err != nil {
		t.Fatal(err)
	}
	client := manager.GetTools()[0].(*MCPTool).GetClient()
	created, err := client.CallTool(ctx, "background", map[string]any{"mode": "complete"})
	if err != nil || created.Task == nil || created.Task.Completed {
		t.Fatalf("task creation: %#v %v", created, err)
	}
	result, err := manager.TaskRuntime().WaitRemoteTask(ctx, created.Task.ID)
	if err != nil || result.Status != "completed" {
		t.Fatalf("task result: %#v %v", result, err)
	}
	var receipt struct{ Executions, Updates, Calls int }
	if json.Unmarshal([]byte(result.Output), &receipt) != nil || receipt.Executions != 1 || receipt.Updates != 1 || receipt.Calls != 1 || prompts.Load() != 1 {
		t.Fatalf("reference task replayed or lost input: %s prompts=%d", result.Output, prompts.Load())
	}
	created, err = client.CallTool(ctx, "background", map[string]any{"mode": "cancel"})
	if err != nil || created.Task == nil {
		t.Fatalf("cancellable task creation: %#v %v", created, err)
	}
	if err := manager.TaskRuntime().CancelRemoteTask(ctx, created.Task.ID); err != nil {
		t.Fatal(err)
	}
	result, err = manager.TaskRuntime().WaitRemoteTask(ctx, created.Task.ID)
	if err != nil || result.Status != "cancelled" || !result.CancelRequested {
		t.Fatalf("cooperative cancellation: %#v %v", result, err)
	}
}
