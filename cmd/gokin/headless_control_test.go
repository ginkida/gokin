package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"gokin/internal/app"
	"gokin/internal/hooks"
	"gokin/internal/mcp"
)

type sdkStreamTestRunner struct {
	run     func(context.Context, string, app.HeadlessOptions) (app.HeadlessResult, error)
	control func(context.Context, json.RawMessage) (map[string]any, error)
}

func TestSDKMCPLaunchRequiresInitializeFirst(t *testing.T) {
	for _, input := range []string{
		`{"type":"user","message":{"role":"user","content":"must not execute"}}`,
		`{"type":"control_request","request_id":"early","request":{"subtype":"mcp_status"}}`,
	} {
		runner := &sdkStreamTestRunner{
			run: func(context.Context, string, app.HeadlessOptions) (app.HeadlessResult, error) {
				t.Error("startup admitted a model turn")
				return app.HeadlessResult{}, nil
			},
			control: func(context.Context, json.RawMessage) (map[string]any, error) {
				t.Error("startup admitted a non-initialize control")
				return nil, nil
			},
		}
		err := runHeadlessInputStream(t.Context(), runner, strings.NewReader(input),
			app.HeadlessOptions{Stdout: io.Discard, SDKProtocol: true}, "fixture", &sdkMCPLaunchOptions{awaitInitialize: true})
		if err == nil || !strings.Contains(err.Error(), "must be initialize") {
			t.Fatal(err)
		}
	}
}

func TestSDKMCPReverseMessageBypassesBlockedInitialization(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	input, host := io.Pipe()
	defer input.Close()
	defer host.Close()
	output := make(sdkFrameWriter, 16)
	notified := make(chan struct{}, 1)
	runner := &sdkStreamTestRunner{control: func(ctx context.Context, data json.RawMessage) (map[string]any, error) {
		cfg, err := mcp.NewSDKServerConfig(ctx, "host", 2*time.Second)
		if err != nil {
			return nil, err
		}
		client, err := mcp.NewClient(ctx, cfg)
		if err != nil {
			return nil, err
		}
		defer client.Close()
		client.SetNotificationHandler(func(method string, _ any) {
			if method == "notifications/message" {
				notified <- struct{}{}
			}
		})
		return map[string]any{}, client.Initialize(ctx)
	}, run: func(context.Context, string, app.HeadlessOptions) (app.HeadlessResult, error) {
		t.Error("control became a model prompt")
		return app.HeadlessResult{}, nil
	}}
	done := make(chan error, 1)
	go func() {
		done <- runHeadlessInputStream(ctx, runner, input, app.HeadlessOptions{Stdout: output, SDKProtocol: true}, "fixture")
	}()
	send := func(value any) {
		t.Helper()
		if err := json.NewEncoder(host).Encode(value); err != nil {
			t.Fatal(err)
		}
	}
	next := func() map[string]any {
		t.Helper()
		select {
		case data := <-output:
			var frame map[string]any
			if err := json.Unmarshal(data, &frame); err != nil {
				t.Fatal(err)
			}
			return frame
		case <-time.After(3 * time.Second):
			t.Fatal("SDK initialization deadlocked")
			return nil
		}
	}
	send(map[string]any{"type": "control_request", "request_id": "boot", "request": map[string]any{"subtype": "initialize"}})
	frame := next()
	request := frame["request"].(map[string]any)
	message := request["message"].(map[string]any)
	if message["method"] != "initialize" {
		t.Fatal(frame)
	}
	send(map[string]any{"type": "control_request", "request_id": "notification", "request": map[string]any{"subtype": "mcp_message", "server_name": "host", "message": map[string]any{"jsonrpc": "2.0", "method": "notifications/message", "params": map[string]any{}}}})
	ack := next()
	if ack["type"] != "control_response" || ack["response"].(map[string]any)["request_id"] != "notification" {
		t.Fatal(ack)
	}
	select {
	case <-notified:
	case <-time.After(3 * time.Second):
		t.Fatal("native MCP loop did not handle notification during initialize")
	}
	send(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": frame["request_id"], "response": map[string]any{"mcp_response": map[string]any{"jsonrpc": "2.0", "id": message["id"], "result": map[string]any{"protocolVersion": mcp.ProtocolVersion, "serverInfo": map[string]any{"name": "fixture", "version": "1"}}}}}})
	initialized := next()
	if initialized["request"].(map[string]any)["message"].(map[string]any)["method"] != "notifications/initialized" {
		t.Fatal(initialized)
	}
	send(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": initialized["request_id"], "response": map[string]any{"mcp_response": map[string]any{"jsonrpc": "2.0", "id": 0, "result": map[string]any{}}}}})
	complete := next()
	if complete["response"].(map[string]any)["subtype"] != "success" {
		t.Fatal(complete)
	}
	_ = host.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("connection did not drain")
	}
}

func TestSDKMCPFailedStartupCannotRunQueuedPrompt(t *testing.T) {
	input, host := io.Pipe()
	defer input.Close()
	defer host.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started, release := make(chan struct{}), make(chan struct{})
	called := false
	runner := &sdkStreamTestRunner{control: func(ctx context.Context, _ json.RawMessage) (map[string]any, error) {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil, fmt.Errorf("fixture setup rejected")
	}, run: func(context.Context, string, app.HeadlessOptions) (app.HeadlessResult, error) {
		called = true
		return app.HeadlessResult{}, nil
	}}
	done := make(chan error, 1)
	go func() {
		done <- runHeadlessInputStream(ctx, runner, input, app.HeadlessOptions{Stdout: io.Discard, SDKProtocol: true}, "fixture")
	}()
	if _, err := io.WriteString(host, "{\"type\":\"control_request\",\"request_id\":\"boot\",\"request\":{\"subtype\":\"initialize\"}}\n"); err != nil {
		t.Fatal(err)
	}
	<-started
	if _, err := io.WriteString(host, "{\"type\":\"user\",\"prompt\":\"must not run\"}\n"); err != nil {
		t.Fatal(err)
	}
	close(release)
	select {
	case err := <-done:
		if err == nil || called {
			t.Fatal("failed setup admitted model turn", err, called)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("failed startup hung")
	}
}

func (r *sdkStreamTestRunner) RunHeadlessWithOptions(ctx context.Context, prompt string, opts app.HeadlessOptions) (app.HeadlessResult, error) {
	return r.run(ctx, prompt, opts)
}
func (r *sdkStreamTestRunner) HandleSDKControl(ctx context.Context, request json.RawMessage) (map[string]any, error) {
	return r.control(ctx, request)
}

func sdkTestReply(opts app.HeadlessOptions, text string, err error) (app.HeadlessResult, error) {
	result := app.HeadlessResult{Type: "result", Result: text, Status: "success"}
	if err != nil {
		result.Status = "cancelled"
	}
	if writeErr := json.NewEncoder(opts.Stdout).Encode(result); writeErr != nil {
		return result, writeErr
	}
	return result, err
}

func TestSDKControlsInterruptLiveTurnAndKeepSingleWriter(t *testing.T) {
	input, host := io.Pipe()
	output, sink := io.Pipe()
	t.Cleanup(func() { _ = input.Close(); _ = host.Close(); _ = output.Close(); _ = sink.Close() })
	started := make(chan struct{})
	finished := make(chan struct{})
	runner := &sdkStreamTestRunner{
		run: func(ctx context.Context, prompt string, opts app.HeadlessOptions) (app.HeadlessResult, error) {
			if prompt == "first" {
				close(started)
				<-ctx.Done()
				close(finished)
				return sdkTestReply(opts, prompt, ctx.Err())
			}
			select {
			case <-finished:
			default:
				t.Error("second turn overlapped the first writer")
			}
			return sdkTestReply(opts, prompt, nil)
		},
		control: func(context.Context, json.RawMessage) (map[string]any, error) {
			return map[string]any{"version": "fixture"}, nil
		},
	}
	frames := make(chan map[string]any, 8)
	go func() {
		decoder := json.NewDecoder(output)
		for {
			var frame map[string]any
			if decoder.Decode(&frame) != nil {
				return
			}
			frames <- frame
		}
	}()
	done := make(chan error, 1)
	go func() {
		done <- runHeadlessInputStream(t.Context(), runner, input, app.HeadlessOptions{Stdout: sink, SDKProtocol: true}, "session")
		_ = sink.Close()
	}()
	send := func(text string) {
		t.Helper()
		if _, err := io.WriteString(host, text+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	next := func() map[string]any {
		t.Helper()
		select {
		case frame := <-frames:
			return frame
		case <-time.After(5 * time.Second):
			t.Fatal("control protocol did not respond")
			return nil
		}
	}
	send(`{"type":"user","prompt":"first"}`)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first turn did not start")
	}
	send(`{"type":"control_request","request_id":"version-1","request":{"subtype":"get_binary_version"}}`)
	frame := next()
	if frame["type"] != "control_response" || frame["response"].(map[string]any)["request_id"] != "version-1" {
		t.Fatal("control blocked behind active model", frame)
	}
	send(`{"type":"user","prompt":"second","uuid":"4d465b70-e31c-4d2a-bb26-8afda6e6bf54"}`)
	send(`{"type":"control_request","request_id":"interrupt-1","request":{"subtype":"interrupt"}}`)
	_ = host.Close()
	var turns []string
	ack := next()
	response, _ := ack["response"].(map[string]any)
	receipt, _ := response["response"].(map[string]any)
	queued, _ := receipt["still_queued"].([]any)
	if ack["type"] != "control_response" || response["request_id"] != "interrupt-1" ||
		response["subtype"] != "success" || len(queued) != 1 || queued[0] != "4d465b70-e31c-4d2a-bb26-8afda6e6bf54" {
		t.Fatalf("interrupt receipt must precede the cancelled result: %v", ack)
	}
	for range 2 {
		frame := next()
		if frame["type"] == "result" {
			turns = append(turns, frame["result"].(string))
		}
	}
	if strings.Join(turns, "|") != "first|second" {
		t.Fatal("lost interrupt or FIFO turn", turns)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("EOF did not drain the connection")
	}
}

func TestSDKHooksMalformedInputClosesWaitingCallback(t *testing.T) {
	for name, record := range map[string]string{
		"duplicate JSON":     `{"type":"user","prompt":"one","prompt":"two"}`,
		"unknown type":       `{"type":"unknown"}`,
		"invalid user":       `{"type":"user","prompt":42}`,
		"invalid control ID": `{"type":"control_request","request":{"subtype":"get_binary_version"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			input, host := io.Pipe()
			defer input.Close()
			defer host.Close()
			output := make(sdkFrameWriter, 16)
			observed := make(chan []hooks.Result, 1)
			manager := hooks.NewManager(true, t.TempDir())
			runner := &sdkStreamTestRunner{run: func(ctx context.Context, prompt string, opts app.HeadlessOptions) (app.HeadlessResult, error) {
				if err := hooks.RegisterSDKHooks(ctx, manager, json.RawMessage(`{"PreToolUse":[{"onFailure":"block","hookCallbackIds":["waiting"]}]}`)); err != nil {
					return app.HeadlessResult{}, err
				}
				observed <- manager.RunPreTool(ctx, "bash", nil)
				return sdkTestReply(opts, prompt, nil)
			}}
			done := make(chan error, 1)
			go func() {
				done <- runHeadlessInputStream(ctx, runner, input, app.HeadlessOptions{Stdout: output, SDKProtocol: true}, "fixture")
			}()
			if _, err := io.WriteString(host, "{\"type\":\"user\",\"prompt\":\"first\"}\n"); err != nil {
				t.Fatal(err)
			}
			select {
			case frame := <-output:
				if !bytes.Contains(frame, []byte(`"subtype":"hook_callback"`)) {
					t.Fatalf("callback not pending: %s", frame)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("hook did not reach host")
			}
			if _, err := io.WriteString(host, record+"\n"); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("malformed input succeeded")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("malformed input left callback waiting")
			}
			results := <-observed
			if len(results) != 1 || results[0].Error == nil || results[0].BlockReason == "" {
				t.Fatal("unreachable host did not fail closed", results)
			}
		})
	}
}

func TestSDKControlCancellationAndPanicRemainCorrelated(t *testing.T) {
	input, host := io.Pipe()
	defer input.Close()
	defer host.Close()
	started := make(chan struct{})
	runner := &sdkStreamTestRunner{
		run: func(_ context.Context, prompt string, opts app.HeadlessOptions) (app.HeadlessResult, error) {
			return sdkTestReply(opts, prompt, nil)
		},
		control: func(ctx context.Context, data json.RawMessage) (map[string]any, error) {
			if strings.Contains(string(data), "panic") {
				panic("private diagnostic")
			}
			close(started)
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	var output bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- runHeadlessInputStream(t.Context(), runner, input, app.HeadlessOptions{Stdout: &output}, "session")
	}()
	_, _ = io.WriteString(host, "{\"type\":\"control_request\",\"request_id\":\"slow\",\"request\":{\"subtype\":\"slow\"}}\n")
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("control did not start")
	}
	_, _ = io.WriteString(host, "{\"type\":\"control_cancel_request\",\"request_id\":\"slow\"}\n{\"type\":\"control_request\",\"request_id\":\"panic\",\"request\":{\"subtype\":\"panic\"}}\n{\"type\":\"user\",\"prompt\":\"still usable\"}\n")
	_ = host.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled control left a blocked connection")
	}
	lines := nonEmptyLines(output.String())
	if len(lines) != 3 || strings.Contains(output.String(), "private diagnostic") {
		t.Fatal("bad control cancellation output", output.String())
	}
	for i, id := range []string{"slow", "panic"} {
		var frame map[string]any
		_ = json.Unmarshal([]byte(lines[i]), &frame)
		response := frame["response"].(map[string]any)
		if response["request_id"] != id || response["subtype"] != "error" {
			t.Fatal("uncorrelated failure", frame)
		}
	}
}

func TestSDKControlOnlyStreamAndDuplicateJSON(t *testing.T) {
	runner := &sdkStreamTestRunner{
		run: func(context.Context, string, app.HeadlessOptions) (app.HeadlessResult, error) {
			t.Fatal("control became a prompt")
			return app.HeadlessResult{}, nil
		},
		control: func(context.Context, json.RawMessage) (map[string]any, error) {
			return nil, fmt.Errorf("unsupported request")
		},
	}
	var output bytes.Buffer
	err := runHeadlessInputStream(t.Context(), runner, strings.NewReader("{\"type\":\"control_request\",\"request_id\":\"one\",\"request\":{\"subtype\":\"unknown\"}}\n"), app.HeadlessOptions{Stdout: &output}, "session")
	if err != nil || !strings.Contains(output.String(), `"request_id":"one"`) || strings.Contains(output.String(), `"type":"result"`) {
		t.Fatal("control-only stream failed", err, output.String())
	}
	output.Reset()
	err = runHeadlessInputStream(t.Context(), runner, strings.NewReader(`{"type":"control_request","request_id":"one","request_id":"two","request":{"subtype":"unknown"}}`), app.HeadlessOptions{Stdout: &output}, "session")
	if err == nil || !strings.Contains(err.Error(), "duplicate JSON key") {
		t.Fatal("ambiguous request was accepted", err, output.String())
	}
}

func TestSDKConnectionCancellationClosesBlockedInput(t *testing.T) {
	input, host := io.Pipe()
	defer input.Close()
	defer host.Close()
	ctx, cancel := context.WithCancel(t.Context())
	var output bytes.Buffer
	runner := &recordingHeadlessInputRunner{}
	done := make(chan error, 1)
	go func() {
		done <- runHeadlessInputStream(ctx, runner, input, app.HeadlessOptions{Stdout: &output}, "session")
	}()
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("lost cancellation")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("blocked reader outlived connection cancellation")
	}
	if _, err := host.Write([]byte("late\n")); err == nil {
		t.Fatal("input remained open after teardown")
	}
}

func TestSDKOutputFramesStayAtomic(t *testing.T) {
	var output bytes.Buffer
	writer := &headlessConnectionWriter{out: &output}
	var workers sync.WaitGroup
	for worker := range 8 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for index := range 50 {
				if err := writeHeadlessControl(writer, fmt.Sprintf("%d-%d", worker, index), map[string]any{"value": strings.Repeat("x", 1024)}, nil); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	workers.Wait()
	lines := nonEmptyLines(output.String())
	if len(lines) != 400 {
		t.Fatal("lost JSON frames", len(lines))
	}
	for _, line := range lines {
		if !json.Valid([]byte(line)) {
			t.Fatal("interleaved JSON frame")
		}
	}
}
