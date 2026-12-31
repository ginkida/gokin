package permission

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"gokin/internal/gitexec"

	"gokin/internal/cache"
)

// PromptHandler is a function that prompts the user for permission.
// It receives a request and returns the user's decision.
type PromptHandler func(ctx context.Context, req *Request) (Decision, error)

// Manager handles permission checks and session caching.
type Manager struct {
	rules           *Rules
	enabled         bool
	dontAsk         bool
	revision        uint64
	sdkMode         string
	sdkModeRevision uint64
	sdkModeContext  context.Context
	cancelSDKMode   context.CancelFunc

	// parent/overrides turn this manager into a bounded invocation capability
	// (approved plan step). The parent remains the revocation authority: policy
	// changes and session-deny decisions are observed dynamically, while parent
	// session-allow decisions are deliberately not inherited.
	parent         *Manager
	overrides      map[string]Level
	skillOverrides bool
	parentRevision uint64

	// All lists are immutable once installed. Scoped managers inherit the
	// effective policy and refresh it whenever the parent changes.
	launchRules RunToolRules
	sdkRules    RunToolRules
	runRules    RunToolRules
	filePolicy  FileToolPolicy

	// Session cache for "allow for session" and "deny for session" decisions
	sessionCache *cache.LRUCache[string, cachedDecision]

	// Prompt handler for asking the user
	promptHandler PromptHandler

	mu sync.RWMutex
}

// cachedDecision binds reusable authority to the policy revision under which
// it was granted. A config change can therefore never revive stale approval.
type cachedDecision struct {
	Decision Decision
	Revision uint64
}

// NewManager creates a new permission manager.
func NewManager(rules *Rules, enabled bool) *Manager {
	if rules == nil {
		rules = DefaultRules()
	}

	return &Manager{
		rules:        cloneRules(rules),
		enabled:      enabled,
		revision:     1,
		sessionCache: cache.NewLRUCache[string, cachedDecision](1000, 24*time.Hour),
	}
}

// SetPromptHandler sets the function to call when user input is needed.
func (m *Manager) SetPromptHandler(handler PromptHandler) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.promptHandler = handler
}

// WithPolicyOverrides creates an invocation-local permission scope. It keeps
// the effective enabled state and prompt handler, defensively copies rules,
// applies only the supplied overrides, and deliberately does not inherit
// session decisions. Overrides are monotonic: an explicit/effective deny is a
// hard ceiling and can never be weakened by an invocation-local capability.
// This is suitable for bounded capabilities such as one approved plan step
// without turning approval into global session authority.
func (m *Manager) WithPolicyOverrides(overrides map[string]Level) *Manager {
	return m.withPolicyOverrides(overrides, false)
}

func (m *Manager) withPolicyOverrides(overrides map[string]Level, skillOverrides bool) *Manager {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	rules := m.rules
	enabled := m.enabled
	dontAsk := m.dontAsk
	sdkMode := m.sdkMode
	handler := m.promptHandler
	parentRevision := m.revision
	runRules := m.runRules
	filePolicy := m.filePolicy
	m.mu.RUnlock()
	scoped := NewManager(rules, enabled)
	scoped.parent = m
	scoped.overrides = clonePolicyOverrides(overrides)
	scoped.skillOverrides = skillOverrides
	scoped.applyPolicyOverrides(scoped.rules, filePolicy.ManagedOnly)
	scoped.parentRevision = parentRevision
	scoped.runRules = runRules
	scoped.filePolicy = filePolicy
	scoped.dontAsk = dontAsk
	scoped.sdkMode = sdkMode
	scoped.SetPromptHandler(handler)
	return scoped
}

func (m *Manager) applyPolicyOverrides(rules *Rules, managedOnly bool) {
	if managedOnly && m.skillOverrides {
		return
	}
	for tool, level := range m.overrides {
		if rules.GetPolicy(tool) != LevelDeny {
			rules.SetPolicy(tool, level)
		}
	}
}

// adoptSessionAuthorityFrom makes a scoped manager write and read the parent's
// reusable session decisions instead of a throwaway cache of its own.
//
// Used only by the turn-scoped skill-grant path. A "Deny for session" /
// "Allow for session" the user picks while a skill grant is active is a
// decision about that tool invocation, not about the skill — dropping it on the
// per-call scoped manager meant the choice silently evaporated and the user was
// asked again on the very next identical call.
//
// The parent's revision is adopted with the cache so both managers agree on
// which generation an entry belongs to; a parent Forget/ClearSession bumps that
// revision and correctly invalidates anything this short-lived scope wrote.
//
// Deliberately NOT folded into WithPolicyOverrides: the plan-step bounded
// capability uses that constructor and must keep NOT inheriting parent
// session-allow decisions.
func (m *Manager) adoptSessionAuthorityFrom(parent *Manager) {
	if m == nil || parent == nil {
		return
	}
	parent.mu.RLock()
	cache := parent.sessionCache
	revision := parent.revision
	parent.mu.RUnlock()
	if cache == nil {
		return
	}
	m.mu.Lock()
	m.sessionCache = cache
	m.revision = revision
	m.mu.Unlock()
}

func clonePolicyOverrides(overrides map[string]Level) map[string]Level {
	if len(overrides) == 0 {
		return nil
	}
	clone := make(map[string]Level, len(overrides))
	for tool, level := range overrides {
		clone[tool] = level
	}
	return clone
}

// refreshFromParent makes an invocation-local manager follow the live parent
// policy without inheriting ambient session allows. It returns a hard/session
// deny when the parent has revoked this exact invocation.
func (m *Manager) refreshFromParent(ctx context.Context, toolName string, args map[string]any, workDir string) *Response {
	if m == nil || m.parent == nil {
		return nil
	}
	parent := m.parent
	// Temporary grants can wrap a plan or skill scope. Refresh every ancestor
	// so a nested grant never revives older permissions from its parent.
	ancestorDeny := parent.refreshFromParent(ctx, toolName, args, workDir)
	parent.mu.RLock()
	rules := cloneRules(parent.rules)
	enabled := parent.enabled
	dontAsk := parent.dontAsk
	sdkMode := parent.sdkMode
	handler := parent.promptHandler
	parentRevision := parent.revision
	runRules := parent.runRules
	filePolicy := parent.filePolicy
	if rules == nil {
		rules = DefaultRules()
	}

	// Synchronize effective rules/handler first. Any local reusable decision is
	// revision-bound and therefore becomes unusable as soon as parent policy
	// changes; clearing reclaims it eagerly.
	m.mu.Lock()
	changed := m.parentRevision != parentRevision ||
		m.enabled != enabled ||
		m.dontAsk != dontAsk
	if changed {
		effective := cloneRules(rules)
		m.applyPolicyOverrides(effective, filePolicy.ManagedOnly)
		m.rules = effective
		m.enabled = enabled
		m.dontAsk = dontAsk
		m.sdkMode = sdkMode
		m.runRules = runRules
		m.filePolicy = filePolicy
		m.parentRevision = parentRevision
		m.revision++
	}
	m.promptHandler = handler
	m.mu.Unlock()
	parent.mu.RUnlock()
	if changed {
		m.sessionCache.Clear()
	}

	if ancestorDeny != nil {
		return ancestorDeny
	}
	if !enabled {
		return nil
	}
	if invocationToolPolicy(ctx, rules, toolName) == LevelDeny {
		return &Response{Allowed: false, Decision: DecisionDeny, Reason: "Tool is not permitted by parent configuration"}
	}

	// A parent session denial is a revocation floor. Parent session ALLOW is not
	// consulted: plan-step capabilities and their approvals stay invocation-local.
	key := parent.cacheKeyWithWorkDir(invocationCacheTool(ctx, toolName), args, workDir)
	if cached, ok := parent.sessionCache.Get(key); ok && cached.Revision == parentRevision && cached.Decision == DecisionDenySession {
		return &Response{Allowed: false, Decision: DecisionDenySession, Reason: "Denied for parent session"}
	}

	return nil
}

// cacheKey generates a cache key for a tool invocation.
// For sensitive tools, the key includes a hash of relevant arguments.
func (m *Manager) cacheKey(toolName string, args map[string]any) string {
	return m.cacheKeyWithWorkDir(toolName, args, "")
}

func (m *Manager) cacheKeyWithWorkDir(toolName string, args map[string]any, workDir string) string {
	cacheTool := toolName
	if _, canonical, ok := strings.Cut(toolName, "\x00"); ok {
		cacheTool = canonical
	}
	// Approval to hand a file on also names a destination, so it keeps the full-args key.
	if paths := sensitiveReadPaths(cacheTool, args, workDir); len(paths) > 0 && !releasesCredentialFile(cacheTool) {
		payload, _ := json.Marshal(paths)
		return fmt.Sprintf("%s:credential:%s", toolName, payload)
	}
	switch toolName {
	case "write", "edit":
		// These tools execute file_path; ignore unrelated extra fields so they
		// cannot redirect the cache key away from the path being authorized.
		if path, ok := args["file_path"].(string); ok {
			if !filepath.IsAbs(path) && workDir != "" {
				path = filepath.Join(workDir, path)
			}
			path = filepath.Clean(path)
			return fmt.Sprintf("%s:%s", toolName, path)
		}
	}
	// Bash (including its injected cwd/env execution scope), MCP, unknown and
	// third-party tools may have argument-dependent effects. Scope reusable
	// decisions to the complete canonical invocation.
	if len(args) > 0 {
		payload, err := json.Marshal(args) // encoding/json sorts string map keys.
		if err != nil {
			payload = []byte(fmt.Sprintf("%#v", args))
		}
		hash := sha256.Sum256(payload)
		return fmt.Sprintf("%s:%x", toolName, hash[:8])
	}
	return toolName
}

// Check checks if a tool is allowed to execute.
// Returns a Response indicating whether execution is allowed.
func (m *Manager) Check(ctx context.Context, toolName string, args map[string]any) (*Response, error) {
	requirement := toolRequirementFor(ctx, toolName, args)
	if !requirement.Valid() || requirement != nil && requirement.Decision == "deny" {
		return &Response{Allowed: false, Decision: DecisionDeny, Reason: "Tool is denied by its server policy or that policy changed"}, nil
	}
	mandatoryAsk := requirement != nil && requirement.Decision == "ask"
	workDir := WorkDirFromContext(ctx)
	if denied := m.refreshFromParent(ctx, toolName, args, workDir); denied != nil {
		return denied, nil
	}
	// Snapshot config fields under lock to avoid races with SetEnabled/SetRules
	m.mu.RLock()
	enabled := m.enabled
	dontAsk := m.dontAsk
	rules := m.rules
	sdkMode := m.sdkMode
	revision := m.revision
	runRules := m.runRules
	filePolicy := m.filePolicy
	m.mu.RUnlock()

	if sdkMode != "" {
		enabled = true
		dontAsk = sdkMode == "dontAsk"
	}

	// Explicit run deny rules remain authoritative even in bypassPermissions:
	// the user supplied both flags for this invocation, and the narrower rule
	// must win. Bare/wildcard denies are also removed from model schemas by the
	// CLI wiring; this runtime check blocks hallucinated and late-added tools.
	if TemporaryToolRulesDenyWithIdentity(ctx, runRules.Deny, toolName, args, workDir) {
		return &Response{
			Allowed:  false,
			Decision: DecisionDeny,
			Reason:   "Tool is denied by a run-scoped CLI rule",
		}, nil
	}
	if filePolicy.matches(ctx, LevelDeny, toolName, args, workDir) {
		return &Response{Allowed: false, Decision: DecisionDeny, Reason: "Tool is denied by a settings-file permission rule"}, nil
	}
	if toolName == "notebook_edit" {
		readArgs := map[string]any{"file_path": args["notebook_path"]}
		if rules.GetPolicy("read") == LevelDeny ||
			TemporaryToolRulesDenyWithIdentity(ctx, runRules.Deny, "read", readArgs, workDir) ||
			filePolicy.matches(ctx, LevelDeny, "read", readArgs, workDir) {
			return &Response{Allowed: false, Decision: DecisionDeny, Reason: "Notebook content is denied by Read policy"}, nil
		}
	}
	var bashTargets []bashFileTarget
	if toolName == "bash" && hasBashFileRules(runRules, filePolicy) {
		bashTargets = bashFileTargets(args, workDir)
		if bashTargetsMatch(ctx, bashTargets, LevelDeny, runRules.Deny, filePolicy, workDir) {
			return &Response{Allowed: false, Decision: DecisionDeny, Reason: "Bash file access is denied by a permission rule"}, nil
		}
	}
	runAsk := TemporaryToolRulesDenyWithIdentity(ctx, runRules.Ask, toolName, args, workDir) ||
		filePolicy.matches(ctx, LevelAsk, toolName, args, workDir) ||
		bashTargetsMatch(ctx, bashTargets, LevelAsk, runRules.Ask, filePolicy, workDir)

	sensitivePaths := sensitiveInvocationPaths(canonicalInvocationTool(ctx, toolName), args, workDir, runRules.Allow)
	credentialRead := len(sensitivePaths) > 0
	// The credential confirmation floor also applies in bypass mode.
	if !enabled && !credentialRead && !mandatoryAsk && !runAsk {
		return &Response{Allowed: true, Decision: DecisionAllow}, nil
	}

	// Get policy from rules
	policy := sdkModeToolPolicy(ctx, sdkMode, rules, toolName)
	if !enabled {
		policy = LevelAllow
	}
	if direct, _ := ctx.Value(directHostReadKey{}).(bool); direct {
		allowed := policy == LevelAllow && !credentialRead && !mandatoryAsk && !runAsk
		decision := DecisionDeny
		if allowed {
			decision = DecisionAllow
		}
		return &Response{Allowed: allowed, Decision: decision}, nil
	}
	// Explicit deny is the hard policy boundary and always wins over a cached
	// decision made under an earlier/more-permissive configuration.
	if policy == LevelDeny {
		return &Response{
			Allowed:  false,
			Decision: DecisionDeny,
			Reason:   "Tool is not permitted by configuration",
		}, nil
	}
	if sdkMode == "plan" && IsSDKPlanFileTool(toolName) {
		if !SDKPlanFileReviewAvailable(ctx) {
			return &Response{Allowed: false, Decision: DecisionDeny, Reason: "File edits in SDK plan mode require a local host callback"}, nil
		}
		return m.askUser(ctx, toolName, args, workDir, revision)
	}
	if sdkMode == "plan" && toolName == "bash" {
		targets := sdkPlanBashTargets(ctx, args, workDir)
		if targets == nil || mandatoryAsk || runAsk || hookDecisionFor(ctx, toolName, args) == "ask" ||
			slices.ContainsFunc(targets, func(target bashFileTarget) bool {
				return sdkPlanReadDenied(ctx, target, workDir, rules, runRules, filePolicy)
			}) {
			return &Response{Allowed: false, Decision: DecisionDeny, Reason: "SDK plan mode permits only eligible read-only Bash commands"}, nil
		}
		return &Response{Allowed: true, Decision: DecisionAllow, bashCurrent: func(execution context.Context) bool {
			ctx := gitexec.WithPlanDirectory(ctx, gitexec.PlanDirectory(execution))
			current := sdkPlanBashTargets(ctx, args, workDir)
			return current != nil && slices.Equal(targets, current)
		}}, nil
	}

	// Run-scoped allows are pre-approvals, not capability grants. Config deny
	// above still wins, and elevated Bash calls still reach the confirmation
	// floor below.
	runAllowed := invocationToolAllowed(ctx, runRules.Allow, toolName, args, workDir) ||
		filePolicy.matches(ctx, LevelAllow, toolName, args, workDir)
	if credentialRead {
		credentialTool, sendAllowed := canonicalInvocationTool(ctx, toolName), true
		if releasesCredentialFile(credentialTool) {
			// A Read rule releases the file, never the upload or copy itself.
			credentialTool, sendAllowed = "read", runAllowed || policy == LevelAllow
		}
		runAllowed = sendAllowed && sensitiveReadRunAllowed(runRules.Allow, credentialTool, sensitivePaths, workDir)
	}
	// Accepting edits in general does not accept the project files whose
	// commands and settings take effect outside the sandbox. A tool the user
	// allowed by a rule stays allowed; natively the mode leaves no such mark.
	if policy == LevelAllow && !runAllowed && m.acceptsEdits() &&
		(sdkMode == "" || invocationToolPolicy(ctx, rules, toolName) != LevelAllow) &&
		protectedEditTarget(toolName, args, workDir) != "" {
		policy = LevelAsk
	}
	forceAsk := runAsk || mandatoryAsk || hookDecisionFor(ctx, toolName, args) == "ask" ||
		sdkMode == "bypassPermissions" && policy == LevelAsk
	if sdkMode == "acceptEdits" && toolName == "bash" && policy == LevelAsk && !forceAsk && !credentialRead &&
		!filePolicy.ManagedOnly && !isElevatedBash(toolName, args) {
		targets := approvedBashEditTargets(ctx, args, workDir)
		if len(targets) > 0 && !bashTargetsMatch(ctx, targets, LevelAsk, runRules.Ask, filePolicy, workDir) {
			if bashTargetsMatch(ctx, targets, LevelDeny, runRules.Deny, filePolicy, workDir) {
				return &Response{Allowed: false, Decision: DecisionDeny, Reason: "Bash file access is denied by a permission rule"}, nil
			}
			return &Response{Allowed: true, Decision: DecisionAllow, bashCurrent: func(context.Context) bool {
				return slices.Equal(targets, approvedBashEditTargets(ctx, args, workDir))
			}}, nil
		}
	}

	// A normal LevelAllow is authoritative except at the elevated-bash and
	// credential-read floors. Exact session approvals may satisfy those floors.
	if policy == LevelAllow && !forceAsk && !isElevatedBash(toolName, args) && !credentialRead {
		return &Response{Allowed: true, Decision: DecisionAllow}, nil
	}

	// Reusable decisions are scoped to both the normalized invocation and the
	// current policy revision. DecisionAllow never enters this cache.
	key := m.cacheKeyWithWorkDir(invocationCacheTool(ctx, toolName), args, workDir)
	if cached, ok := m.sessionCache.Get(key); ok && cached.Revision == revision {
		switch cached.Decision {
		case DecisionAllowSession:
			if !forceAsk {
				return &Response{Allowed: true, Decision: cached.Decision}, nil
			}
		case DecisionDenySession:
			return &Response{
				Allowed:  false,
				Decision: cached.Decision,
				Reason:   "Denied for session",
			}, nil
		}
	}
	if runAllowed && !forceAsk && !isElevatedBash(toolName, args) {
		return &Response{Allowed: true, Decision: DecisionAllow}, nil
	}
	if PermissionPromptSuppressed(ctx) {
		return &Response{Allowed: false, Decision: DecisionDeny, Reason: "Tool requires approval; permission prompts are disabled for skill context rendering"}, nil
	}
	if dontAsk {
		if credentialRead {
			return &Response{Allowed: false, Decision: DecisionDeny, Reason: sensitiveReadHint(canonicalInvocationTool(ctx, toolName), sensitivePaths, workDir)}, nil
		}
		if !forceAsk && toolName == "bash" && !isElevatedBash(toolName, args) && isReadOnlyBashInvocation(ctx, args) {
			return &Response{Allowed: true, Decision: DecisionAllow}, nil
		}
		return &Response{
			Allowed:  false,
			Decision: DecisionDeny,
			Reason:   "Tool requires approval and was auto-denied by dontAsk mode",
		}, nil
	}
	if forceAsk || credentialRead {
		return m.askUser(ctx, toolName, args, workDir, revision)
	}

	switch policy {
	case LevelAllow:
		// Action-semantics floor: even when bash is configured to allow, an
		// irreversible / outward-facing / privilege-escalating command
		// (force-push, git reset --hard, sudo, curl|sh, recursive delete) must
		// be consciously confirmed. The name-based policy can't see this — it
		// only knows "bash". A previously session-approved identical command
		// already short-circuited via the cache above, so this never re-prompts
		// a command the user just OK'd.
		if isElevatedBash(toolName, args) {
			return m.askUser(ctx, toolName, args, workDir, revision)
		}
		return &Response{Allowed: true, Decision: DecisionAllow}, nil

	case LevelAsk:
		return m.askUser(ctx, toolName, args, workDir, revision)
	}

	// Default to asking
	return m.askUser(ctx, toolName, args, workDir, revision)
}

// RunToolRules are process-scoped rules, independent of saved decisions.
type RunToolRules struct {
	Allow []string `json:"allow,omitempty"`
	Ask   []string `json:"ask,omitempty"`
	Deny  []string `json:"deny,omitempty"`
}

func (m *Manager) SetRunToolRules(allows, denies []string) {
	m.SetLaunchToolRules(RunToolRules{Allow: allows, Deny: denies})
}

// SetLaunchToolRules installs canonical launch rules beneath the SDK layer.
func (m *Manager) SetLaunchToolRules(rules RunToolRules) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.launchRules = cloneRunToolRules(rules)
	m.refreshRunToolRulesLocked(m.sdkMode != "")
}

// SetSDKToolRules replaces the live settings layer while preserving launch
// rules, including denies inherited from a saved session.
func (m *Manager) SetSDKToolRules(rules RunToolRules) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sdkRules = cloneRunToolRules(rules)
	m.refreshRunToolRulesLocked(true)
}

func cloneRunToolRules(rules RunToolRules) RunToolRules {
	return RunToolRules{Allow: slices.Clone(rules.Allow), Ask: slices.Clone(rules.Ask), Deny: slices.Clone(rules.Deny)}
}

func (m *Manager) refreshRunToolRulesLocked(invalidateSDK bool) {
	rules := RunToolRules{
		Allow: slices.Concat(m.launchRules.Allow, m.sdkRules.Allow),
		Ask:   slices.Concat(m.launchRules.Ask, m.sdkRules.Ask),
		Deny:  slices.Concat(m.launchRules.Deny, m.sdkRules.Deny),
	}
	if m.filePolicy.ManagedOnly {
		rules.Allow = nil
	}
	if slices.Equal(m.runRules.Allow, rules.Allow) && slices.Equal(m.runRules.Ask, rules.Ask) && slices.Equal(m.runRules.Deny, rules.Deny) {
		return
	}
	m.runRules = rules
	if invalidateSDK {
		m.invalidateSDKAuthorityLocked()
		return
	}
	m.revision++
	m.sessionCache.Clear()
}

// SetDontAsk controls fail-closed non-interactive permission behavior. When
// enabled, calls that would otherwise prompt are denied immediately; explicit
// allows, turn/run grants, and conservative read-only Bash remain usable.
func (m *Manager) SetDontAsk(enabled bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	changed := m.dontAsk != enabled
	m.dontAsk = enabled
	if changed {
		m.revision++
		m.sessionCache.Clear()
	}
	m.mu.Unlock()
}

// IsDontAsk reports whether prompt-required calls are auto-denied.
func (m *Manager) IsDontAsk() bool {
	if m == nil {
		return false
	}
	m.mu.RLock()
	enabled := m.dontAsk
	if m.sdkMode != "" {
		enabled = m.sdkMode == "dontAsk"
	}
	m.mu.RUnlock()
	return enabled
}

// GetRunToolRules returns defensive snapshots for diagnostics and tests.
func (m *Manager) GetRunToolRules() (allows, denies []string) {
	rules := m.RunToolRulesSnapshot()
	return rules.Allow, rules.Deny
}

// RunToolRulesSnapshot reports the committed rules for the current turn.
func (m *Manager) RunToolRulesSnapshot() RunToolRules {
	if m == nil {
		return RunToolRules{}
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return cloneRunToolRules(m.runRules)
}

// isElevatedBash reports whether a call is a bash command that must be
// consciously confirmed EVEN when bash is otherwise allowed or trusted for the
// session — the action-semantics floor (force-push, git reset --hard, sudo,
// curl|sh, recursive delete). The name-based policy + per-tool session trust
// can't see this; only the command text can. Shared by the LevelAllow path and
// the session-trust short-circuit so the floor can't drift between them.
//
// Best-effort by nature: it can't catch every obfuscation. It is NOT the only
// defense — the truly catastrophic class (rm -rf /, fork bombs, mkfs, reverse
// shells) is hard-blocked upstream regardless of permissions (bash.go
// security.ValidateCommand + the executor pre-flight). This floor adds a
// conscious-confirm step for the irreversible/privileged-but-not-catastrophic
// class so per-tool session trust never blanket-runs it.
func isElevatedBash(toolName string, args map[string]any) bool {
	if toolName != "bash" {
		return false
	}
	danger, _ := ClassifyBashArgs(args)
	return danger == BashDangerElevated
}

// askUser prompts the user for permission.
func (m *Manager) askUser(
	ctx context.Context,
	toolName string,
	args map[string]any,
	workDir string,
	revision uint64,
) (*Response, error) {
	if canPrompt, preview := ctx.Value(permissionPreflightKey{}).(bool); preview {
		return &Response{Allowed: canPrompt, Decision: DecisionPending, Reason: "Tool requires approval"}, nil
	}
	m.mu.RLock()
	handler := m.promptHandler
	currentRevision := m.revision
	review := m.sdkMode == "plan" && IsSDKPlanFileTool(toolName)
	runAllow := m.runRules.Allow
	m.mu.RUnlock()
	if review {
		handler = PromptHandlerFromContext(ctx)
	}
	if currentRevision != revision {
		return &Response{Allowed: false, Decision: DecisionDeny, Reason: "Permission policy changed before approval"}, nil
	}

	canonical := canonicalInvocationTool(ctx, toolName)
	hint := sensitiveReadHint(canonical, sensitiveInvocationPaths(canonical, args, workDir, runAllow), workDir)
	if hint == "" && m.acceptsEdits() {
		hint = protectedEditHint(protectedEditTarget(toolName, args, workDir), workDir)
	}
	if handler == nil {
		if hint != "" {
			err := fmt.Errorf("%s", hint)
			return &Response{Allowed: false, Decision: DecisionDeny, Reason: hint}, err
		}
		err := fmt.Errorf("permission required for %s, but no interactive approval handler is available; configure an explicit allow rule or disable permissions for intentional unattended execution", toolName)
		return &Response{Allowed: false, Decision: DecisionDeny, Reason: err.Error()}, err
	}

	// Create permission request
	req := NewRequest(toolName, args)
	req.PlanFileReview = review
	if review {
		req.Reason = "Approve this file operation once during SDK plan mode"
	}
	if hint != "" {
		req.Reason = hint
	}

	// Ask the user
	promptCtx := ctx
	if modeContext := m.currentSDKModeContext(); modeContext != nil {
		var cancel context.CancelFunc
		promptCtx, cancel = context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(modeContext, cancel)
		defer stop()
	}
	decision, err := handler(promptCtx, req)
	if err == nil {
		err = promptCtx.Err()
	}
	if err != nil {
		if hint != "" {
			err = fmt.Errorf("%s", hint)
		}
		return &Response{
			Allowed:  false,
			Decision: DecisionDeny,
			Reason:   err.Error(),
		}, err
	}
	if !toolRequirementFor(ctx, toolName, args).Valid() {
		err := fmt.Errorf("tool server policy changed while approval was pending")
		return &Response{Allowed: false, Decision: DecisionDeny, Reason: err.Error()}, err
	}

	// A decision made against stale rules is not authority under the new rules.
	// In particular, a concurrent ask→deny update must beat a late Allow click.
	m.mu.RLock()
	currentRevision = m.revision
	m.mu.RUnlock()
	if currentRevision != revision {
		err := fmt.Errorf("permission policy changed while approval for %s was pending; retry the operation under the current policy", toolName)
		return &Response{Allowed: false, Decision: DecisionDeny, Reason: err.Error()}, err
	}

	if review && (decision != DecisionAllow || req.PermissionUpdate != nil || req.RestrictPermissions != nil) {
		return &Response{Allowed: false, Decision: DecisionDeny, Reason: "SDK plan mode requires one-shot approval of the file operation"}, nil
	}
	if (req.UpdatedInput != nil || req.PermissionUpdate != nil || req.RestrictPermissions != nil) && decision != DecisionAllow {
		return &Response{Allowed: false, Decision: DecisionDeny, Reason: "permission updates require one-shot approval"}, nil
	}
	// Generate cache key for session decisions
	key := m.cacheKeyWithWorkDir(invocationCacheTool(ctx, toolName), args, workDir)

	// Handle the decision
	switch decision {
	case DecisionAllow:
		// "Allow" is deliberately one-shot. Only DecisionAllowSession creates
		// reusable authority.
		response := &Response{
			Allowed: true, Decision: decision, UpdatedInput: req.UpdatedInput,
			permissionUpdate: req.PermissionUpdate, PermissionUpdateBeforeExecution: req.PermissionUpdateBeforeExecution,
		}
		if review || req.UpdatedInput != nil || req.PermissionUpdate != nil || req.RestrictPermissions != nil {
			response.approvalCurrent = func(current context.Context) bool {
				if current.Err() != nil || !toolRequirementFor(ctx, toolName, args).Valid() || m.refreshFromParent(current, toolName, args, workDir) != nil {
					return false
				}
				m.mu.RLock()
				defer m.mu.RUnlock()
				return m.revision == revision
			}
		}
		if req.RestrictPermissions != nil {
			current := func() bool { return response.ApprovalCurrent(ctx) }
			if err := req.RestrictPermissions(ctx, current); err != nil {
				return &Response{Allowed: false, Decision: DecisionDeny, Reason: err.Error()}, err
			}
		}
		return response, nil

	case DecisionAllowSession:
		if !m.rememberKeyIfCurrent(key, decision, revision) {
			err := fmt.Errorf("permission policy or session authority changed while approval for %s was being committed; retry the operation under the current policy", toolName)
			return &Response{Allowed: false, Decision: DecisionDeny, Reason: err.Error()}, err
		}
		return &Response{Allowed: true, Decision: decision}, nil

	case DecisionDeny:
		return &Response{
			Allowed:  false,
			Decision: decision,
			Reason:   "Denied by user",
		}, nil

	case DecisionDenySession:
		if !m.rememberKeyIfCurrent(key, decision, revision) {
			err := fmt.Errorf("permission policy or session authority changed while denial for %s was being committed; retry the operation under the current policy", toolName)
			return &Response{Allowed: false, Decision: DecisionDeny, Reason: err.Error()}, err
		}
		return &Response{
			Allowed:  false,
			Decision: decision,
			Reason:   "Denied for session",
		}, nil

	default:
		return &Response{
			Allowed:  false,
			Decision: DecisionDeny,
			Reason:   "Unknown decision",
		}, nil
	}
}

// rememberKeyIfCurrent stores reusable authority only while the policy/session
// generation under which it was approved is still current. The manager lock is
// intentionally held across the cache write so ClearSession/Forget cannot
// revoke a key and then lose a race to a late approval re-inserting it.
func (m *Manager) rememberKeyIfCurrent(key string, decision Decision, revision uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.revision != revision {
		return false
	}
	m.sessionCache.Set(key, cachedDecision{Decision: decision, Revision: revision})
	return true
}

// RememberWithArgs stores a session-level decision for a tool with args.
func (m *Manager) RememberWithArgs(toolName string, args map[string]any, decision Decision) {
	key := m.cacheKey(toolName, args)
	m.mu.Lock()
	defer m.mu.Unlock()
	revision := m.revision
	m.sessionCache.Set(key, cachedDecision{Decision: decision, Revision: revision})
}

// Forget removes a session-level decision for a tool.
func (m *Manager) Forget(toolName string) {
	// Revocation must also beat an approval that is currently waiting on user
	// input. Bump the generation and clear every reusable grant: retaining
	// unrelated old-revision entries would be misleading because Check must
	// reject them after the generation change anyway.
	m.mu.Lock()
	m.revision++
	m.sessionCache.Clear()
	m.mu.Unlock()
}

// ForgetWithArgs removes a session-level decision for a tool with args.
func (m *Manager) ForgetWithArgs(toolName string, args map[string]any) {
	// See Forget: explicit revocation is a session-authority generation change,
	// not merely an LRU deletion that a late approval can undo.
	m.mu.Lock()
	m.revision++
	m.sessionCache.Clear()
	m.mu.Unlock()
}

// ClearSession clears session decisions and conversation-scoped SDK approvals.
func (m *Manager) ClearSession() {
	m.mu.Lock()
	m.filePolicy.Rules = slices.DeleteFunc(slices.Clone(m.filePolicy.Rules), func(rule FileToolRule) bool {
		return rule.Source == "session" && rule.Behavior == LevelAllow
	})
	m.invalidateSDKAuthorityLocked()
	m.mu.Unlock()
}

// IsEnabled returns whether the permission system is enabled.
func (m *Manager) IsEnabled() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.sdkMode != "" {
		return m.sdkMode != "bypassPermissions"
	}
	return m.enabled
}

// SetEnabled enables or disables the permission system.
func (m *Manager) SetEnabled(enabled bool) {
	m.mu.Lock()
	changed := m.enabled != enabled
	m.enabled = enabled
	if changed {
		m.revision++
	}
	m.mu.Unlock()
	if changed {
		m.sessionCache.Clear()
	}
}

// GetRules returns the current rules.
func (m *Manager) GetRules() *Rules {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return cloneRules(m.rules)
}

// SetRules sets new rules.
func (m *Manager) SetRules(rules *Rules) {
	if rules == nil {
		rules = DefaultRules()
	}
	m.mu.Lock()
	m.rules = cloneRules(rules)
	m.revision++
	m.mu.Unlock()
	m.sessionCache.Clear()
}

func cloneRules(rules *Rules) *Rules {
	if rules == nil {
		return nil
	}
	policies := make(map[string]Level, len(rules.ToolPolicies))
	for tool, policy := range rules.ToolPolicies {
		policies[tool] = policy
	}
	return &Rules{DefaultPolicy: rules.DefaultPolicy, ToolPolicies: policies}
}
