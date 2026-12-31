package tools

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"

	"gokin/internal/permission"
	"gokin/internal/security"

	"google.golang.org/genai"
)

// VerificationSummary describes observed checks since the last file mutation.
// It never uses the model's completion claims as evidence. Shell recognition
// is deliberately conservative; unrecognized commands leave status not_run.
type VerificationSummary struct {
	Status string              `json:"status"`
	Checks []VerificationCheck `json:"checks,omitempty"`
}

type VerificationCheck struct {
	ID     string `json:"id,omitempty"`
	Name   string `json:"name"`
	Status string `json:"status"`

	inspection bool
}

type verificationCheckKey struct{}

// ContextWithVerificationCheck marks a trusted check whose complete outcome
// is recorded by its runner, rather than inferred from its wrapped shell text.
func ContextWithVerificationCheck(ctx context.Context) context.Context {
	return context.WithValue(ctx, verificationCheckKey{}, true)
}

// Verification is independent of permission policy. An interactive turn
// observes the same tool and done-gate outcomes without acquiring any of the
// headless defaults or replacing its permission callbacks.
type verificationTracker struct {
	mu         sync.Mutex
	checks     map[string]VerificationCheck
	generation int // counts the writes which made checks stale
}

type turnVerificationKey struct{}

func ContextWithTurnVerification(ctx context.Context) context.Context {
	return context.WithValue(ctx, turnVerificationKey{}, &verificationTracker{})
}

func verificationForContext(ctx context.Context) *verificationTracker {
	if state, _ := ctx.Value(headlessPermissionsKey{}).(*HeadlessPermissions); state != nil {
		return &state.verification
	}
	tracker, _ := ctx.Value(turnVerificationKey{}).(*verificationTracker)
	return tracker
}

func (s *verificationTracker) currentGeneration() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.generation
}

func TurnVerification(ctx context.Context) VerificationSummary {
	return verificationForContext(ctx).summary()
}

func (s *HeadlessPermissions) Verification() VerificationSummary {
	return s.verification.summary()
}

func (s *verificationTracker) summary() VerificationSummary {
	summary := VerificationSummary{Status: "not_run"}
	if s == nil {
		return summary
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, check := range s.checks {
		summary.Checks = append(summary.Checks, check)
	}
	sort.Slice(summary.Checks, func(i, j int) bool {
		if summary.Checks[i].Name == summary.Checks[j].Name {
			return summary.Checks[i].ID < summary.Checks[j].ID
		}
		return summary.Checks[i].Name < summary.Checks[j].Name
	})
	// A refused or failing required check cannot be hidden by a different pass.
	priority := map[string]int{"not_run": 0, "passed": 1, "denied": 2, "failed": 3}
	for _, check := range summary.Checks {
		// Passing workspace inspections do not prove a build or test ran.
		// Their failures and refusals still count as verification limitations.
		if check.inspection && check.Status == "passed" {
			continue
		}
		if priority[check.Status] > priority[summary.Status] {
			summary.Status = check.Status
		}
	}
	return summary
}

// OutcomeLabels returns only the observations behind the displayed status.
// Successful Git inspections cannot stand in for compilation or tests.
func (s VerificationSummary) OutcomeLabels() []string {
	var labels []string
	for _, check := range s.Checks {
		if check.Status == s.Status && !(check.inspection && check.Status == "passed") {
			labels = append(labels, strings.TrimPrefix(check.Name, "bash: "))
		}
	}
	return labels
}

func RecordHeadlessVerification(ctx context.Context, name, status string) {
	recordHeadlessVerification(ctx, name, name, status)
}

// RecordHeadlessVerificationCheck keeps project-derived paths and command
// fragments out of public IDs while retaining a readable, redacted label.
func RecordHeadlessVerificationCheck(ctx context.Context, id, label, status string) {
	key := fmt.Sprintf("check:%x", sha256.Sum256([]byte(id)))
	recordHeadlessVerification(ctx, key, verificationCommandLabel(label), status)
}

// RecordHeadlessInspectionCheck replaces earlier outcomes, including denials,
// without treating a clean workspace inspection as build/test evidence.
func RecordHeadlessInspectionCheck(ctx context.Context, id, label, status string) {
	key := fmt.Sprintf("check:%x", sha256.Sum256([]byte(id)))
	recordHeadlessCheck(ctx, VerificationCheck{ID: key, Name: verificationCommandLabel(label), Status: status, inspection: true})
}

func recordHeadlessVerification(ctx context.Context, id, name, status string) {
	recordHeadlessCheck(ctx, VerificationCheck{ID: id, Name: name, Status: status})
}

func recordHeadlessCheck(ctx context.Context, check VerificationCheck) {
	tracker := verificationForContext(ctx)
	if tracker == nil {
		return
	}
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	tracker.recordLocked(check)
}

func (s *verificationTracker) recordLocked(check VerificationCheck) {
	if s.checks == nil {
		s.checks = make(map[string]VerificationCheck)
	}
	s.checks[check.ID] = check
}

// ObserveHeadlessToolResult is called at result finalization in both tool
// dispatchers, including nested calls. Labels are bounded and secret-redacted;
// stable IDs distinguish commands whose displayed labels coincide.
func ObserveHeadlessToolResult(ctx context.Context, call *genai.FunctionCall, result ToolResult) {
	tracker := verificationForContext(ctx)
	if tracker == nil || call == nil {
		return
	}
	state, _ := ctx.Value(headlessPermissionsKey{}).(*HeadlessPermissions)
	if state != nil && (call.Name == "task" || call.Name == "task_output") {
		if data, ok := result.Data.(map[string]any); ok {
			id, _ := data["agent_id"].(string)
			status, _ := data["status"].(string)
			if id != "" && status != "" {
				state.mu.Lock()
				if state.childStatuses == nil {
					state.childStatuses = make(map[string]string)
				}
				state.childStatuses[id] = status
				state.mu.Unlock()
			}
		}
	}
	args := call.Args
	if result.HookUpdatedInput != nil {
		args = result.HookUpdatedInput
	}
	command, _ := args["command"].(string)
	label, validationCommand := "", false
	if call.Name == "bash" {
		label, validationCommand = verificationChain(command, false)
	}
	runnerRecordsCheck, _ := ctx.Value(verificationCheckKey{}).(bool)
	// An arbitrary shell can write without declaring paths, including before
	// a nonzero exit. Retain earlier proof only for recognized checks or reads.
	trustedWrapper := runnerRecordsCheck && result.HookUpdatedInput == nil
	possibleShellWrite := call.Name == "bash" && !trustedWrapper && !validationCommand && !permission.IsSideEffectFreeBashCommand(command)
	confirmedWrites := (result.Success || HasWorkspaceWriteObservation(result)) && len(WrittenPathsFromResult(result)) > 0
	// The observer could not name every file which the new checkout replaced.
	unknownCheckout := call.Name == "git_branch" && FilesChangedPartial(result)
	tracker.mu.Lock()
	stale := result.startObserved && result.startGeneration != tracker.generation
	if possibleShellWrite && result.PolicyBlock == nil || confirmedWrites || unknownCheckout || result.Success &&
		IsImplementationTool(call.Name) && len(MutationPathsFromResult(call.Name, args, result)) > 0 {
		tracker.checks = nil
		tracker.generation++
	}
	generation := tracker.generation
	tracker.mu.Unlock()
	if runnerRecordsCheck {
		return
	}
	name := call.Name
	key := name
	switch name {
	case "run_tests", "verify_code":
		encoded, _ := json.Marshal(args)
		key += fmt.Sprintf(":%x", sha256.Sum256(encoded))
	case "bash":
		if background, _ := args["run_in_background"].(bool); background {
			return
		}
		// A failed check that writes redirected output still failed. A
		// successful redirect cannot verify the file it just replaced.
		if !validationCommand {
			if result.Success || !result.completedBashProcess {
				return
			}
			var ok bool
			if label, ok = verificationChain(command, true); !ok {
				return
			}
		}
		// Hash full arguments so retries replace their own outcome and distinct
		// targets remain separate without exposing raw commands in the receipt.
		key += fmt.Sprintf(":%x", sha256.Sum256([]byte(command)))
		name += ": " + verificationCommandLabel(label)
	default:
		return
	}
	// An earlier outcome stands until this run ends. A run which started before
	// an edit says nothing about the edited files.
	if result.StillRunning() || stale {
		return
	}
	status := "failed"
	switch {
	case result.HookStopReason != "":
		status = "not_run"
	case result.PolicyBlock != nil:
		status = "denied"
	case result.VerificationSkipped:
		status = "not_run"
	case result.Success:
		status = "passed"
	}
	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	// A concurrent edit may have arrived since the comparison above.
	if tracker.generation == generation {
		tracker.recordLocked(VerificationCheck{ID: key, Name: name, Status: status})
	}
}

var verificationLabelRedactor = security.NewSecretRedactor()
var verificationSecretFlag = regexp.MustCompile(`(?i)(--?(?:password|passwd|token|api[_-]?key|secret)(?:=|\s+))(?:"[^"]*"|'[^']*'|\S+)`)

func verificationCommandLabel(command string) string {
	// Go's -args tail is arbitrary user test input; omit it altogether.
	fields := strings.Fields(command)
	for i, field := range fields {
		if strings.Trim(field, "\"'") == "-args" {
			fields = append(fields[:i+1], "[REDACTED]")
			break
		}
	}
	label := verificationLabelRedactor.Redact(strings.Join(fields, " "))
	label = verificationSecretFlag.ReplaceAllString(label, "${1}[REDACTED]")
	runes := []rune(label)
	if len(runes) > 88 {
		label = string(runes[:87]) + "…"
	}
	return label
}

// IsVerificationCommand conservatively recognizes completed build/test/lint
// operations, excluding informational, initialization and dry-run commands.
func IsVerificationCommand(command string) bool {
	_, ok := verificationChain(command, false)
	return ok
}

// verificationChain also returns the text to display: environment values may
// hold credentials no pattern recognizes, so only their names are kept.
func verificationChain(command string, allowRedirectedFailure bool) (label string, ok bool) {
	found, hasEnv := false, false
	var segments []string
	valid := permission.IsLiteralBashChain(command, func(segment string, env, fields []string, redirected bool) bool {
		shown := segment
		for i := len(env) - 1; i >= 0; i-- {
			name, value, _ := strings.Cut(env[i], "=")
			if !verificationEnv(filepath.Base(fields[0]), name, value) {
				return false
			}
			hasEnv = true
			shown = name + "=… " + shown
		}
		segments = append(segments, shown)
		if redirected && !allowRedirectedFailure {
			return false
		}
		if !redirected && fields[0] == "cd" {
			return true
		}
		// A trailing read or success marker cannot turn an earlier failed
		// check into a success when every segment is connected with &&.
		if !redirected && found && permission.IsSideEffectFreeBashCommand(segment) {
			return true
		}
		if !verificationProgram(filepath.Base(fields[0]), fields[1:]) {
			return false
		}
		found = true
		return true
	})
	if hasEnv {
		command = strings.Join(segments, " && ")
	}
	return command, valid && found
}

// verificationEnv rejects variables which can replace the program or turn the
// check into a dry run, just as the equivalent option would.
func verificationEnv(program, name, value string) bool {
	upper := strings.ToUpper(name)
	switch upper {
	case "PATH", "BASH_ENV", "MAKEFLAGS", "GNUMAKEFLAGS", "MFLAGS", "GOROOT", "RUSTC", "CARGO":
		return false
	}
	for _, prefix := range []string{"LD_", "DYLD_", "NPM_CONFIG_"} {
		if strings.HasPrefix(upper, prefix) {
			return false
		}
	}
	return !strings.HasSuffix(upper, "_WRAPPER") && !hasNonCheckFlag(program, strings.Fields(value))
}

func hasNonCheckFlag(program string, args []string) bool {
	for _, arg := range args {
		flag, _, _ := strings.Cut(arg, "=")
		switch flag {
		case "--help", "-h", "-help", "--version", "-version", "-V", "--collect-only", "--collectonly", "--co",
			"--list", "-list", "--listTests", "-n", "--dry-run", "--dry", "--if-present", "--init", "--showConfig",
			"--listFilesOnly", "--print-config", "--env-info", "--inspect-config", "--show-settings", "--show-files",
			"--add-noqa", "--fix", "--fix-only", "--write":
			return true
		case "-v":
			if program == "tsc" || program == "node" || program == "npm" {
				return true
			}
		}
	}
	return false
}

// makeSkipsRecipes recognizes options which succeed without running a recipe
// or despite its failure. Make also accepts joined short options, abbreviated
// long ones, and the same settings as command-line variables.
func makeSkipsRecipes(args []string) bool {
	for _, arg := range args {
		switch name, _, assigned := strings.Cut(arg, "="); {
		case arg == "--": // variables still apply after it
		case strings.HasPrefix(arg, "--"):
			for _, option := range []string{
				"--just-print", "--dry-run", "--recon", "--question", "--touch", "--ignore-errors", "--help", "--version",
			} {
				if strings.HasPrefix(option, name) {
					return true
				}
			}
		case strings.HasPrefix(arg, "-"):
			for _, flag := range arg[1:] {
				if strings.ContainsRune("CEfIjloW", flag) {
					break // the rest is this option's value
				}
				if strings.ContainsRune("nqtihv", flag) {
					return true
				}
			}
		case assigned && slices.Contains([]string{"SHELL", ".SHELLFLAGS", "MAKEFLAGS", "GNUMAKEFLAGS", "MFLAGS"}, strings.TrimRight(name, ":+?!")):
			return true
		}
	}
	return false
}

func verificationProgram(program string, args []string) bool {
	if hasNonCheckFlag(program, args) {
		return false
	}
	switch program {
	case "tsc":
		return !slices.Contains(args, "--all") && !slices.Contains(args, "--clean")
	case "pytest", "eslint", "mypy":
		return true
	}
	if len(args) == 0 {
		return false
	}
	switch program {
	case "ruff":
		return args[0] == "check" || args[0] == "format" && slices.Contains(args[1:], "--check")
	case "go":
		return slices.Contains([]string{"test", "build", "vet"}, args[0])
	case "cargo":
		return slices.Contains([]string{"test", "build", "check", "clippy"}, args[0])
	case "npm", "pnpm", "yarn", "bun":
		if args[0] == "run" && len(args) > 1 {
			args = args[1:]
		}
		return slices.Contains([]string{"test", "build", "lint", "typecheck", "check"}, args[0])
	case "make":
		return slices.Contains([]string{"test", "check", "build", "lint"}, args[0]) && !makeSkipsRecipes(args[1:])
	case "mvn", "gradle", "gradlew":
		if program != "mvn" && slices.Contains(args, "-m") { // --dry-run
			return false
		}
		return slices.Contains([]string{"test", "check", "build", "verify"}, args[0])
	case "node":
		return args[0] == "--test"
	case "python", "python3":
		for len(args) > 0 && slices.Contains([]string{"-B", "-E", "-I", "-s", "-S", "-u", "-q"}, args[0]) {
			args = args[1:]
		}
		return len(args) >= 2 && args[0] == "-m" &&
			slices.Contains([]string{"pytest", "unittest", "compileall"}, args[1])
	}
	return false
}
