package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/google/uuid"

	"gokin/internal/app"
	"gokin/internal/chat"
	"gokin/internal/hooks"
	"gokin/internal/mcp"
	"gokin/internal/permission"
	"gokin/internal/pluginpolicy"
	"gokin/internal/tools"
)

// One JSON value is one Write for both Encoder and streamJSONPresenter. Share
// this lock with control replies so progress can never split a response frame.
type headlessConnectionWriter struct {
	mu  sync.Mutex
	out io.Writer
}

func (w *headlessConnectionWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.out.Write(data)
}

type headlessControlRunner interface {
	HandleSDKControl(context.Context, json.RawMessage) (map[string]any, error)
}

type headlessInputFrame struct {
	data []byte
	err  error
}

type headlessInputRecords struct {
	scanner *bufio.Scanner
	index   int
}

func newHeadlessInputRecords(reader io.Reader) *headlessInputRecords {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64<<10), maxHeadlessStdinBytes+1)
	return &headlessInputRecords{scanner: scanner}
}

func (r *headlessInputRecords) next() (headlessInputFrame, bool) {
	for r.scanner.Scan() {
		data := r.scanner.Bytes()
		if len(strings.TrimSpace(string(data))) == 0 {
			continue
		}
		r.index++
		if len(data) > maxHeadlessStdinBytes {
			return headlessInputFrame{err: fmt.Errorf("stream-json input record %d exceeds %d MiB limit", r.index, maxHeadlessStdinBytes>>20)}, true
		}
		if err := pluginpolicy.ValidateJSON(data); err != nil {
			return headlessInputFrame{err: fmt.Errorf("invalid stream-json input record %d: %w", r.index, err)}, true
		}
		return headlessInputFrame{data: append([]byte(nil), data...)}, true
	}
	if err := r.scanner.Err(); err != nil {
		return headlessInputFrame{err: fmt.Errorf("read stream-json input (each record must be at most %d MiB): %w", maxHeadlessStdinBytes>>20, err)}, true
	}
	return headlessInputFrame{}, false
}

type headlessControlEnvelope struct {
	Type    string          `json:"type"`
	ID      string          `json:"request_id"`
	UUID    string          `json:"uuid"`
	Request json.RawMessage `json:"request"`
}

func validHeadlessRequestID(id string) bool {
	return id != "" && len(id) <= 256 && !strings.ContainsAny(id, "\x00\n\r")
}

type headlessQueuedPrompt struct {
	text string
	uuid string
}

type headlessControlJob struct {
	id      string
	request json.RawMessage
	ctx     context.Context
	cancel  context.CancelFunc
	subtype string
}

type headlessControlResult struct {
	id      string
	payload map[string]any
	err     error
	subtype string
}

func invokeHeadlessControl(runner headlessInputRunner, job headlessControlJob) (result headlessControlResult) {
	result.id = job.id
	result.subtype = job.subtype
	defer func() {
		if recover() != nil {
			result.err = fmt.Errorf("control request handler panicked")
		}
	}()
	if err := job.ctx.Err(); err != nil {
		result.err = err
	} else if controlRunner, ok := runner.(headlessControlRunner); ok {
		result.payload, result.err = controlRunner.HandleSDKControl(job.ctx, job.request)
	} else {
		result.err = fmt.Errorf("SDK controls are unavailable for this runner")
	}
	return result
}

func writeHeadlessControl(writer io.Writer, id string, payload map[string]any, err error) error {
	response := map[string]any{"subtype": "success", "request_id": id, "response": payload}
	if err != nil {
		response = map[string]any{"subtype": "error", "request_id": id, "error": err.Error()}
		if errors.Is(err, app.ErrSDKPluginReloadBusy) {
			response["error_code"] = "reload_plugins_busy"
		}
	}
	return json.NewEncoder(writer).Encode(map[string]any{"type": "control_response", "response": response})
}

// User turns remain single-writer and FIFO. The reader keeps receiving control
// traffic while a turn runs; interrupt bypasses the serialized control worker.
// A closed input drains previously accepted turns and control requests.
func runHeadlessInputStream(ctx context.Context, runner headlessInputRunner, reader io.Reader, opts app.HeadlessOptions, sessionID string, launchOptions ...*sdkMCPLaunchOptions) (runErr error) {
	var launch *sdkMCPLaunchOptions
	if len(launchOptions) > 0 {
		launch = launchOptions[0]
	}
	if opts.Stdout == nil {
		opts.Stdout = io.Discard
	}
	currentSessionID := func() string {
		if sessionRunner, ok := runner.(interface{ GetSession() *chat.Session }); ok {
			if session := sessionRunner.GetSession(); session != nil {
				return session.GetID()
			}
		}
		return sessionID
	}
	fail := func(kind string, failure error) error {
		return errors.Join(failure, writeHeadlessFailure(opts.Stdout, currentSessionID(), kind, failure))
	}
	if runner == nil {
		return fail("app_init", fmt.Errorf("headless application is not initialized"))
	}
	if reader == nil {
		return fail("input", fmt.Errorf("--input-format stream-json requires redirected stdin"))
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var closeSDKTasks func(context.Context, *app.HeadlessStreamState) error
	if opts.SDKProtocol {
		ctx = tools.ContextWithSDKQueryBudget(ctx, opts.MaxBudgetUSD)
		opts.SDKInterruptReceipts = true
		if host, ok := runner.(interface {
			CloseSDKBackgroundTasks(context.Context, *app.HeadlessStreamState) error
		}); ok {
			closeSDKTasks = host.CloseSDKBackgroundTasks
			opts.SDKBackgroundTasks = true
		}
	}
	if launch != nil {
		ctx = app.ContextWithSDKMCPLaunch(ctx, launch.awaitInitialize, launch.servers)
	}
	if opts.Stdout == nil {
		opts.Stdout = io.Discard
	}
	opts.Stdout = &headlessConnectionWriter{out: opts.Stdout}
	var broker *sdkPermissionBroker
	var hostInterrupts <-chan chan struct{}
	if opts.SDKProtocol || permissionPromptTool == "stdio" {
		broker = newSDKPermissionBroker(opts.Stdout)
		ctx = hooks.ContextWithSDKHooks(ctx, broker.request)
		ctx = mcp.ContextWithSDKConnection(ctx, broker.request)
		if opts.SDKProtocol {
			ctx = mcp.ContextWithLocalSDKMCPControl(ctx)
			ctx = permission.ContextWithLocalSDKPlanMode(ctx)
			broker.grants, _ = runner.(sdkPermissionGrantHost)
		}
		if permissionPromptTool == "stdio" {
			opts.PermissionPrompt = broker.prompt
			ctx = permission.ContextWithPromptHandler(ctx, broker.prompt)
			hostInterrupts = broker.interrupts
		}
		defer broker.close(io.ErrClosedPipe)
	}

	if opts.StreamState == nil {
		opts.StreamState = app.NewHeadlessStreamState()
	}
	if opts.SDKBackgroundTasks {
		ctx = app.ContextWithSDKBackgroundTasks(ctx, opts.StreamState)
	}
	var taskReportReady <-chan struct{}
	taskReportsCanRun := func() bool { return true }
	if opts.SDKBackgroundTasks {
		taskReportReady = opts.StreamState.SDKTaskReportReady()
		if host, ok := runner.(interface {
			RestoreSDKTaskReports(*app.HeadlessStreamState, io.Writer) error
			SDKTaskReportsCanRun() bool
		}); ok {
			stderr := opts.Stderr
			if stderr == nil {
				stderr = io.Discard
			}
			if err := host.RestoreSDKTaskReports(opts.StreamState, stderr); err != nil {
				return fail("task_report", err)
			}
			taskReportsCanRun = host.SDKTaskReportsCanRun
		}
	}
	frames := make(chan headlessInputFrame)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		defer close(frames)
		records := newHeadlessInputRecords(reader)
		var first *headlessInputFrame
		if launch != nil && launch.bootstrap != nil {
			records = launch.bootstrap.records
			first = &launch.bootstrap.first
		}
		for {
			var frame headlessInputFrame
			if first != nil {
				frame, first = *first, nil
			} else {
				var ok bool
				if frame, ok = records.next(); !ok {
					return
				}
			}
			select {
			case frames <- frame:
			case <-ctx.Done():
				return
			}
			if frame.err != nil {
				return
			}
		}
	}()
	defer func() {
		cancel()
		select {
		case <-readerDone:
		default:
			if closer, ok := reader.(io.Closer); ok {
				_ = closer.Close()
			}
		}
	}()

	controls := make(chan headlessControlJob, 32)
	controlResults := make(chan headlessControlResult, 1)
	workersDone := make(chan struct{})
	go func() {
		defer close(workersDone)
		for {
			select {
			case <-ctx.Done():
				return
			case job := <-controls:
				result := invokeHeadlessControl(runner, job)
				job.cancel()
				select {
				case controlResults <- result:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	turnDone := make(chan error, 1)
	var turnCancel context.CancelFunc
	var queue []headlessQueuedPrompt
	queuedBytes, users, received := 0, 0, 0
	pending := map[string]context.CancelFunc{}
	pendingSizes := map[string]int{}
	pendingBytes := 0
	var inputErr error
	failInput := func(err error) {
		inputErr, frames = err, nil
		// A malformed/oversized record prevents any further callback reply
		// from being read. Wake waiters just as on EOF instead of draining a
		// turn that is still waiting for this now-unreachable host.
		if broker != nil {
			broker.close(err)
		}
	}
	interrupted, initialized := false, false
	defer func() {
		cancel()
		for _, stop := range pending {
			stop()
		}
		if turnCancel != nil {
			turnCancel()
			<-turnDone // Teardown must precede CLI SessionEnd and session persistence.
		}
		<-workersDone
		if closeSDKTasks != nil {
			broker.close(io.ErrClosedPipe)
			shutdown, stop := context.WithTimeout(context.Background(), app.GracefulShutdownTimeout)
			defer stop()
			runErr = errors.Join(runErr, closeSDKTasks(shutdown, opts.StreamState))
		}
	}()
	for {
		if turnCancel == nil && len(pending) == 0 {
			var entry headlessQueuedPrompt
			var report *app.SDKTaskReport
			start := len(queue) > 0
			if start {
				entry = queue[0]
				queue[0] = headlessQueuedPrompt{}
				queue = queue[1:]
				queuedBytes -= len(entry.text)
			} else if frames != nil && taskReportReady != nil && received > 0 && (launch == nil || initialized) && taskReportsCanRun() {
				var err error
				report, err = opts.StreamState.TakeSDKTaskReport(currentSessionID())
				if err != nil {
					return fail("task_report", err)
				}
				start = report != nil
			}
			if start {
				turnCtx, stop := context.WithCancel(ctx)
				turnCancel, interrupted = stop, false
				turnOptions := opts
				if turnOptions.SDKProtocol {
					turnOptions.SDKUserMessageUUID, turnOptions.SDKTaskReport = entry.uuid, report
				}
				go func() { _, err := runner.RunHeadlessWithOptions(turnCtx, entry.text, turnOptions); turnDone <- err }()
			}
		}
		if frames == nil && turnCancel == nil && len(queue) == 0 && len(pending) == 0 {
			if inputErr != nil {
				return fail("input", inputErr)
			}
			if users == 0 && received == 0 {
				return fail("input", fmt.Errorf("--input-format stream-json received no user records"))
			}
			return nil
		}
		select {
		case <-taskReportReady:
			continue
		case ack := <-hostInterrupts:
			if turnCancel != nil {
				interrupted = true
				turnCancel()
			}
			close(ack)
		case <-ctx.Done():
			// Join an admitted turn before writing the connection failure, so its
			// terminal result cannot land after the connection's terminal envelope.
			if turnCancel != nil {
				turnCancel()
				<-turnDone
				turnCancel = nil
			}
			return fail("cancelled", ctx.Err())
		case result := <-controlResults:
			delete(pending, result.id)
			pendingBytes -= pendingSizes[result.id]
			delete(pendingSizes, result.id)
			if launch != nil && launch.bootstrap != nil &&
				result.id == launch.bootstrap.requestID && result.subtype == "initialize" {
				result.payload = launch.bootstrap.fields.acknowledge(result.payload, result.err)
				launch.bootstrap.requestID = ""
			}
			if err := writeHeadlessControl(opts.Stdout, result.id, result.payload, result.err); err != nil {
				return err
			}
			if closeSDKTasks != nil && result.subtype == "initialize" && result.err == nil {
				if initialized {
					if err := opts.StreamState.WriteSDKBackgroundTaskSnapshot(opts.Stdout, currentSessionID()); err != nil {
						return err
					}
				}
				initialized = true
			}
			// A failed startup initialize cannot admit a queued model turn with
			// the host's tools/settings missing. Reinitialization errors during an
			// active turn are returned to the host through the control channel.
			if opts.SDKProtocol && result.subtype == "initialize" && result.err != nil && turnCancel == nil {
				if len(queue) > 0 {
					return fail("sdk_initialize", result.err)
				}
				return result.err
			}
		case err := <-turnDone:
			turnCancel()
			turnCancel = nil
			if err != nil && !interrupted {
				return err
			}
		case frame, ok := <-frames:
			if !ok {
				if broker != nil {
					broker.close(io.EOF)
				}
				frames = nil
				continue
			}
			if frame.err != nil {
				failInput(frame.err)
				continue
			}
			received++
			var envelope headlessControlEnvelope
			_ = json.Unmarshal(frame.data, &envelope)
			envelope.Type = strings.ToLower(strings.TrimSpace(envelope.Type))
			if launch != nil && received == 1 {
				var initial struct {
					Subtype string `json:"subtype"`
				}
				if envelope.Type != "control_request" || json.Unmarshal(envelope.Request, &initial) != nil || initial.Subtype != "initialize" {
					return fail("sdk_initialize", fmt.Errorf("first SDK input record must be initialize"))
				}
			}
			switch envelope.Type {
			case "control_request":
				if !validHeadlessRequestID(envelope.ID) {
					failInput(fmt.Errorf("control request requires a bounded request_id"))
					continue
				}
				if _, exists := pending[envelope.ID]; exists {
					failInput(fmt.Errorf("duplicate in-flight control request_id %q", envelope.ID))
					continue
				}
				var request struct {
					Subtype    string `json:"subtype"`
					RefuseBusy bool   `json:"refuse_if_busy"`
				}
				_ = json.Unmarshal(envelope.Request, &request)
				if request.Subtype == "reload_plugins" && request.RefuseBusy && (turnCancel != nil || len(queue) > 0) {
					if err := writeHeadlessControl(opts.Stdout, envelope.ID, nil, app.ErrSDKPluginReloadBusy); err != nil {
						return err
					}
					continue
				}
				if request.Subtype == "mcp_message" {
					payload, err := mcp.DeliverSDKMessage(ctx, envelope.Request)
					if err := writeHeadlessControl(opts.Stdout, envelope.ID, payload, err); err != nil {
						return err
					}
					continue
				}
				if request.Subtype == "interrupt" {
					reply := map[string]any{}
					if opts.SDKProtocol {
						var interrupt struct {
							CancelQueued bool `json:"cancel_queued"`
						}
						if err := json.Unmarshal(envelope.Request, &interrupt); err != nil {
							if err := writeHeadlessControl(opts.Stdout, envelope.ID, nil, fmt.Errorf("invalid interrupt request")); err != nil {
								return err
							}
							continue
						}
						waiting := make([]string, 0, len(queue))
						for _, entry := range queue {
							if entry.uuid != "" {
								waiting = append(waiting, entry.uuid)
							}
						}
						reply["still_queued"] = waiting
						if interrupt.CancelQueued {
							reply["still_queued"], reply["cancelled"] = []string{}, waiting
							queue, queuedBytes = nil, 0
						}
					}
					if err := writeHeadlessControl(opts.Stdout, envelope.ID, reply, nil); err != nil {
						return err
					}
					if turnCancel != nil {
						interrupted = true
						turnCancel()
					}
					continue
				}
				if len(pending) >= 32 || pendingBytes+len(envelope.Request) > maxHeadlessStdinBytes {
					if err := writeHeadlessControl(opts.Stdout, envelope.ID, nil, fmt.Errorf("pending control requests exceed 32 records or 16 MiB")); err != nil {
						return err
					}
					continue
				}
				controlCtx := ctx
				if launch != nil && received == 1 {
					controlCtx = app.ContextWithSDKMCPInitialRequest(ctx)
				}
				if opts.SDKProtocol && request.Subtype == "initialize" && users == 0 {
					controlCtx = app.ContextWithSDKAgentLaunch(controlCtx)
				}
				jobCtx, stop := context.WithCancel(controlCtx)
				pending[envelope.ID] = stop
				pendingSizes[envelope.ID] = len(envelope.Request)
				pendingBytes += len(envelope.Request)
				controls <- headlessControlJob{id: envelope.ID, request: envelope.Request, ctx: jobCtx, cancel: stop, subtype: request.Subtype}
			case "control_cancel_request":
				if stop := pending[envelope.ID]; stop != nil {
					stop()
				}
			case "control_response":
				if broker != nil {
					broker.deliver(frame.data)
				}
			case "keep_alive":
				// Unsolicited replies have no waiter and must be ignored.
			case "user":
				prompt, err := parseHeadlessStreamInput(frame.data)
				if err != nil {
					failInput(fmt.Errorf("invalid stream-json input record %d: %w", received, err))
					continue
				}
				if len(queue) >= 64 || queuedBytes+len(prompt) > maxHeadlessStdinBytes {
					failInput(fmt.Errorf("stream-json pending user input exceeds 64 records or 16 MiB"))
					continue
				}
				users++
				recordID := envelope.UUID
				if len(recordID) != 36 || uuid.Validate(recordID) != nil {
					recordID = ""
				}
				queue = append(queue, headlessQueuedPrompt{text: prompt, uuid: recordID})
				queuedBytes += len(prompt)
			default:
				failInput(fmt.Errorf("invalid stream-json input record %d: type must be %q or a control frame", received, "user"))
			}
		}
	}
}
