package app

import (
	"fmt"
	"path/filepath"
	"strings"

	"gokin/internal/donegate"
	"gokin/internal/tools"
	"gokin/internal/ui"
)

const (
	evidenceFooterMaxFiles    = 4
	evidenceFooterMaxCommands = 2
)

// Keep observations separate from the assistant's Markdown and from the
// answer copied to the clipboard. Started tools and textual claims are not
// evidence that a check completed against the final state of the files.
func (a *App) buildEvidenceFooterIfEnabled(response string, checks tools.VerificationSummary) *ui.TurnEvidenceMsg {
	if a == nil {
		return nil
	}
	if cfg := a.snapshotConfig(); cfg != nil && (cfg.Bare || !cfg.Completion.EvidenceFooter) {
		return nil
	}
	return buildResponseEvidenceFooter(response, a.snapshotResponseTouchedPaths(), checks)
}

func buildResponseEvidenceFooter(
	response string, touchedPaths []string, checks tools.VerificationSummary,
) *ui.TurnEvidenceMsg {
	files := uniquePaths(touchedPaths)
	if len(files) == 0 {
		return nil
	}
	status := checks.Status
	labels := checks.OutcomeLabels()
	if status == "passed" && len(labels) == 0 {
		status = "not_run"
	}
	// Never suppress a failure or denial because the answer names a command.
	if status != "failed" && status != "denied" {
		var passed []string
		if status == "passed" {
			passed = labels
		}
		if responseAlreadyDescribesEvidence(response, files, passed) {
			return nil
		}
	}
	return &ui.TurnEvidenceMsg{
		Files:  formatEvidenceFiles(files, evidenceFooterMaxFiles),
		Status: status,
		Checks: formatEvidenceCommands(labels, evidenceFooterMaxCommands),
	}
}

// formatEvidenceFiles renders up to `limit` files joined by ", " with a
// trailing "(+N more)" when the list was truncated. Uses filepath.Base
// so the footer stays readable on narrow terminals — the full path is
// already in the tool-call history for anyone who needs it.
func formatEvidenceFiles(files []string, limit int) string {
	if len(files) == 0 {
		return ""
	}
	display := files
	more := 0
	if len(display) > limit {
		display = display[:limit]
		more = len(files) - limit
	}
	names := make([]string, 0, len(display))
	for _, f := range display {
		base := filepath.Base(strings.TrimSpace(f))
		if base == "" || base == "." {
			continue
		}
		names = append(names, base)
	}
	result := strings.Join(names, ", ")
	if more > 0 {
		result += fmt.Sprintf(" (+%d more)", more)
	}
	return result
}

// formatEvidenceCommands renders up to `limit` commands, truncating each
// to 50 chars so a `go test ./... -run TestLongName -v` doesn't run off
// the line. A trailing "..." marks truncation per command; a global
// "(+N more)" marks list truncation.
func formatEvidenceCommands(commands []string, limit int) string {
	if len(commands) == 0 {
		return ""
	}
	display := commands
	more := 0
	if len(display) > limit {
		display = display[:limit]
		more = len(commands) - limit
	}
	short := make([]string, 0, len(display))
	for _, c := range display {
		c = formatEvidenceCommand(c)
		if runes := []rune(c); len(runes) > 50 {
			c = string(runes[:47]) + "..."
		}
		short = append(short, c)
	}
	result := strings.Join(short, ", ")
	if more > 0 {
		result += fmt.Sprintf(" (+%d more)", more)
	}
	return result
}

func formatEvidenceCommand(command string) string {
	command = strings.TrimSpace(command)
	switch command {
	case "verify_code":
		return "verify code"
	case "run_tests":
		return "run tests"
	default:
		return command
	}
}

// responseAlreadyDescribesEvidence returns true when the response text
// already covers every touched file (by basename) AND includes at least
// one explicit verification signal. The bar is high on purpose: a
// response that names the files but forgot to mention testing still gets
// the footer appended, so the audit trail is always present.
func responseAlreadyDescribesEvidence(response string, files, verifyItems []string) bool {
	if len(files) == 0 {
		return true
	}
	lower := strings.ToLower(response)
	if strings.TrimSpace(lower) == "" {
		return false
	}

	for _, f := range files {
		base := strings.ToLower(filepath.Base(strings.TrimSpace(f)))
		if base == "" || base == "." {
			continue
		}
		if !strings.Contains(lower, base) {
			return false
		}
	}
	if len(verifyItems) == 0 {
		return responseMentionsNoVerification(response)
	}
	return donegate.OutputContainsVerificationSignals(response) || responseMentionsVerificationCommand(response, verifyItems)
}

func responseMentionsNoVerification(response string) bool {
	lower := strings.ToLower(response)
	markers := []string{
		"not verified",
		"unverified",
		"did not run",
		"didn't run",
		"could not run",
		"couldn't run",
		"not run tests",
		"not tested",
		"tests not run",
		"verification not run",
		"не провер",
		"тесты не",
	}
	for _, marker := range markers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// responseMentionsVerificationCommand handles cases where the response
// quotes the literal command (`go test ./internal/app`) but not the
// generic positive signal ("tests pass"). We check for the first
// verb-like token of each command — "go" alone would over-match so we
// look for "go test", "pytest", etc.
func responseMentionsVerificationCommand(response string, verifyItems []string) bool {
	lower := strings.ToLower(response)
	for _, item := range verifyItems {
		item = strings.ToLower(strings.TrimSpace(item))
		if item == "" {
			continue
		}
		head := item
		if idx := strings.IndexAny(head, " \t"); idx > 0 && idx < len(head) {
			// Keep "go test" / "npm test" / "cargo test" as the fingerprint
			// — skipping the first space lands us at the flag/target part.
			next := head[idx+1:]
			if sp := strings.IndexAny(next, " \t"); sp > 0 {
				head = head[:idx+1+sp]
			}
		}
		if head != "" && strings.Contains(lower, head) {
			return true
		}
	}
	return false
}

// uniquePaths de-duplicates while preserving order — callers pass slices
// that may contain the same file touched by read + edit + write.
func uniquePaths(paths []string) []string {
	seen := make(map[string]bool, len(paths))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}
