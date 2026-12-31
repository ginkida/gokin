package app

import (
	"context"
	"time"

	"gokin/internal/agent"
)

type sdkProgressSummary struct {
	last   agent.TaskProgress
	text   string
	active context.Context
	cancel context.CancelFunc
}

func (s *sdkProgressSummary) stop() {
	if s.cancel != nil {
		s.cancel()
	}
	*s = sdkProgressSummary{}
}

func setSDKAgentProgressSummaries(ctx context.Context, enabled bool) {
	stream, _ := ctx.Value(sdkBackgroundStreamKey{}).(*HeadlessStreamState)
	if stream == nil {
		return
	}
	tasks := &stream.background
	tasks.mu.Lock()
	defer tasks.mu.Unlock()
	tasks.summaries = enabled
	if !enabled {
		for _, task := range tasks.tasks {
			task.summary.stop()
		}
	}
}

// Caller holds the task registry lock. Model requests run outside it.
func (s *sdkBackgroundTasks) requestProgressSummary(run *sdkBackgroundTask, progress agent.TaskProgress) {
	if !s.summaries || run.SummarizeProgress == nil || progress == run.summary.last || run.summary.active != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	run.summary.active, run.summary.cancel, run.summary.last = ctx, cancel, progress
	go func() {
		defer cancel()
		text := run.SummarizeProgress(ctx, progress)
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.tasks[run.ID] != run || run.summary.active != ctx {
			return
		}
		run.summary.active, run.summary.cancel = nil, nil
		if ctx.Err() == nil && text != "" {
			run.summary.text = text
		}
	}()
}
