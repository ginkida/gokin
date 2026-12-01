package hooks

import (
	"context"
	"strings"
)

// Each hook gets its own character budget; do not cut a multibyte character.
func compactHookInstructions(stdout string) string {
	text := []rune(strings.TrimSpace(stdout))
	if len(text) <= 10000 {
		return string(text)
	}
	return string(text[:10000]) + "\n[PreCompact output truncated]"
}

func (m *Manager) RunPreCompact(ctx context.Context, cwd, trigger string, custom *string) []Result {
	hctx := NewContext(trigger, nil, cwd)
	hctx.Trigger, hctx.CustomInstructions = trigger, custom
	return m.RunScoped(ctx, PreCompact, hctx)
}

func (m *Manager) RunPostCompact(ctx context.Context, cwd, trigger, summary string) []Result {
	hctx := NewContext(trigger, nil, cwd)
	hctx.Trigger, hctx.CompactSummary = trigger, summary
	return m.RunScoped(ctx, PostCompact, hctx)
}
