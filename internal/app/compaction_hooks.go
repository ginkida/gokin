package app

import (
	"context"
	"fmt"
	"strings"

	appcontext "gokin/internal/context"
	"gokin/internal/hooks"
	"gokin/internal/logging"
	"gokin/internal/tools"
)

type compactionHookOwnerKey struct{}
type compactionHookOwner struct {
	sessionID string
	epoch     uint64
	cwd       string
	owner     *sessionStartOwner
}

func (a *App) compactionHookOwnerCurrent(owner *compactionHookOwner) bool {
	a.sessionLeaseMu.Lock()
	defer a.sessionLeaseMu.Unlock()
	return a.session.GetID() == owner.sessionID && a.recoveryEpoch.Load() == owner.epoch && (owner.owner == nil || a.fileHookOwnerCurrentLocked(owner.owner))
}

// External commands run without the conversation lease. A captured identity,
// owner cancellation and the commit guard fence their eventual results.
func (a *App) prepareCompactionHooks(ctx context.Context, event appcontext.CompactionEvent) (appcontext.CompactionPreparation, error) {
	var prepared appcontext.CompactionPreparation
	if a.hooksManager == nil {
		return prepared, nil
	}
	owner := a.ensureSessionStartHooks()
	ctx = a.withSessionStartHooks(ctx)
	if err := hooks.AwaitSessionStart(ctx); err != nil {
		return prepared, err
	}
	a.sessionLeaseMu.Lock()
	if event.SessionID != a.session.GetID() || owner != nil && !a.fileHookOwnerCurrentLocked(owner) {
		a.sessionLeaseMu.Unlock()
		return prepared, appcontext.ErrCompactionSessionChanged
	}
	if lineage, ok := conversationLineageFromContext(ctx); ok && (lineage.sessionID != event.SessionID || lineage.epoch != a.recoveryEpoch.Load()) {
		a.sessionLeaseMu.Unlock()
		return prepared, appcontext.ErrCompactionSessionChanged
	}
	binding := &compactionHookOwner{sessionID: event.SessionID, epoch: a.recoveryEpoch.Load(), cwd: a.mainShellWorkingDirectory(), owner: owner}
	ctx = withConversationLineage(ctx, binding.sessionID, binding.epoch)
	if a.executor != nil {
		ctx = a.executor.SkillInvocationContext(ctx)
	} else {
		ctx = tools.ContextWithSkillHooks(ctx, a.registry, a.hooksManager)
	}
	info := hooks.RuntimeInfoFromContext(ctx)
	info.SessionID, info.SessionTitle = event.SessionID, a.session.GetTitle()
	if info.ProjectDir == "" {
		info.ProjectDir = a.workDir
	}
	ctx = hooks.ContextWithRuntimeInfo(ctx, info)
	ctx = hooks.ContextWithScope(ctx, hooks.ScopeFromContext(ctx).CaptureEvents(hooks.PreCompact, hooks.PostCompact))
	if owner != nil {
		ctx = hooks.ContextWithAsyncScope(ctx, owner.async)
	}
	boundCtx, cancel := context.WithCancel(ctx)
	stop := func() bool { return false }
	if owner != nil {
		stop = context.AfterFunc(owner.ctx, cancel)
	}
	prepared.Context = context.WithValue(boundCtx, compactionHookOwnerKey{}, binding)
	prepared.Close = func() { stop(); cancel() }
	a.sessionLeaseMu.Unlock()
	results := a.hooksManager.RunPreCompact(prepared.Context, binding.cwd, event.Trigger, event.CustomInstructions)
	if err := prepared.Context.Err(); err != nil {
		return prepared, err
	}
	if !a.compactionHookOwnerCurrent(binding) {
		return prepared, appcontext.ErrCompactionSessionChanged
	}
	if err := a.hooksManager.CheckReady(); err != nil {
		return prepared, err
	}
	var guidance []string
	for _, result := range results {
		if result.Hook.Claude != nil && !a.hooksManager.HookResultCurrent(result.Hook) {
			continue
		}
		if result.StopReason != "" {
			return prepared, appcontext.CompactionBlock(result.StopReason)
		}
		if result.BlockReason != "" {
			return prepared, appcontext.CompactionBlock(result.BlockReason)
		}
		if result.Error != nil {
			logging.Debug("PreCompact hook failed", "hook", result.Hook.DisplayName(), "error", result.Error)
			continue
		}
		if result.CompactionInstructions != "" {
			guidance = append(guidance, result.CompactionInstructions)
		}
	}
	prepared.Instructions = strings.Join(guidance, "\n\n")
	return prepared, nil
}

func (a *App) completeCompactionHooks(ctx context.Context, event appcontext.CompactionEvent) {
	binding, _ := ctx.Value(compactionHookOwnerKey{}).(*compactionHookOwner)
	if a.hooksManager == nil || binding == nil || ctx.Err() != nil || !a.compactionHookOwnerCurrent(binding) {
		return
	}
	for _, result := range a.hooksManager.RunPostCompact(ctx, binding.cwd, event.Trigger, event.Summary) {
		if result.Error != nil {
			logging.Debug("PostCompact hook failed", "hook", result.Hook.DisplayName(), "error", result.Error)
		}
	}
}

func (a *App) compactionLineageCurrentLocked(ctx context.Context) error {
	if lineage, ok := conversationLineageFromContext(ctx); ok && (a.session.GetID() != lineage.sessionID || a.recoveryEpoch.Load() != lineage.epoch) {
		return fmt.Errorf("%w: stale compaction commit", appcontext.ErrCompactionSessionChanged)
	}
	return nil
}
