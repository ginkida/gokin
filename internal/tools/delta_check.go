package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/build"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"google.golang.org/genai"

	"gokin/internal/gitexec"
	"gokin/internal/logging"
)

const (
	deltaCheckDefaultTimeout   = 90 * time.Second
	deltaCheckDefaultMaxModule = 8
	deltaCheckOutputMaxChars   = 1200

	// deltaCheckBarrierGraceLimit is the number of mutating calls allowed
	// through the barrier after a failed delta-check before the block kicks
	// in for real. Without grace, multi-file workflows deadlock: the first
	// `write` of a new package whose imports point at sibling files that
	// haven't been created yet trips the build, blocks the second write, and
	// the model can't finish the work that would actually fix the build.
	//
	// 3 calls is enough for a typical "create new package" pattern (storage
	// + proxy + main wiring) without giving an unproductive model unlimited
	// rope. Re-tunable via config if it turns out to be too tight or too
	// loose in practice.
	deltaCheckBarrierGraceLimit = 3
)

var deltaCheckToolSet = map[string]bool{
	"write":    true,
	"edit":     true,
	"delete":   true,
	"mkdir":    true,
	"copy":     true,
	"move":     true,
	"batch":    true,
	"refactor": true,
}

type deltaCheckResult struct {
	Ran      bool
	Passed   bool
	Hash     string
	Summary  string
	Details  string
	Executed int
	Failed   int
	Skipped  int
}

type deltaCheckCommand struct {
	Key     string
	Dir     string
	Display string
	Command string
	Args    []string
	// BenignOutputs mark a non-zero exit as "nothing to check" rather than a
	// failure (e.g. a Go package whose files are all excluded by build tags).
	BenignOutputs []string
}

type deltaModuleTarget struct {
	Kind   string
	Dir    string
	Script string
	Runner string
}

func shouldRunDeltaCheckCall(call *genai.FunctionCall) bool {
	if call == nil || !deltaCheckToolSet[call.Name] {
		return false
	}
	switch call.Name {
	case "batch":
		return !GetBoolDefault(call.Args, "dry_run", false)
	case "refactor":
		op, _ := GetString(call.Args, "operation")
		return !strings.EqualFold(strings.TrimSpace(op), "find_refs")
	default:
		return true
	}
}

func (e *Executor) ensureDeltaBaseline(ctx context.Context) {
	e.deltaCheckMu.Lock()
	enabled := e.deltaCheckEnabled
	workDir := strings.TrimSpace(e.workspaceFor(ctx).WorkDir)
	captured := e.deltaBaselineCaptured
	e.deltaCheckMu.Unlock()

	if !enabled || workDir == "" || captured {
		return
	}

	paths, _, ok := e.deltaGitStatusPaths(ctx, workDir)

	e.deltaCheckMu.Lock()
	defer e.deltaCheckMu.Unlock()
	if e.deltaBaselineCaptured {
		return
	}
	e.deltaBaselineCaptured = true
	if e.deltaBaselinePaths == nil {
		e.deltaBaselinePaths = make(map[string]struct{})
	} else {
		for key := range e.deltaBaselinePaths {
			delete(e.deltaBaselinePaths, key)
		}
	}
	if ok {
		for path := range paths {
			e.deltaBaselinePaths[path] = struct{}{}
		}
	}
}

func (e *Executor) enforceDeltaCheckBarrier(ctx context.Context, call *genai.FunctionCall) (string, bool) {
	if !shouldRunDeltaCheckCall(call) {
		return "", false
	}

	e.ensureDeltaBaseline(ctx)

	e.deltaCheckMu.Lock()
	enabled := e.deltaCheckEnabled
	warnOnly := e.deltaCheckWarnOnly
	blocked := e.deltaCheckBlocked
	blockReason := e.deltaCheckBlockReason
	e.deltaCheckMu.Unlock()

	if !enabled || warnOnly || !blocked {
		return "", false
	}

	result := e.runDeltaCheck(ctx)
	if result.Passed || !result.Ran {
		return "", false
	}

	// Grace window: allow a limited number of mutating calls through after a
	// failed delta-check, so multi-file workflows (e.g. creating a new
	// package whose first file imports a sibling that doesn't exist yet) can
	// finish. The barrier only kicks in once grace is exhausted. See the
	// constant docstring for the rationale.
	e.deltaCheckMu.Lock()
	graced := e.deltaCheckGracedCalls
	if graced < deltaCheckBarrierGraceLimit {
		e.deltaCheckGracedCalls++
		e.deltaCheckMu.Unlock()
		logging.Debug("delta-check failed but within grace window — allowing call",
			"tool", call.Name,
			"graced", graced+1,
			"limit", deltaCheckBarrierGraceLimit)
		return "", false
	}
	e.deltaCheckMu.Unlock()

	// Grace exhausted — log at Info level so field reports of "model got
	// stuck" can be confirmed via grep without enabling debug logging.
	logging.Info("delta-check barrier engaged — grace exhausted",
		"tool", call.Name,
		"limit", deltaCheckBarrierGraceLimit,
		"summary", strings.TrimSpace(result.Summary))
	e.deltaCheckMu.Lock()
	e.deltaCheckBarrierRefused = true
	e.deltaCheckMu.Unlock()

	reason := strings.TrimSpace(blockReason)
	if reason == "" {
		reason = strings.TrimSpace(result.Summary)
	}
	if reason == "" {
		reason = "delta-check guard: previous changes still fail verification"
	} else if !strings.HasPrefix(strings.ToLower(reason), "delta-check guard:") {
		reason = "delta-check guard: " + reason
	}
	return reason, true
}

// A model can repair a failed build through an authorized Bash command. Only
// a fresh, successful check can clear a previously refused compiler barrier;
// final prose and a shell's exit code are not verification evidence.
func (e *Executor) verifyRecoveredDeltaCheck(ctx context.Context) error {
	e.deltaCheckMu.Lock()
	needed := e.deltaCheckEnabled && !e.deltaCheckWarnOnly && e.deltaCheckBarrierRefused
	pending := copyStringSet(e.deltaPendingPaths)
	if needed {
		e.deltaCheckLastResult = nil // Do not reuse a result from before the repair.
	}
	e.deltaCheckMu.Unlock()
	if !needed {
		return nil
	}
	result := e.runDeltaCheck(ctx)
	verified := result.Ran && result.Passed && result.Executed > 0 && result.Skipped == 0
	if !verified {
		e.deltaCheckMu.Lock()
		e.deltaCheckBarrierRefused = true
		e.deltaCheckBlocked = true
		if e.deltaPendingPaths == nil {
			e.deltaPendingPaths = make(map[string]struct{})
		}
		for path := range pending {
			e.deltaPendingPaths[path] = struct{}{}
		}
		e.deltaCheckMu.Unlock()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if verified {
		return nil
	}
	if !result.Ran || result.Executed == 0 || result.Skipped > 0 {
		return fmt.Errorf("final build verification unavailable after a delta-check refusal: %s", result.Summary)
	}
	return fmt.Errorf("final build verification failed after a delta-check refusal: %s\n%s", result.Summary, result.Details)
}

func (e *Executor) runDeltaCheckAfterMutation(ctx context.Context, call *genai.FunctionCall) *deltaCheckResult {
	if !shouldRunDeltaCheckCall(call) {
		return nil
	}

	e.ensureDeltaBaseline(ctx)
	e.addPendingDeltaTargets(ctx, call)
	result := e.runDeltaCheck(ctx)
	if !result.Ran {
		return nil
	}
	return &result
}

func (e *Executor) addPendingDeltaTargets(ctx context.Context, call *genai.FunctionCall) {
	if call == nil {
		return
	}
	workDir := strings.TrimSpace(e.workspaceFor(ctx).WorkDir)
	if workDir == "" {
		return
	}

	pending := make(map[string]struct{})

	// Previously the impact_gate's dependency graph resolved indirect targets;
	// with semantic search gone we fall back to explicit file paths from tool args.
	for _, raw := range extractFilePaths(call) {
		abs := raw
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(workDir, raw)
		}
		if rel, ok := deltaAbsToRel(workDir, abs); ok {
			pending[rel] = struct{}{}
		}
	}

	if len(pending) == 0 {
		return
	}

	e.deltaCheckMu.Lock()
	if e.deltaPendingPaths == nil {
		e.deltaPendingPaths = make(map[string]struct{})
	}
	for rel := range pending {
		e.deltaPendingPaths[rel] = struct{}{}
	}
	e.deltaCheckMu.Unlock()
}

func (e *Executor) runDeltaCheck(ctx context.Context) deltaCheckResult {
	e.deltaCheckMu.Lock()
	enabled := e.deltaCheckEnabled
	warnOnly := e.deltaCheckWarnOnly
	workDir := strings.TrimSpace(e.workspaceFor(ctx).WorkDir)
	timeout := e.deltaCheckTimeout
	maxModules := e.deltaCheckMaxModules
	lastHash := e.deltaCheckLastHash
	var cached deltaCheckResult
	hasCached := e.deltaCheckLastResult != nil
	if hasCached {
		cached = *e.deltaCheckLastResult
	}
	baselineCaptured := e.deltaBaselineCaptured
	baseline := copyStringSet(e.deltaBaselinePaths)
	pending := copyStringSet(e.deltaPendingPaths)
	e.deltaCheckMu.Unlock()

	if !enabled || workDir == "" {
		return deltaCheckResult{Ran: false, Passed: true}
	}
	if timeout <= 0 {
		timeout = deltaCheckDefaultTimeout
	}
	if maxModules <= 0 {
		maxModules = deltaCheckDefaultMaxModule
	}

	changed, hashSeed := e.collectDeltaChangedPaths(ctx, workDir, baselineCaptured, baseline, pending)
	commands := buildDeltaCheckCommands(workDir, changed, maxModules)

	if len(commands) == 0 {
		result := deltaCheckResult{
			Ran:     false,
			Passed:  true,
			Summary: "delta-check skipped: no supported modules in current change set",
		}
		e.commitDeltaCheckResult(result, warnOnly)
		return result
	}

	hash := hashDeltaCheckState(changed, commands, hashSeed)
	if hasCached && hash == lastHash {
		return cached
	}

	result := deltaCheckResult{
		Ran:    true,
		Passed: true,
		Hash:   hash,
	}

	failures := make([]string, 0)
	for _, check := range commands {
		runCtx, cancel := context.WithTimeout(ctx, timeout)
		cmd := exec.CommandContext(runCtx, check.Command, check.Args...)
		cmd.Dir = check.Dir
		cleanup, err := PrepareVerificationCommand(runCtx, cmd, e.workspaceFor(ctx).Registry, workDir, e.workspaceFor(ctx).SandboxPolicy)
		var output []byte
		// Arbitrary project build/test commands spawn children — a timeout
		// must kill the whole group, not orphan them (orphaned-`yes` class).
		KillProcessGroupOnCancel(cmd)
		if err == nil {
			output, err = cmd.CombinedOutput()
			cleanup()
		}
		cancel()

		outputText := strings.TrimSpace(string(output))
		if err != nil {
			// A load refusal hides every other package in the same invocation,
			// so it may only be forgiven when it is the sole target.
			if isDeltaCheckCommandMissing(err) || (len(check.Args) == 2 && deltaOutputIsBenign(outputText, check.BenignOutputs)) {
				result.Skipped++
				continue
			}
			result.Failed++
			result.Passed = false
			failures = append(failures, fmt.Sprintf(
				"%s in %s failed: %s\n%s",
				check.Display,
				check.Dir,
				trimDeltaOutput(err.Error(), 280),
				trimDeltaOutput(outputText, deltaCheckOutputMaxChars),
			))
			continue
		}
		result.Executed++
	}

	total := len(commands)
	if result.Passed {
		result.Summary = fmt.Sprintf(
			"delta-check passed: %d/%d checks succeeded%s",
			result.Executed,
			total,
			deltaSkipSuffix(result.Skipped),
		)
	} else {
		result.Summary = fmt.Sprintf(
			"delta-check failed: %d/%d checks failed%s",
			result.Failed,
			total,
			deltaSkipSuffix(result.Skipped),
		)
		result.Details = strings.Join(failures, "\n\n")
	}

	e.commitDeltaCheckResult(result, warnOnly)
	return result
}

func (e *Executor) commitDeltaCheckResult(result deltaCheckResult, warnOnly bool) {
	e.deltaCheckMu.Lock()
	defer e.deltaCheckMu.Unlock()

	copyResult := result
	e.deltaCheckLastHash = result.Hash
	e.deltaCheckLastResult = &copyResult

	if result.Passed || !result.Ran || warnOnly {
		e.deltaCheckBlocked = false
		e.deltaCheckBlockReason = ""
		// Successful/skip verification drains pending set + grace counter.
		// Next failure starts with a fresh grace window.
		e.deltaPendingPaths = make(map[string]struct{})
		e.deltaCheckGracedCalls = 0
		e.deltaCheckBarrierRefused = false
		return
	}

	wasBlocked := e.deltaCheckBlocked
	e.deltaCheckBlocked = true
	e.deltaCheckBlockReason = strings.TrimSpace(result.Summary)
	if detail := strings.TrimSpace(result.Details); detail != "" {
		e.deltaCheckBlockReason += "\n" + trimDeltaOutput(detail, 900)
	}
	// Reset the grace counter on the FIRST failure of a cycle. If we were
	// already blocked and remain blocked, leave the counter alone so the
	// barrier still kicks in after the configured limit. Otherwise a model
	// stuck in a loop could rotate between "barrier blocks", "delta re-runs
	// from runDeltaCheckAfterMutation, still failing", "barrier resets
	// counter", "barrier blocks again" — exactly the deadlock we wanted to
	// prevent in the first place.
	if !wasBlocked {
		e.deltaCheckGracedCalls = 0
	}
}

func (e *Executor) collectDeltaChangedPaths(
	ctx context.Context,
	workDir string,
	baselineCaptured bool,
	baseline map[string]struct{},
	pending map[string]struct{},
) ([]string, string) {
	changedSet := make(map[string]struct{})
	for rel := range pending {
		if normalized := normalizeDeltaRelPath(rel); normalized != "" {
			changedSet[normalized] = struct{}{}
		}
	}

	hashSeed := ""
	if statusPaths, statusText, ok := e.deltaGitStatusPaths(ctx, workDir); ok {
		if baselineCaptured {
			for rel := range statusPaths {
				if _, exists := baseline[rel]; exists {
					continue
				}
				changedSet[rel] = struct{}{}
			}
		} else {
			for rel := range statusPaths {
				changedSet[rel] = struct{}{}
			}
		}
		hashSeed = statusText
	}

	changed := make([]string, 0, len(changedSet))
	for rel := range changedSet {
		changed = append(changed, rel)
	}
	sort.Strings(changed)

	if hashSeed == "" {
		hashSeed = deltaLocalSignature(workDir, changed)
	}
	return changed, hashSeed
}

func (e *Executor) deltaGitStatusPaths(ctx context.Context, workDir string) (map[string]struct{}, string, bool) {
	paths := make(map[string]struct{})
	if strings.TrimSpace(workDir) == "" {
		return paths, "", false
	}

	runGit := func(args ...string) ([]byte, error) {
		cmd := gitexec.CommandContext(ctx, append([]string{"-C", workDir}, args...)...)
		cmd.Dir = workDir
		prepare := func(cmd *exec.Cmd) (func(), error) {
			return PrepareVerificationCommand(ctx, cmd, e.workspaceFor(ctx).Registry, workDir, e.workspaceFor(ctx).SandboxPolicy)
		}
		if err := gitexec.SecureSandboxed(ctx, cmd, prepare); err != nil {
			return nil, err
		}
		cleanup, err := prepare(cmd)
		if err != nil {
			return nil, err
		}
		defer cleanup()
		KillProcessGroupOnCancel(cmd)
		return cmd.CombinedOutput()
	}
	if out, err := runGit("rev-parse", "--is-inside-work-tree"); err != nil ||
		!strings.EqualFold(strings.TrimSpace(string(out)), "true") {
		return paths, "", false
	}

	out, err := runGit("status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return paths, "", false
	}

	text := strings.TrimSpace(string(out))
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if len(line) > 3 {
			line = strings.TrimSpace(line[3:])
		}
		if strings.Contains(line, " -> ") {
			parts := strings.Split(line, " -> ")
			line = parts[len(parts)-1]
		}
		line = strings.Trim(line, `"`)
		if rel := normalizeDeltaRelPath(line); rel != "" {
			paths[rel] = struct{}{}
		}
	}

	return paths, text, true
}

func buildDeltaCheckCommands(workDir string, changed []string, maxModules int) []deltaCheckCommand {
	if len(changed) == 0 {
		return nil
	}
	if maxModules <= 0 {
		maxModules = deltaCheckDefaultMaxModule
	}

	targets := make(map[string]deltaModuleTarget)
	goPackages := make(map[string]map[string]bool)
	for _, rel := range changed {
		target, ok := detectDeltaModuleTarget(workDir, rel)
		if !ok {
			continue
		}
		key := target.Kind + "|" + target.Dir
		if target.Kind == "node" {
			key += "|" + target.Runner + "|" + target.Script
		}
		if target.Kind == "go" {
			pattern, relevant := goDeltaPackagePattern(workDir, target.Dir, rel)
			if !relevant {
				continue
			}
			if goPackages[key] == nil {
				goPackages[key] = make(map[string]bool)
			}
			goPackages[key][pattern] = true
		}
		if _, exists := targets[key]; !exists {
			targets[key] = target
		}
	}

	keys := make([]string, 0, len(targets))
	for key := range targets {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if len(keys) > maxModules {
		keys = keys[:maxModules]
	}

	commands := make([]deltaCheckCommand, 0, len(keys))
	for _, key := range keys {
		target := targets[key]
		switch target.Kind {
		case "go":
			patterns := goDeltaBuildPatterns(goPackages[key])
			commands = append(commands, deltaCheckCommand{
				Key:           key,
				Dir:           target.Dir,
				Display:       "go build " + strings.Join(patterns, " "),
				Command:       "go",
				Args:          append([]string{"build"}, patterns...),
				BenignOutputs: goDeltaBenignOutputs,
			})
		case "rust":
			commands = append(commands, deltaCheckCommand{
				Key:     key,
				Dir:     target.Dir,
				Display: "cargo check --all-targets",
				Command: "cargo",
				Args:    []string{"check", "--all-targets"},
			})
		case "python":
			commands = append(commands, deltaCheckCommand{
				Key:     key,
				Dir:     target.Dir,
				Display: "python3 -m compileall -q .",
				Command: "python3",
				Args:    []string{"-m", "compileall", "-q", "."},
			})
		case "java_maven":
			commands = append(commands, deltaCheckCommand{
				Key:     key,
				Dir:     target.Dir,
				Display: "mvn -q -DskipTests verify",
				Command: "mvn",
				Args:    []string{"-q", "-DskipTests", "verify"},
			})
		case "java_gradle":
			gradleCmd := "gradle"
			if fileExists(filepath.Join(target.Dir, "gradlew")) {
				gradleCmd = "./gradlew"
			}
			commands = append(commands, deltaCheckCommand{
				Key:     key,
				Dir:     target.Dir,
				Display: gradleCmd + " -q build -x test",
				Command: gradleCmd,
				Args:    []string{"-q", "build", "-x", "test"},
			})
		case "node":
			command, args := nodeDeltaRunnerCommand(target.Runner, target.Script)
			commands = append(commands, deltaCheckCommand{
				Key:     key,
				Dir:     target.Dir,
				Display: command + " " + strings.Join(args, " "),
				Command: command,
				Args:    args,
			})
		}
	}

	return commands
}

// goDeltaBenignOutputs are `go build <dir>` refusals that mean the package has
// nothing for this platform to compile — `./...` skipped such dirs silently.
var goDeltaBenignOutputs = []string{
	"build constraints exclude all Go files",
	"no non-test Go files",
}

// goDeltaPackagePattern maps one changed path to the `go build` pattern that
// covers it. Building only the touched packages (plus their dependencies) is
// what makes the post-edit check fast: `./...` after an edit to a low-level
// package recompiles every dependent (~30s on gokin itself, ~5s for the one
// package). Breakage in reverse dependencies is left to the done-gate's full
// build/vet/test at the end of the turn. Module metadata, directories and
// vanished paths fall back to `./...`; `_test.go` files are not compiled by
// `go build` at all, so they contribute nothing (relevant=false).
func goDeltaPackagePattern(workDir, moduleDir, relPath string) (pattern string, relevant bool) {
	abs := filepath.Join(workDir, filepath.FromSlash(normalizeDeltaRelPath(relPath)))
	base := filepath.Base(abs)
	switch base {
	case "go.mod", "go.sum", "go.work", "go.work.sum":
		return "./...", true
	}
	if !strings.HasSuffix(base, ".go") {
		return "./...", true
	}
	if strings.HasSuffix(base, "_test.go") {
		return "", false
	}
	dir := filepath.Dir(abs)
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return "./...", true
	}
	rel, err := filepath.Rel(moduleDir, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "./...", true
	}
	// A directory with nothing buildable for this platform (all files behind
	// build tags, or tests only) makes `go build <dir>` abort at package load
	// BEFORE compiling the other listed packages — so it must never reach the
	// command line, or a real error elsewhere would be masked.
	if _, err := build.Default.ImportDir(dir, 0); err != nil {
		var noGo *build.NoGoError
		if errors.As(err, &noGo) {
			return "", false
		}
	}
	if rel == "." {
		return ".", true
	}
	return "./" + filepath.ToSlash(rel), true
}

func goDeltaBuildPatterns(set map[string]bool) []string {
	if len(set) == 0 || set["./..."] {
		return []string{"./..."}
	}
	patterns := make([]string, 0, len(set))
	for pattern := range set {
		patterns = append(patterns, pattern)
	}
	sort.Strings(patterns)
	return patterns
}

func detectDeltaModuleTarget(workDir, relPath string) (deltaModuleTarget, bool) {
	relPath = normalizeDeltaRelPath(relPath)
	if relPath == "" {
		return deltaModuleTarget{}, false
	}

	workAbs, err := filepath.Abs(workDir)
	if err != nil {
		return deltaModuleTarget{}, false
	}

	absPath := filepath.Join(workAbs, filepath.FromSlash(relPath))
	startDir := absPath
	if info, statErr := os.Stat(absPath); statErr != nil || !info.IsDir() {
		startDir = filepath.Dir(absPath)
	}

	for dir := startDir; ; dir = filepath.Dir(dir) {
		if relToRoot, relErr := filepath.Rel(workAbs, dir); relErr != nil || relToRoot == ".." || strings.HasPrefix(relToRoot, ".."+string(filepath.Separator)) {
			break
		}

		switch {
		case fileExists(filepath.Join(dir, "go.mod")):
			return deltaModuleTarget{Kind: "go", Dir: dir}, true
		case fileExists(filepath.Join(dir, "Cargo.toml")):
			return deltaModuleTarget{Kind: "rust", Dir: dir}, true
		case fileExists(filepath.Join(dir, "pom.xml")):
			return deltaModuleTarget{Kind: "java_maven", Dir: dir}, true
		case fileExists(filepath.Join(dir, "build.gradle")), fileExists(filepath.Join(dir, "build.gradle.kts")), fileExists(filepath.Join(dir, "gradlew")):
			return deltaModuleTarget{Kind: "java_gradle", Dir: dir}, true
		case fileExists(filepath.Join(dir, "pyproject.toml")), fileExists(filepath.Join(dir, "requirements.txt")), fileExists(filepath.Join(dir, "setup.py")):
			return deltaModuleTarget{Kind: "python", Dir: dir}, true
		case fileExists(filepath.Join(dir, "package.json")):
			runner := detectNodeRunner(dir)
			script := selectNodeDeltaScript(filepath.Join(dir, "package.json"))
			if script == "" {
				return deltaModuleTarget{}, false
			}
			return deltaModuleTarget{Kind: "node", Dir: dir, Runner: runner, Script: script}, true
		}

		if dir == workAbs {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
	}

	return deltaModuleTarget{}, false
}

func selectNodeDeltaScript(packageJSONPath string) string {
	data, err := os.ReadFile(packageJSONPath)
	if err != nil {
		return ""
	}
	var payload struct {
		Scripts map[string]string `json:"scripts"`
	}
	if err := json.Unmarshal(data, &payload); err != nil {
		return ""
	}
	if len(payload.Scripts) == 0 {
		return ""
	}

	lowerScripts := make(map[string]string, len(payload.Scripts))
	for key, body := range payload.Scripts {
		k := strings.ToLower(strings.TrimSpace(key))
		body = strings.TrimSpace(body)
		if k == "" || body == "" {
			continue
		}
		lowerScripts[k] = body
	}

	order := []string{"lint", "lint:ci", "typecheck", "check-types", "tsc", "check", "build", "build:ci"}
	for _, script := range order {
		body, ok := lowerScripts[script]
		if !ok {
			continue
		}
		if isLikelyNoopScript(body) {
			continue
		}
		return script
	}
	return ""
}

func detectNodeRunner(path string) string {
	for dir := path; ; dir = filepath.Dir(dir) {
		switch {
		case fileExists(filepath.Join(dir, "pnpm-lock.yaml")):
			return "pnpm"
		case fileExists(filepath.Join(dir, "yarn.lock")):
			return "yarn"
		case fileExists(filepath.Join(dir, "bun.lockb")), fileExists(filepath.Join(dir, "bun.lock")):
			return "bun"
		case fileExists(filepath.Join(dir, "package-lock.json")), fileExists(filepath.Join(dir, "npm-shrinkwrap.json")):
			return "npm"
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
	}
	return "npm"
}

func nodeDeltaRunnerCommand(runner, script string) (string, []string) {
	switch runner {
	case "pnpm":
		return "pnpm", []string{"-s", "run", script}
	case "yarn":
		return "yarn", []string{"-s", "run", script}
	case "bun":
		return "bun", []string{"run", script}
	default:
		return "npm", []string{"run", "-s", script}
	}
}

func normalizeDeltaRelPath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	path = filepath.ToSlash(filepath.Clean(path))
	path = strings.TrimPrefix(path, "./")
	path = strings.TrimPrefix(path, "/")
	if path == "." || path == "" || path == ".." || strings.HasPrefix(path, "../") {
		return ""
	}
	return path
}

func deltaAbsToRel(workDir, absPath string) (string, bool) {
	absPath, err := filepath.Abs(absPath)
	if err != nil {
		return "", false
	}
	workAbs, err := filepath.Abs(workDir)
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(workAbs, absPath)
	if err != nil {
		return "", false
	}
	rel = normalizeDeltaRelPath(rel)
	if rel == "" {
		return "", false
	}
	return rel, true
}

func deltaLocalSignature(workDir string, relPaths []string) string {
	if len(relPaths) == 0 {
		return "local:empty"
	}
	signatures := make([]string, 0, len(relPaths))
	for _, rel := range relPaths {
		abs := filepath.Join(workDir, filepath.FromSlash(rel))
		info, err := os.Stat(abs)
		if err != nil {
			signatures = append(signatures, rel+":missing")
			continue
		}
		signatures = append(signatures, fmt.Sprintf("%s:%d:%d", rel, info.Size(), info.ModTime().UnixNano()))
	}
	sort.Strings(signatures)
	return strings.Join(signatures, "|")
}

func hashDeltaCheckState(changed []string, commands []deltaCheckCommand, hashSeed string) string {
	payload := make([]string, 0, len(changed)+len(commands)+1)
	payload = append(payload, hashSeed)
	payload = append(payload, changed...)
	for _, cmd := range commands {
		payload = append(payload, cmd.Key+"|"+cmd.Dir+"|"+cmd.Display)
	}
	sum := sha256.Sum256([]byte(strings.Join(payload, "\n")))
	return hex.EncodeToString(sum[:])
}

func trimDeltaOutput(content string, maxChars int) string {
	content = strings.TrimSpace(content)
	if content == "" {
		return ""
	}
	runes := []rune(content)
	if maxChars <= 0 || len(runes) <= maxChars {
		return content
	}
	return string(runes[:maxChars]) + "\n... (truncated)"
}

// trimOutputKeepEnds caps content at maxChars runes keeping the head AND the
// tail (1/3 + 2/3). For build/lint output the head carries the invocation
// context while many toolchains (node/webpack, python) print the fatal error
// LAST — a head-only trim (trimDeltaOutput) hands the model maxChars of
// progress noise with the actual failure cut off.
func trimOutputKeepEnds(content string, maxChars int) string {
	content = strings.TrimSpace(content)
	if content == "" {
		return ""
	}
	runes := []rune(content)
	if maxChars <= 0 || len(runes) <= maxChars {
		return content
	}
	head := maxChars / 3
	tail := maxChars - head
	return string(runes[:head]) +
		fmt.Sprintf("\n... (%d chars elided) ...\n", len(runes)-maxChars) +
		string(runes[len(runes)-tail:])
}

func deltaSkipSuffix(skipped int) string {
	if skipped <= 0 {
		return ""
	}
	return fmt.Sprintf(", %d skipped", skipped)
}

func isLikelyNoopScript(script string) bool {
	script = strings.ToLower(strings.TrimSpace(script))
	if script == "" {
		return true
	}
	switch script {
	case "true", ":", "exit 0":
		return true
	}
	return strings.Contains(script, "no test specified")
}

func isDeltaCheckCommandMissing(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, exec.ErrNotFound) {
		return true
	}
	var execErr *exec.Error
	if errors.As(err, &execErr) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "executable file not found") || strings.Contains(msg, "no such file or directory")
}

func copyStringSet(src map[string]struct{}) map[string]struct{} {
	if len(src) == 0 {
		return map[string]struct{}{}
	}
	dst := make(map[string]struct{}, len(src))
	for key := range src {
		dst[key] = struct{}{}
	}
	return dst
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func deltaOutputIsBenign(output string, benign []string) bool {
	if output == "" || len(benign) == 0 {
		return false
	}
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		matched := false
		for _, marker := range benign {
			if strings.Contains(line, marker) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func logDeltaCheckFailure(result deltaCheckResult) {
	if result.Passed {
		return
	}
	logging.Warn("delta-check failed",
		"summary", result.Summary,
		"failed", result.Failed,
		"executed", result.Executed,
		"skipped", result.Skipped,
	)
}
