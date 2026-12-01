package tasks

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"gokin/internal/fileutil"
	"gokin/internal/format"
	"gokin/internal/logging"
	"gokin/internal/security"
	"gokin/internal/workspace"
)

// SafeEnvVars is the whitelist of environment variables passed to task commands.
// This prevents leaking sensitive environment variables like API keys.
var SafeEnvVars = []string{
	"PATH",
	"HOME",
	"USER",
	"SHELL",
	"TERM",
	"LANG",
	"LC_ALL",
	"LC_CTYPE",
	"TMPDIR",
	"TMP",
	"TEMP",
	"EDITOR",
	"VISUAL",
	"PAGER",
	"XDG_CONFIG_HOME",
	"XDG_DATA_HOME",
	"XDG_CACHE_HOME",
	"XDG_RUNTIME_DIR",
	"GOPATH",
	"GOROOT",
	"GOTOOLCHAIN",
	"GOPROXY",
	"GOPRIVATE",
	"GOFLAGS",
	"NODE_PATH",
	"NPM_CONFIG_PREFIX",
	"PYTHONPATH",
	"VIRTUAL_ENV",
	"GIT_AUTHOR_NAME",
	"GIT_AUTHOR_EMAIL",
	"GIT_COMMITTER_NAME",
	"GIT_COMMITTER_EMAIL",
	// Agent socket paths are connection metadata, never private key material.
	// Git-over-SSH and background SSH need the same agent as foreground calls.
	"SSH_AUTH_SOCK",
	"SSH_AGENT_PID",
}

// buildSafeEnv creates a sanitized environment for command execution.
func buildSafeEnv() []string {
	env := make([]string, 0, len(SafeEnvVars))
	for _, key := range SafeEnvVars {
		if val := os.Getenv(key); val != "" {
			env = append(env, key+"="+val)
		}
	}
	// Always set a safe PATH if not already set
	hasPath := false
	for _, e := range env {
		if strings.HasPrefix(e, "PATH=") {
			hasPath = true
			break
		}
	}
	if !hasPath {
		env = append(env, "PATH=/usr/local/bin:/usr/bin:/bin")
	}
	// Set TERM for proper terminal handling
	hasTerm := false
	for _, e := range env {
		if strings.HasPrefix(e, "TERM=") {
			hasTerm = true
			break
		}
	}
	if !hasTerm {
		env = append(env, "TERM=xterm-256color")
	}
	return env
}

// Status represents the status of a background task.
type Status int

const (
	StatusPending Status = iota
	StatusRunning
	StatusCompleted
	StatusFailed
	StatusCancelled
)

func (s Status) String() string {
	switch s {
	case StatusPending:
		return "pending"
	case StatusRunning:
		return "running"
	case StatusCompleted:
		return "completed"
	case StatusFailed:
		return "failed"
	case StatusCancelled:
		return "cancelled"
	default:
		return "unknown"
	}
}

// safeBuffer is a bytes.Buffer protected by its own mutex for concurrent access.
// This is needed because exec.Cmd writes to Stdout/Stderr from OS goroutines
// while GetOutput/GetInfo read concurrently.
//
// When OutputFile is set, writes go to both the in-memory buffer and a file.
// The in-memory buffer is capped at maxMemoryOutputBytes; beyond that, only
// the bounded file transcript retains additional output. A disk-cap marker
// makes partial transcripts self-describing. String() returns memory content;
// FullString() returns the most complete retained evidence.
type safeBuffer struct {
	mu         sync.Mutex
	buf        bytes.Buffer
	file       *os.File
	filePath   string
	totalBytes int64
	diskBytes  int64
	truncated  bool
	diskCut    bool
	sdkTail    []byte
	// fileFailed records a mid-stream write failure: filePath then points at
	// an INCOMPLETE file and the truncation notice must not advertise it as
	// the full output. Distinct from file==nil, which also happens on the
	// normal end-of-task Close.
	fileFailed bool
}

const (
	maxMemoryOutputBytes = 10 << 20
	maxTaskDiskOutput    = 64 << 20
)

var taskOutputDiskTruncationMarker = []byte(fmt.Sprintf(
	"\n\n[Task transcript truncated at %d MiB disk limit.]\n", maxTaskDiskOutput>>20))

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.writeDiskLocked(p)

	b.totalBytes += int64(len(p))
	b.appendSDKOutput(p)

	if !b.truncated {
		remaining := int(maxMemoryOutputBytes) - b.buf.Len()
		if remaining > len(p) {
			remaining = len(p)
		}
		if remaining > 0 {
			_, _ = b.buf.Write(p[:remaining])
		}
		if remaining < len(p) {
			if trimmed := format.TrimSplitTrailingRune(b.buf.Bytes()); len(trimmed) < b.buf.Len() {
				b.buf.Truncate(len(trimmed))
			}
			b.truncated = true
		}
	}
	if int64(b.buf.Len()) >= maxMemoryOutputBytes && b.totalBytes > maxMemoryOutputBytes {
		b.truncated = true
	}
	return len(p), nil
}

func (b *safeBuffer) writeDiskLocked(p []byte) {
	if b.file == nil || b.diskCut || len(p) == 0 {
		return
	}
	dataLimit := maxTaskDiskOutput - int64(len(taskOutputDiskTruncationMarker))
	remaining := dataLimit - b.diskBytes
	if remaining < 0 {
		remaining = 0
	}
	toWrite := p
	crossesLimit := int64(len(p)) > remaining
	if crossesLimit {
		toWrite = p[:int(remaining)]
		toWrite = format.TrimSplitTrailingRune(toWrite)
	}
	n, err := writeTaskOutputBytes(b.file, toWrite)
	b.diskBytes += int64(n)
	if err != nil {
		b.failFileLocked(err)
		return
	}
	if crossesLimit {
		n, err = writeTaskOutputBytes(b.file, taskOutputDiskTruncationMarker)
		b.diskBytes += int64(n)
		b.diskCut = true
		if err != nil {
			b.failFileLocked(err)
		}
	}
}

func (b *safeBuffer) failFileLocked(err error) {
	logging.Warn("task output file write failed; disabling file output", "path", b.filePath, "error", err)
	if b.file != nil {
		_ = b.file.Close()
		b.file = nil
	}
	b.fileFailed = true
	b.diskCut = true
}

func writeTaskOutputBytes(file *os.File, data []byte) (int, error) {
	total := 0
	for len(data) > 0 {
		n, err := file.Write(data)
		total += n
		data = data[n:]
		if err != nil {
			return total, err
		}
		if n == 0 {
			return total, io.ErrShortWrite
		}
	}
	return total, nil
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.buf.String()
	if b.truncated {
		// The notice must be honest about where (or whether) the rest of the
		// output exists: pointing the user/model at a nonexistent or
		// incomplete log file sends them chasing output that isn't there.
		switch {
		case b.filePath != "" && b.diskCut && !b.fileFailed:
			s += fmt.Sprintf("\n\n[Output truncated in memory: %d bytes total. Transcript prefix in: %s (disk limit reached).]",
				b.totalBytes, b.filePath)
		case b.filePath != "" && !b.fileFailed:
			s += fmt.Sprintf("\n\n[Output truncated in memory: %d bytes total. Full output in: %s]",
				b.totalBytes, b.filePath)
		case b.filePath != "":
			s += fmt.Sprintf("\n\n[Output truncated in memory: %d bytes total. File output failed mid-stream — %s is incomplete.]",
				b.totalBytes, b.filePath)
		default:
			s += fmt.Sprintf("\n\n[Output truncated in memory: %d bytes total; output beyond the cap was not retained.]",
				b.totalBytes)
		}
	}
	return s
}

// FullString returns the bounded file-backed transcript when the in-memory cap
// was exceeded. It falls back to String when file persistence was unavailable
// or failed, keeping callers honest about the evidence they actually have.
func (b *safeBuffer) FullString() string {
	b.mu.Lock()
	truncated := b.truncated
	path := b.filePath
	fileFailed := b.fileFailed
	b.mu.Unlock()

	if !truncated || path == "" || fileFailed {
		return b.String()
	}
	data, err := fileutil.ReadPrivateFile(path, maxTaskDiskOutput)
	if err != nil {
		return b.String()
	}
	return string(data)
}

// SetOutputFile configures file-backed output streaming.
func (b *safeBuffer) SetOutputFile(path string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if path == "" {
		return fmt.Errorf("task output path is empty")
	}
	dir := filepath.Dir(path)
	if err := fileutil.EnsurePrivateDir(dir); err != nil {
		return err
	}
	return b.openOutputFileLocked(path)
}

func (b *safeBuffer) setTaskOutputFile(workDir, taskID string) error {
	path := taskOutputFilePath(workDir, taskID)
	if path == "" {
		return fmt.Errorf("task output path is unavailable")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	gokinDir := filepath.Join(workDir, ".gokin")
	if err := fileutil.EnsurePrivateDir(gokinDir); err != nil {
		return err
	}
	if err := fileutil.EnsurePrivateDir(filepath.Dir(path)); err != nil {
		return err
	}
	return b.openOutputFileLocked(path)
}

func (b *safeBuffer) openOutputFileLocked(path string) error {
	f, err := fileutil.OpenPrivateReadWrite(path)
	if err != nil {
		return err
	}
	if err := f.Truncate(0); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		_ = f.Close()
		return err
	}
	b.file = f
	b.filePath = path
	return nil
}

func taskOutputFilePath(workDir, taskID string) string {
	if workDir == "" || taskID == "" {
		return ""
	}
	safe := len(taskID) <= 128
	for _, r := range taskID {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '-' || r == '_') {
			safe = false
			break
		}
	}
	if !safe {
		sum := sha256.Sum256([]byte(taskID))
		taskID = fmt.Sprintf("task-%x", sum[:8])
	}
	return filepath.Join(workDir, ".gokin", "task-output", taskID+".log")
}

// Close closes the output file if open.
func (b *safeBuffer) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.file != nil {
		_ = b.file.Sync()
		_ = b.file.Close()
		b.file = nil
	}
}

// FilePath returns the path to the output file, or empty string if none.
func (b *safeBuffer) FilePath() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.filePath
}

// TotalBytes returns the total bytes written (including file-only output).
func (b *safeBuffer) TotalBytes() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.totalBytes
}

// Task represents a background task.
type Task struct {
	writeCompletion WriteCompletion
	writeDelta      *workspace.Delta

	ID        string
	Command   string
	Status    Status
	Output    safeBuffer
	Error     string
	ExitCode  int
	StartTime time.Time
	EndTime   time.Time
	WorkDir   string

	// Program and Args allow exec without shell interpretation (prevents injection).
	Program string
	Args    []string

	cmd            *exec.Cmd
	sandboxPolicy  *security.SandboxPolicy
	sandboxScope   security.CommandScope
	environment    []string
	sandboxCleanup func()
	cancelFunc     context.CancelFunc
	processStarted bool
	detached       bool
	done           chan struct{} // closed when task reaches a terminal state
	doneOnce       sync.Once
	summaryOnce    sync.Once
	summary        string
	mu             sync.RWMutex
}

// NewTask creates a new background task.
func NewTask(id, command, workDir string) *Task {
	return &Task{
		ID:      id,
		Command: command,
		Status:  StatusPending,
		WorkDir: workDir,
		done:    make(chan struct{}),
	}
}

// NewTaskWithArgs creates a new background task that executes a program directly
// without shell interpretation. This prevents command injection attacks.
func NewTaskWithArgs(id, program string, args []string, workDir string) *Task {
	return &Task{
		ID:      id,
		Command: program + " " + fmt.Sprintf("%v", args),
		Program: program,
		Args:    args,
		Status:  StatusPending,
		WorkDir: workDir,
		done:    make(chan struct{}),
	}
}

// Start starts the task execution.
func (t *Task) Start(ctx context.Context) error {
	t.mu.Lock()
	if t.Status != StatusPending {
		t.mu.Unlock()
		return fmt.Errorf("task already started")
	}

	// Create cancellable context
	execCtx, cancel := context.WithCancel(ctx)
	t.cancelFunc = cancel

	// Create command - use Program/Args if set (no shell interpretation),
	// otherwise fall back to shell execution
	if t.Program != "" {
		t.cmd = exec.CommandContext(execCtx, t.Program, t.Args...)
	} else {
		t.cmd = exec.CommandContext(execCtx, "sh", "-c", t.Command)
	}
	t.cmd.Dir = t.WorkDir
	t.cmd.Stdout = &t.Output
	t.cmd.Stderr = &t.Output

	// Set up file-backed output streaming for long-running tasks
	if err := t.Output.setTaskOutputFile(t.WorkDir, t.ID); err != nil {
		// Non-fatal: task runs fine, but /task-output won't have persistent log.
		// Common cause: .gokin/task-output directory can't be created (e.g., read-only fs).
		fmt.Fprintf(&t.Output, "[warning: file-backed output unavailable: %s]\n", err)
	}

	// Use sanitized environment to prevent leaking sensitive env vars
	t.cmd.Env = buildSafeEnv()
	if t.environment != nil {
		t.cmd.Env = t.environment
	}
	if t.sandboxPolicy != nil {
		cleanup, err := t.sandboxPolicy.Prepare(execCtx, t.cmd, t.sandboxScope)
		if err != nil {
			cancel()
			t.Output.Close()
			t.mu.Unlock()
			return err
		}
		t.sandboxCleanup = cleanup
	}

	// Set up process group for proper cleanup of child processes
	setProcAttr(t.cmd)

	t.Status = StatusRunning
	t.StartTime = time.Now()
	t.mu.Unlock()

	// Run in background
	go t.run()

	return nil
}

// run executes the command and updates status.
func (t *Task) run() {
	// Publish Done only after the transcript has been synced and closed, so
	// WaitAll and FullString never race a still-open writer.
	defer func() {
		if t.sandboxCleanup != nil {
			t.sandboxCleanup()
		}
		t.Output.Close()
		if t.writeCompletion != nil {
			delta := completeWorkspaceWrites(t.writeCompletion, t.GetStatus() == StatusCompleted)
			t.mu.Lock()
			t.writeDelta = &delta
			t.mu.Unlock()
		}
		t.doneOnce.Do(func() { close(t.done) })
	}()

	err := t.cmd.Start()

	t.mu.Lock()
	if err != nil {
		defer t.mu.Unlock()

		// Release context resources regardless of how the command finished.
		if t.cancelFunc != nil {
			t.cancelFunc()
		}

		t.EndTime = time.Now()

		if t.Status == StatusCancelled {
			return
		}

		t.Status = StatusFailed
		t.Error = err.Error()
		t.ExitCode = -1
		return
	}

	t.processStarted = true
	cancelled := t.Status == StatusCancelled
	t.mu.Unlock()

	if cancelled {
		killProcessGroup(t.cmd)
	}

	err = t.cmd.Wait()

	t.mu.Lock()
	defer t.mu.Unlock()

	// Release context resources regardless of how the command finished.
	if t.cancelFunc != nil {
		t.cancelFunc()
	}

	t.EndTime = time.Now()

	if t.Status == StatusCancelled {
		if err == nil {
			t.ExitCode = 0
		} else if exitErr, ok := err.(*exec.ExitError); ok {
			t.ExitCode = exitErr.ExitCode()
		} else {
			t.ExitCode = -1
		}
		return
	}

	if err != nil {
		t.Status = StatusFailed
		t.Error = err.Error()
		if exitErr, ok := err.(*exec.ExitError); ok {
			t.ExitCode = exitErr.ExitCode()
		} else {
			t.ExitCode = -1
		}
	} else {
		t.Status = StatusCompleted
		t.ExitCode = 0
	}
}

// Cancel cancels the task.
func (t *Task) Cancel() {
	t.cancel(false)
}

// CancelIfForeground leaves an already detached command with its new owner.
func (t *Task) CancelIfForeground() {
	t.cancel(true)
}

func (t *Task) cancel(foregroundOnly bool) {
	t.mu.Lock()
	if t.Status != StatusRunning || t.cancelFunc == nil || (foregroundOnly && t.detached) {
		t.mu.Unlock()
		return
	}

	cancel := t.cancelFunc
	cmd := t.cmd
	processStarted := t.processStarted

	t.Status = StatusCancelled
	t.EndTime = time.Now()
	t.mu.Unlock()

	cancel()

	if processStarted {
		// Kill entire process group for proper cleanup once Start() has published cmd.Process.
		killProcessGroup(cmd)
	}
}

// Done returns a channel that is closed when the task reaches a terminal state.
func (t *Task) Done() <-chan struct{} { return t.done }

// GetStatus returns the current status.
func (t *Task) GetStatus() Status {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.Status
}

// GetOutput returns the current output.
func (t *Task) GetOutput() string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.Output.String()
}

// GetError returns the error message if failed.
func (t *Task) GetError() string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.Error
}

// IsRunning returns true if the task is still running.
func (t *Task) IsRunning() bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.Status == StatusRunning
}

// IsComplete returns true if the task has finished (success, fail, or cancelled).
func (t *Task) IsComplete() bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.Status == StatusCompleted || t.Status == StatusFailed || t.Status == StatusCancelled
}

// IsCompleteAndBefore returns true if the task is complete and ended before cutoff.
// Reads both Status and EndTime atomically under one lock.
func (t *Task) IsCompleteAndBefore(cutoff time.Time) bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return (t.Status == StatusCompleted || t.Status == StatusFailed || t.Status == StatusCancelled) &&
		t.EndTime.Before(cutoff)
}

// durationLocked returns the task duration. Caller must hold t.mu.
func (t *Task) durationLocked() time.Duration {
	if t.StartTime.IsZero() {
		return 0
	}
	if t.EndTime.IsZero() {
		return time.Since(t.StartTime)
	}
	return t.EndTime.Sub(t.StartTime)
}

// Duration returns the task duration.
func (t *Task) Duration() time.Duration {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.durationLocked()
}

// Info returns a summary of the task.
type Info struct {
	WriteDelta *workspace.Delta

	ID         string
	Command    string
	Status     string
	Summary    string
	Output     string
	OutputFile string
	Error      string
	ExitCode   int
	Duration   time.Duration
	StartTime  time.Time
	EndTime    time.Time
}

// GetInfo returns task information.
func (t *Task) GetInfo() Info {
	t.mu.RLock()
	info := Info{
		ID:         t.ID,
		Command:    t.Command,
		Status:     t.Status.String(),
		Output:     t.Output.String(),
		OutputFile: t.Output.FilePath(),
		Error:      t.Error,
		ExitCode:   t.ExitCode,
		Duration:   t.durationLocked(),
		StartTime:  t.StartTime,
		EndTime:    t.EndTime,
	}
	if t.writeCompletion != nil && t.writeDelta == nil {
		info.Status = StatusRunning.String()
	}
	if t.writeDelta != nil {
		delta := *t.writeDelta
		delta.Paths = append([]string(nil), delta.Paths...)
		info.WriteDelta = &delta
	}
	finished := false
	select {
	case <-t.done:
		finished = true
	default:
	}
	t.mu.RUnlock()

	if finished {
		t.summaryOnce.Do(func() {
			t.summary = VerificationSummary(t.Command, t.Output.FullString())
		})
		info.Summary = t.summary
	}
	return info
}

var cargoTestSummaryRE = regexp.MustCompile(`(?m)^test result: (?:ok|FAILED)\. ([0-9]+) passed; ([0-9]+) failed; ([0-9]+) ignored; ([0-9]+) measured; ([0-9]+) filtered out`)

// VerificationSummary extracts durable evidence from a completed shell
// command's full captured output. In particular, Cargo emits one result line
// per crate/target/doc-test; the final tail often shows only a zero-test
// doc-test harness. Aggregating all lines keeps the actual workspace totals
// visible even when UI detail output is shortened.
func VerificationSummary(command, output string) string {
	if !strings.Contains(strings.ToLower(command), "cargo test") {
		return ""
	}
	matches := cargoTestSummaryRE.FindAllStringSubmatch(output, -1)
	if len(matches) == 0 {
		return ""
	}

	var passed, failed, ignored, measured, filtered int
	for _, match := range matches {
		values := []*int{&passed, &failed, &ignored, &measured, &filtered}
		for i, dst := range values {
			if n, err := strconv.Atoi(match[i+1]); err == nil {
				*dst += n
			}
		}
	}

	summary := fmt.Sprintf("Cargo test totals: %d passed; %d failed", passed, failed)
	if ignored > 0 {
		summary += fmt.Sprintf("; %d ignored", ignored)
	}
	if measured > 0 {
		summary += fmt.Sprintf("; %d measured", measured)
	}
	if filtered > 0 {
		summary += fmt.Sprintf("; %d filtered out", filtered)
	}
	return fmt.Sprintf("%s across %d test harnesses.", summary, len(matches))
}
