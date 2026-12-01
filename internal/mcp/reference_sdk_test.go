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

// Explicit opt-in: ordinary tests need no npm, network, model, or account.
// Install the official SDK into a temporary npm prefix, then set its path.
func TestReferenceSDKV2Compatibility(t *testing.T) {
	root := os.Getenv("GOKIN_MCP_REFERENCE_SDK")
	if root == "" {
		t.Skip("set GOKIN_MCP_REFERENCE_SDK to an npm prefix containing @modelcontextprotocol/server v2 and zod")
	}
	packageData, err := os.ReadFile(filepath.Join(root, "node_modules", "@modelcontextprotocol", "server", "package.json"))
	if err != nil {
		t.Fatal(err)
	}
	var pkg struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(packageData, &pkg) != nil || !strings.HasPrefix(pkg.Version, "2.") {
		t.Fatal("reference package is not official SDK v2")
	}
	t.Logf("Official @modelcontextprotocol/server %s", pkg.Version)
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}
	script, err := filepath.Abs(filepath.Join("testdata", "reference_sdk_v2.cjs"))
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"stdio-modern", "http-modern", "stdio-legacy"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("MCP_PROTOCOL_NEGOTIATION", "")
			if mode == "stdio-legacy" {
				t.Setenv("MCP_PROTOCOL_NEGOTIATION", "legacy")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cfg := &ServerConfig{Name: "sdk-reference", Transport: "stdio", Command: node, Args: []string{script}, Env: map[string]string{"GOKIN_MCP_REFERENCE_SDK": root}, Timeout: 5 * time.Second}
			if mode == "http-modern" {
				processCtx, stop := context.WithCancel(ctx)
				command := exec.CommandContext(processCtx, node, script, "http")
				command.Env = append(os.Environ(), "GOKIN_MCP_REFERENCE_SDK="+root)
				command.Stderr = os.Stderr
				stdout, err := command.StdoutPipe()
				if err != nil {
					stop()
					t.Fatal(err)
				}
				if err := command.Start(); err != nil {
					stop()
					t.Fatal(err)
				}
				t.Cleanup(func() { stop(); _ = command.Wait() })
				address := make(chan string, 1)
				go func() { line, _ := bufio.NewReader(stdout).ReadString('\n'); address <- strings.TrimSpace(line) }()
				select {
				case cfg.URL = <-address:
				case <-ctx.Done():
					t.Fatal("reference HTTP server did not start")
				}
				if !strings.HasPrefix(cfg.URL, "http://127.0.0.1:") {
					t.Fatal("invalid reference server address")
				}
				cfg.Transport = "http"
			}
			client, err := NewClient(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = client.Close() })
			var prompts atomic.Int32
			client.SetElicitationHandler(func(context.Context, string, *ElicitationRequest) (*ElicitationResult, error) {
				prompts.Add(1)
				return &ElicitationResult{Action: "accept", Content: map[string]any{"displayName": "SDK answer", "approved": true, "tags": []string{"alpha", "beta"}}}, nil
			})
			if err := client.Initialize(ctx); err != nil {
				t.Fatal(err)
			}
			if client.isModern() != (mode != "stdio-legacy") {
				t.Fatal("SDK negotiated the wrong era")
			}
			listed, err := client.ListTools(ctx)
			if err != nil || len(listed) != 1 || listed[0].Name != "collect-profile" {
				t.Fatalf("SDK discovery/listing: %+v, %v", listed, err)
			}
			result, err := client.CallTool(ctx, "collect-profile", map[string]any{"seed": "Hello, 世界"})
			if err != nil {
				t.Fatal(err)
			}
			if result.IsError || len(result.Content) != 1 {
				t.Fatalf("reference server rejected the call: %+v", result)
			}
			var receipt struct {
				DisplayName string `json:"displayName"`
				Seed        string `json:"seed"`
				Executions  int    `json:"executions"`
			}
			if json.Unmarshal([]byte(result.Content[0].Text), &receipt) != nil || receipt.DisplayName != "SDK answer" || receipt.Seed != "Hello, 世界" || receipt.Executions != 1 || prompts.Load() != 1 {
				t.Fatalf("reference SDK receipt mismatch: %s, prompts=%d", result.Content[0].Text, prompts.Load())
			}
		})
	}
}
