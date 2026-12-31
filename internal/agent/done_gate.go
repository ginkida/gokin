package agent

import (
	"context"
	"fmt"
	"strings"

	"gokin/internal/donegate"
	"gokin/internal/logging"
	"gokin/internal/tools"

	"google.golang.org/genai"
)

// Sub-agent done-gate — the full version of the v0.86.3 verify-nudge.
//
// The foreground App gate (app/done_gate.go) blocks finalization and drives
// auto-fix through the executor. Sub-agents get the same shared check
// machinery (internal/donegate) but different semantics, chosen so a gate
// can never brick an agent:
//
//   - the agent loop itself is the auto-fix mechanism: on failure we inject
//     the fix prompt as a user turn and continue the loop instead of
//     re-invoking an executor;
//   - no fail-closed: restricted registries (no bash/verify_code) and exotic
//     worktrees are normal for sub-agents, and a hard block would discard
//     otherwise-useful partial work — zero buildable checks means skip;
//   - bounded: at most agentDoneGateMaxFixCap fix turns regardless of the
//     configured AutoFixAttempts, because fix turns spend the agent's own
//     turn budget;
//   - on exhaustion the agent finishes WITH an honest failure marker in its
//     output (same philosophy as the iteration-cap "may be INCOMPLETE"
//     marker) instead of erroring the whole run.

// agentGateOutcome is the result of one gate evaluation at the
// zero-function-calls break in executeLoop.
type agentGateOutcome int

const (
	agentGateSkipped     agentGateOutcome = iota // disabled / nothing mutated / no checks buildable
	agentGatePassed                              // checks ran and passed (or already passed for this mutation set)
	agentGateFixInjected                         // checks failed, fix turn injected — caller must continue the loop
	agentGateExhausted                           // checks failed and fix budget is spent — marker appended, finish anyway
)

// agentDoneGateMaxFixCap caps fix turns for sub-agents regardless of the
// configured AutoFixAttempts: fix turns consume the agent's own turn budget,
// and a stuck gate must not eat the whole run.
const agentDoneGateMaxFixCap = 2

// SetDoneGatePolicy enables the sub-agent done-gate. Called once at
// configuration time (newConfiguredAgent), before Run.
func (a *Agent) SetDoneGatePolicy(p donegate.Policy) {
	a.stateMu.Lock()
	a.doneGatePolicy = &p
	a.stateMu.Unlock()
}

func (a *Agent) doneGatePolicySnapshot() *donegate.Policy {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	return a.doneGatePolicy
}

func agentDoneGateMaxFixes(p *donegate.Policy) int {
	if p.AutoFixAttempts <= 0 {
		return 0
	}
	if p.AutoFixAttempts > agentDoneGateMaxFixCap {
		return agentDoneGateMaxFixCap
	}
	return p.AutoFixAttempts
}

// recordToolExecution feeds the per-run usage trackers from the tool
// result-finalization boundary (including nested hook calls). toolsUsed records every
// attempted call (a failed bash run still gave the model the chance to
// verify); touchedPaths records confirmed mutations, including shell writes
// observed before a command failed. Failed native edits do not arm the gate.
func (a *Agent) recordToolExecution(toolName string, args map[string]any, result tools.ToolResult) {
	if result.HookUpdatedInput != nil {
		args = result.HookUpdatedInput
	}
	if !tools.HasWorkspaceWriteObservation(result) {
		paths := tools.WrittenPathsFromResult(result)
		if donegate.IsMutationTool(toolName) {
			paths = tools.MutationPathsFromResult(toolName, args, result)
		}
		tools.RecordNativeWorkspaceWrites(a.workDir, paths)
	}
	a.toolsMu.Lock()
	defer a.toolsMu.Unlock()
	a.partialWrites = a.partialWrites || tools.FilesChangedPartial(result)
	a.toolsUsed = append(a.toolsUsed, toolName)
	observed := tools.HasWorkspaceWriteObservation(result)
	if result.Success || observed {
		written := tools.WrittenPathsFromResult(result)
		if donegate.IsMutationTool(toolName) {
			written = tools.MutationPathsFromResult(toolName, args, result)
		}
		a.filesChanged = donegate.NormalizeTouchedPaths(a.workDir, append(a.filesChanged, written...))
	}
	if !observed && (!result.Success || !donegate.ConfirmsMutation(a.workDir, toolName, result)) || observed && len(tools.WrittenPathsFromResult(result)) == 0 && !tools.FilesChangedPartial(result) {
		return
	}
	// Every successful mutation bumps the generation — including a re-edit of
	// a file already in touchedSeen, which would not grow touchedPaths. The
	// gate keys re-runs off this so a build-breaking re-edit after a passing
	// gate is still caught.
	a.mutationGen++
	a.mutatedPaths = donegate.NormalizeTouchedPaths(a.workDir, append(a.mutatedPaths, tools.MutationPathsFromResult(toolName, args, result)...))
	rawPaths := append(donegate.ExtractTouchedPaths(args), tools.WrittenPathsFromResult(result)...)
	if observed {
		rawPaths = tools.WrittenPathsFromResult(result)
	}
	paths := donegate.NormalizeTouchedPaths(a.workDir, rawPaths)
	if len(paths) == 0 {
		return
	}
	if a.touchedSeen == nil {
		a.touchedSeen = make(map[string]bool, len(paths))
	}
	for _, p := range paths {
		if a.touchedSeen[p] {
			continue
		}
		a.touchedSeen[p] = true
		a.touchedPaths = append(a.touchedPaths, p)
	}
}

// GetTouchedPaths returns the files successfully mutated during this run.
func (a *Agent) GetTouchedPaths() []string {
	a.toolsMu.Lock()
	defer a.toolsMu.Unlock()
	out := make([]string, len(a.touchedPaths))
	copy(out, a.touchedPaths)
	return out
}

// mutationGeneration returns the count of successful mutations so far.
func (a *Agent) mutationGeneration() int {
	a.toolsMu.Lock()
	defer a.toolsMu.Unlock()
	return a.mutationGen
}

// runDoneGateAtBreak evaluates the done-gate when the agent is about to
// finish. repairs tracks failed checks and attempted fixes, while checkedAtGen remembers the mutation
// generation at the last PASSING run so a later break with no new mutations
// (e.g. after a claim-correction turn that only re-read files) doesn't re-run
// the same checks — while a re-edit of an already-touched file still bumps the
// generation and forces a re-check.
func (a *Agent) runDoneGateAtBreak(
	ctx context.Context, prompt string, output *strings.Builder, repairs *donegate.RepairState, checkedAtGen *int,
) (agentGateOutcome, error) {
	policy := a.doneGatePolicySnapshot()
	if policy == nil || !policy.Enabled {
		return agentGateSkipped, nil
	}
	// Agent being interrupted/canceled: don't run verification checks or inject
	// a fix turn on a dying context — the checks would fail spuriously and the
	// fix turn is pointless (the next loop iteration returns on ctx.Done). Skip;
	// partial work is preserved by the caller.
	if ctx.Err() != nil {
		return agentGateSkipped, nil
	}
	touched := a.GetTouchedPaths()
	a.toolsMu.Lock()
	partial := a.partialWrites
	a.toolsMu.Unlock()
	partial = partial || a.workspaceWrites.Partial()
	if len(touched) == 0 && !partial {
		return agentGateSkipped, nil
	}
	gen := a.mutationGeneration()
	if *checkedAtGen == gen && !partial {
		return agentGatePassed, nil
	}
	toolsUsed := a.GetToolsUsed()
	var profile donegate.Profile
	if partial {
		profile = donegate.DetectFullProfile(a.workDir)
	} else {
		profile = donegate.DetectProfileWithTouchedPaths(a.workDir, touched)
	}
	reg := donegate.WithToolInvoker(ctx, a.registry, func(ctx context.Context, name string, args map[string]any) (tools.ToolResult, error) {
		return a.executeNestedToolResultSafely(ctx, &genai.FunctionCall{ID: "done-gate-" + generateAgentID(), Name: name, Args: args}), nil
	}, func(ctx context.Context, name string, args map[string]any) bool {
		tool, ok := a.registry.Get(name)
		return ok && tools.PreflightToolPermission(ctx, a.permissions, a.registry, a.hooks, tool, args, a.workDir)
	})
	checks := donegate.BuildChecks(reg, a.workDir, prompt, toolsUsed, profile, *policy)
	checks = repairs.IncludeRechecks(a.workDir, checks)
	if len(checks) == 0 {
		return agentGateSkipped, nil
	}

	logging.Info("sub-agent done-gate: running checks",
		"agent_id", a.ID, "type", a.Type, "checks", len(checks), "touched", len(touched))
	results := donegate.RunChecks(ctx, checks, policy.CheckTimeout, nil, nil)
	if ctx.Err() != nil {
		return agentGateSkipped, nil
	}
	if err := donegate.StoppedError(results); err != nil {
		return agentGateSkipped, err
	}
	if err := tools.PermissionStopError(ctx); err != nil {
		return agentGateSkipped, err
	}
	if donegate.AllFailuresDenied(results) {
		return agentGateSkipped, nil
	}
	if donegate.Passed(results) {
		repairs.ClearFailures()
		*checkedAtGen = gen
		logging.Info("sub-agent done-gate passed",
			"agent_id", a.ID, "checks", len(results), "fix_turns", repairs.Attempts)
		return agentGatePassed, nil
	}

	maxFixes := agentDoneGateMaxFixes(policy)
	failed, reason := repairs.Next(results, gen, maxFixes)
	if reason != "" {
		marker := fmt.Sprintf(
			"\n[done-gate] verification checks are still failing after %d fix attempt(s): %s (%s)\n",
			repairs.Attempts, donegate.FormatFailedSummary(results, 3), reason)
		output.WriteString(marker)
		a.safeOnText(marker)
		logging.Warn("sub-agent done-gate: stopping auto-fix",
			"agent_id", a.ID, "reason", reason, "fix_turns", repairs.Attempts)
		return agentGateExhausted, nil
	}

	fixPrompt := donegate.BuildFixPrompt(prompt, failed, repairs.Attempts, maxFixes)
	a.stateMu.Lock()
	a.history = append(a.history, genai.NewContentFromText(fixPrompt, genai.RoleUser))
	a.stateMu.Unlock()
	logging.Info("sub-agent done-gate: checks failed, fix turn injected",
		"agent_id", a.ID, "reason", reason, "attempt", repairs.Attempts, "max", maxFixes)
	return agentGateFixInjected, nil
}

// injectClaimCorrectionIfNeeded verifies the agent's final summary against
// git ground truth: paths the text cites that are NOT among the actual
// on-disk changes indicate a silently-failed edit or a hallucinated path.
// Mirrors the App's completion-review claim check. Conservative: only fires
// for agents that mutated code, only on the final turn's text (the
// accumulated multi-turn output legitimately mentions many read-only files),
// and the caller invokes it at most once per run.
func (a *Agent) injectClaimCorrectionIfNeeded(finalText string) bool {
	policy := a.doneGatePolicySnapshot()
	if policy == nil || !policy.Enabled {
		return false
	}
	if strings.TrimSpace(finalText) == "" || len(a.GetTouchedPaths()) == 0 {
		return false
	}
	gitChanged := donegate.DiscoverTouchedPaths(a.workDir)
	gitChanged = donegate.NormalizeTouchedPaths(a.workDir, append(gitChanged, a.GetMutatedPaths()...))
	falselyClaimed := donegate.DetectFalselyClaimedPaths(finalText, gitChanged)
	if len(falselyClaimed) == 0 {
		return false
	}
	if len(falselyClaimed) > 5 {
		falselyClaimed = falselyClaimed[:5]
	}
	correction := "[guidance] Claim verification against workspace evidence: your latest summary references files with no current Git change or confirmed write this turn: " +
		strings.Join(falselyClaimed, ", ") +
		". Either an edit silently failed or the path is wrong. Re-check (git_status / read), re-apply the change if it was supposed to land, and make the final summary cite only files that really changed."
	a.stateMu.Lock()
	a.history = append(a.history, genai.NewContentFromText(correction, genai.RoleUser))
	a.stateMu.Unlock()
	logging.Info("sub-agent claim verification: correction turn injected",
		"agent_id", a.ID, "falsely_claimed", strings.Join(falselyClaimed, ","))
	return true
}

// GetMutatedPaths excludes conservative done-gate targets that were not written.
func (a *Agent) GetMutatedPaths() []string {
	a.toolsMu.Lock()
	defer a.toolsMu.Unlock()
	return append([]string(nil), a.mutatedPaths...)
}

// GetFilesChanged includes confirmed writes outside the done-gate's tool set.
// A known empty slice distinguishes this snapshot from older result producers.
func (a *Agent) GetFilesChanged() []string {
	a.toolsMu.Lock()
	defer a.toolsMu.Unlock()
	return append([]string{}, a.filesChanged...)
}
