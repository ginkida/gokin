package app

// The done-gate pure core (check building, profile detection, git
// ground-truth discovery, result formatting) lives in internal/donegate
// so it can be shared by the foreground App gate and sub-agent gates.
// This file keeps only the App-coupled glue: policy from config, UI
// progress/result reporting, per-turn touched-path tracking, and the
// auto-fix loop that re-enters the executor.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"google.golang.org/genai"

	"gokin/internal/donegate"
	"gokin/internal/logging"
	"gokin/internal/tools"
	"gokin/internal/ui"
)

func (a *App) enforceDoneGate(ctx context.Context, userMessage string) bool {
	policy := a.doneGatePolicy()
	if !policy.Enabled {
		return true
	}

	// Turn interrupted (Esc) or context otherwise canceled: the verification
	// commands can't meaningfully run, and forcing them would surface a false
	// "done-gate blocked" error that DISCARDS the work the agent already
	// finished (same class as the completion-review cancellation bug). Skip the
	// gate; the completed work is preserved and delivered.
	if ctx.Err() != nil {
		return true
	}

	var repairs donegate.RepairState
	var results []donegate.Result
	var stopReason string
	for {
		// An auto-fix can touch another package or change build tooling.
		// Recompute the targets against the current workspace on every pass.
		checks, ok := a.prepareDoneGateChecks(ctx, userMessage, policy, &repairs)
		if len(checks) == 0 {
			return ok
		}
		results = donegate.RunChecks(ctx, checks, policy.CheckTimeout,
			a.reportDoneGateProgress, a.recordResponseVerificationEvidence)
		// A check that "failed" only because the context was canceled mid-run is
		// not a real verification failure — don't report it or block on it.
		if ctx.Err() != nil {
			return true
		}
		a.reportDoneGateResults(results, repairs.Attempts)
		if err := donegate.StoppedError(results); err != nil {
			a.reportHeadlessStopFailure(ctx, a.activeHeadlessTerminalToken(), err)
			return false
		}
		if err := tools.PermissionStopError(ctx); err != nil {
			a.reportHeadlessStopFailure(ctx, a.activeHeadlessTerminalToken(), err)
			return false
		}

		// Permission refusal is a verification limitation, not broken code.
		// Keep completed work and never ask an auto-fix round to bypass policy.
		if donegate.AllFailuresDenied(results) {
			a.currentPresenter().Warning("Not verified: permission policy denied completion checks.")
			return true
		}

		if donegate.Passed(results) {
			a.journalEvent("done_gate_passed", map[string]any{
				"attempt": repairs.Attempts,
				"checks":  len(results),
			})
			return true
		}

		a.mu.Lock()
		generation := a.responseMutationCount
		a.mu.Unlock()
		failed, reason := repairs.Next(results, generation, policy.AutoFixAttempts)
		if reason != "" {
			stopReason = reason
			break
		}
		if err := a.runDoneGateAutoFix(ctx, userMessage, failed, repairs.Attempts, policy.AutoFixAttempts); err != nil {
			if ctx.Err() == nil && terminalInternalExchangeError(err) {
				a.reportHeadlessStopFailure(ctx, a.activeHeadlessTerminalToken(), err)
				return false
			}
			logging.Warn("done-gate auto-fix failed", "attempt", repairs.Attempts, "error", err)
			stopReason = "auto-fix failed before checks passed"
			break
		}
	}

	// If the loop ended because the context was canceled (Esc / deadline during
	// checks or auto-fix), don't block — the work is done and a cancellation is
	// not a verification failure.
	if ctx.Err() != nil {
		return true
	}

	reason := "done-gate blocked finalization: " + stopReason
	if failed := donegate.FormatFailedSummary(results, 3); failed != "" {
		reason += "\nFailed checks: " + failed
	}
	return a.blockDoneGate(reason)
}

func (a *App) prepareDoneGateChecks(
	ctx context.Context, userMessage string, policy donegate.Policy, repairs *donegate.RepairState,
) ([]donegate.Check, bool) {
	toolsUsed := a.snapshotResponseToolsUsed()
	workDir := a.workDir
	var registry donegate.ToolGetter = a.registry
	if a.executor != nil {
		binding := a.executor.WorkspaceBinding()
		if binding.WorkDir != "" {
			workDir, registry = binding.WorkDir, binding.Registry
		}
	}
	a.mu.Lock()
	partial := a.responseEvidence.PartialWrites
	inactiveWrites := false
	for root := range a.responseEvidence.MutationRoots {
		inactiveWrites = inactiveWrites || root != workDir
	}
	a.mu.Unlock()
	if inactiveWrites {
		reason := "Verification is unavailable for changes in an inactive checkout."
		if policy.FailClosed {
			return nil, a.blockDoneGate(reason)
		}
		a.currentPresenter().Warning(reason)
		return nil, true
	}
	if a.executor != nil {
		partial = partial || a.executor.WorkspaceWritesPartial()
	}
	if !partial && !donegate.ShouldEnforce(userMessage, toolsUsed) && len(a.snapshotResponseTouchedPaths()) == 0 {
		return nil, true
	}

	var profile donegate.Profile
	if partial {
		profile = donegate.DetectFullProfile(workDir)
	} else {
		paths := pathsFromToolWorkspace(a.workDir, a.snapshotResponseTouchedPaths())
		profile = donegate.DetectProfileWithTouchedPaths(workDir, donegate.NormalizeTouchedPaths(workDir, paths))
	}
	invoker := donegate.WithToolInvoker(ctx, registry, a.executor.InvokeTool, a.executor.PreflightToolPermission)
	checks := donegate.BuildChecks(invoker, workDir, userMessage, toolsUsed, profile, policy)
	checks = repairs.IncludeRechecks(workDir, checks)
	if len(checks) == 0 {
		if policy.FailClosed {
			return nil, a.blockDoneGate(
				"done-gate blocked finalization: no verification checks are available for this project/stack")
		}
		return nil, true
	}

	return checks, true
}

func (a *App) blockDoneGate(reason string) bool {
	a.journalEvent("done_gate_blocked", map[string]any{
		"reason": reason,
	})
	err := errors.New(reason)
	a.recordHeadlessTerminalOutcome("done_gate_failed", err.Error())
	a.safeSendToProgram(ui.StreamTextMsg("\n" + err.Error() + "\n"))
	a.safeSendToProgram(ui.ErrorMsg(err))
	return false
}

func (a *App) snapshotResponseToolsUsed() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	snapshot := make([]string, len(a.responseToolsUsed))
	copy(snapshot, a.responseToolsUsed)
	return snapshot
}

func (a *App) snapshotResponseTouchedPaths() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	snapshot := make([]string, len(a.responseTouchedPaths))
	copy(snapshot, a.responseTouchedPaths)
	return snapshot
}

func (a *App) snapshotResponseMutatedPaths() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.responseEvidence.MutatedPaths...)
}

func (a *App) recordResponseTouchedPaths(toolName string, args map[string]any, result tools.ToolResult) {
	observed := tools.HasWorkspaceWriteObservation(result)
	if !result.Success && !observed {
		return
	}
	if preview, _ := args["dry_run"].(bool); preview && !observed {
		return
	}
	workDir := result.WorkDir()
	if workDir == "" {
		workDir = a.workDir
	}
	isMutation := donegate.ConfirmsMutation(workDir, toolName, result)
	mutated := tools.WrittenPathsFromResult(result)
	if isMutation {
		mutated = tools.MutationPathsFromResult(toolName, args, result)
	}
	mutated = pathsFromToolWorkspace(workDir, mutated)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.responseEvidence.PartialWrites = a.responseEvidence.PartialWrites || tools.FilesChangedPartial(result)
	if len(mutated) > 0 || tools.FilesChangedPartial(result) {
		if a.responseEvidence.MutationRoots == nil {
			a.responseEvidence.MutationRoots = make(map[string]struct{})
		}
		a.responseEvidence.MutationRoots[workDir] = struct{}{}
	}
	if a.headlessRunActive && tools.FilesChangedPartial(result) {
		a.headlessFilesChangedPartial = true
	}
	if len(mutated) > 0 {
		if a.headlessRunActive {
			a.headlessFilesChanged = mergeToolWorkspacePaths(a.workDir, workDir, a.headlessFilesChanged, mutated)
		}
		a.responseMutationCount++
		a.responseTrivialEdit = isSingleLineEdit(toolName, result)
	}
	// Confirmed writes in granted external directories are mutation evidence,
	// even though workspace-relative completion checks cannot target them.
	a.responseEvidence.MutatedPaths = mergeToolWorkspacePaths(a.workDir, workDir, a.responseEvidence.MutatedPaths, mutated)
	// Observed process writes also arm the gate. Multi-file previews have no
	// targets, and other declared writes retain their existing tool boundary.
	if !isMutation && !observed || (observed || toolName == "batch" || toolName == "refactor") && len(mutated) == 0 {
		return
	}
	raw := pathsFromToolWorkspace(workDir, append(donegate.ExtractTouchedPaths(args), tools.WrittenPathsFromResult(result)...))
	if observed || workDir != a.workDir {
		raw = mutated
	}
	a.responseTouchedPaths = mergeToolWorkspacePaths(a.workDir, workDir, a.responseTouchedPaths, raw)
}

func mergeToolWorkspacePaths(launchDir, toolDir string, existing, absolutePaths []string) []string {
	paths := append(existing, donegate.NormalizeTouchedPaths(launchDir, absolutePaths)...)
	if toolDir != "" && toolDir != launchDir {
		for _, path := range absolutePaths {
			if rel, err := filepath.Rel(toolDir, path); err == nil && rel != "." && filepath.IsLocal(rel) {
				if rel, err := filepath.Rel(launchDir, path); err != nil || !filepath.IsLocal(rel) {
					paths = append(paths, filepath.Clean(path))
				}
			}
		}
	}
	slices.Sort(paths)
	return slices.Compact(paths)
}

func pathsFromToolWorkspace(workDir string, paths []string) []string {
	if workDir == "" {
		return paths
	}
	resolved := make([]string, len(paths))
	for i, path := range paths {
		path = strings.TrimSpace(path)
		if path != "" && !filepath.IsAbs(path) {
			path = filepath.Join(workDir, path)
		}
		resolved[i] = path
	}
	return resolved
}

func (a *App) doneGatePolicy() donegate.Policy {
	p := donegate.Policy{
		Enabled:         true,
		Mode:            "strict",
		FailClosed:      true,
		CheckTimeout:    donegate.DefaultCheckTimeout,
		AutoFixAttempts: 2,
	}
	if a.config == nil {
		return p
	}
	if a.config.Bare {
		p.Enabled = false
		return p
	}

	cfg := a.config.DoneGate
	p.Enabled = cfg.Enabled
	mode := strings.ToLower(strings.TrimSpace(cfg.Mode))
	switch mode {
	case "normal", "strict":
		p.Mode = mode
	case "":
		// Keep strict default.
	default:
		logging.Warn("invalid done-gate mode; using strict", "mode", cfg.Mode)
	}
	p.FailClosed = cfg.FailClosed
	if cfg.CheckTimeout > 0 {
		p.CheckTimeout = cfg.CheckTimeout
	}
	if cfg.AutoFixAttempts >= 0 {
		p.AutoFixAttempts = cfg.AutoFixAttempts
	}
	return p
}

func (a *App) reportDoneGateProgress(current, total int, name string) {
	if a == nil || total <= 0 {
		return
	}
	label := fmt.Sprintf("Quality gate %d/%d: %s", current, total, name)
	a.safeSendToProgram(ui.StatusUpdateMsg{
		Type:    ui.StatusInfo,
		Message: label,
		Details: map[string]any{
			"phaseLabel": label,
			"silent":     true,
		},
	})
}

func (a *App) reportDoneGateResults(results []donegate.Result, attempt int) {
	a.safeSendToProgram(ui.StreamTextMsg(formatDoneGateReport(results, attempt)))
}

func formatDoneGateReport(results []donegate.Result, attempt int) string {
	var sb strings.Builder
	var passed, failed, skipped, denied int
	for _, r := range results {
		switch {
		case r.PolicyBlock != nil:
			denied++
		case !r.Success:
			failed++
		case r.Skipped:
			skipped++
		default:
			passed++
		}
	}
	summary := formatDoneGateResultSummary(passed, failed)
	if skipped > 0 {
		summary += fmt.Sprintf(", %d skipped", skipped)
	}
	if denied > 0 {
		summary += fmt.Sprintf(", %d denied", denied)
	}
	if attempt == 0 {
		fmt.Fprintf(&sb, "\nQuality gate: %s\n", summary)
	} else {
		fmt.Fprintf(&sb, "\nQuality gate recheck after auto-fix #%d: %s\n", attempt, summary)
	}

	for _, r := range results {
		status := "PASS"
		switch {
		case r.PolicyBlock != nil:
			status = "DENIED"
		case r.TimedOut:
			status = "TIMEOUT"
		case !r.Success:
			status = "FAIL"
		case r.Skipped:
			status = "SKIP"
		}
		fmt.Fprintf(&sb, "- %s: %s\n", donegate.ResultDisplayName(r), status)
		if !r.Success && r.PolicyBlock == nil {
			if detail := r.FailureDetail(); detail != "" {
				sb.WriteString("  -> ")
				sb.WriteString(detail)
				sb.WriteString("\n")
			}
		}
	}

	return sb.String()
}

func formatDoneGateResultSummary(passed, failed int) string {
	switch {
	case failed == 0:
		return fmt.Sprintf("%d passed", passed)
	case passed == 0:
		return fmt.Sprintf("%d failed", failed)
	default:
		return fmt.Sprintf("%d passed, %d failed", passed, failed)
	}
}

func (a *App) runDoneGateAutoFix(
	ctx context.Context, userMessage string, failed []donegate.Result, attempt, max int,
) error {
	if len(failed) == 0 {
		return nil
	}

	a.safeSendToProgram(ui.StreamTextMsg(
		fmt.Sprintf("\n🔧 Auto-fix attempt %d/%d — resolving %d incomplete check(s)...\n", attempt, max, len(failed))))
	label := fmt.Sprintf("Auto-fix %d/%d: resolving %d failed quality check(s)", attempt, max, len(failed))
	a.safeSendToProgram(ui.StatusUpdateMsg{
		Type:    ui.StatusInfo,
		Message: label,
		Details: map[string]any{
			"phaseLabel": label,
			"silent":     true,
		},
	})

	fixPrompt := donegate.BuildFixPrompt(userMessage, failed, attempt, max)
	history := a.session.GetHistory()

	// Internal exchange — same steering suppression as the completion review:
	// a user message typed during the auto-fix belongs to the NEXT turn, not
	// inside this fix loop.
	resumeSteering := a.executor.SuspendUserSteering()
	var usage turnUsageAccumulator
	var newHistory []*genai.Content
	var err error
	func() {
		defer resumeSteering()
		newHistory, _, err = a.executeTrackedContinuation(
			ctx, history, fixPrompt, &usage)
	}()
	usage.commit(a)
	if len(newHistory) >= len(history) {
		a.session.SetHistory(newHistory)
		a.applyToolOutputHygiene()
	}
	if err != nil {
		a.syncToolCheckpoints()
		a.safeSendToProgram(ui.StreamTextMsg(
			fmt.Sprintf("   Auto-fix attempt %d failed: %s\n", attempt, err.Error())))
		return err
	}

	if a.sessionManager != nil {
		_ = a.sessionManager.SaveAfterMessage()
	}

	a.safeSendToProgram(ui.StreamTextMsg(
		fmt.Sprintf("   Auto-fix attempt %d complete.\n", attempt)))
	return nil
}

// shouldSkipDoneGateDir and pathDepth mirror the unexported helpers of
// the same names in internal/donegate — kept here because
// project_detector.go's project-map walk reuses the same skip/depth
// semantics.

func shouldSkipDoneGateDir(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case ".git", "node_modules", "vendor", "dist", "build", "target", ".next", ".turbo",
		".venv", "venv", "__pycache__", ".pytest_cache", ".mypy_cache", ".idea", ".vscode", ".gokin-donegate-build":
		return true
	default:
		return false
	}
}

func pathDepth(root, path string) int {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return 0
	}
	rel = filepath.Clean(rel)
	if rel == "." || rel == "" {
		return 0
	}
	return strings.Count(rel, string(filepath.Separator)) + 1
}

// shellQuote mirrors the unexported helper of the same name in
// internal/donegate — kept here because message_processor.go's plan-step
// verify-command wrapping uses it.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Only an edit with authoritative one-line diff counts qualifies. Unknown or
// delegated mutation shapes keep the optional review; multi-file turns always do.
func isSingleLineEdit(name string, result tools.ToolResult) bool {
	if name != "edit" {
		return false
	}
	data, ok := result.Data.(map[string]any)
	if !ok {
		return false
	}
	lineCount := func(value any) (int, bool) {
		switch n := value.(type) {
		case int:
			return n, n >= 0 && n <= 1
		case float64:
			return int(n), n == 0 || n == 1
		}
		return 0, false
	}
	added, addedOK := lineCount(data["diff_added"])
	removed, removedOK := lineCount(data["diff_removed"])
	return addedOK && removedOK && added+removed > 0
}
