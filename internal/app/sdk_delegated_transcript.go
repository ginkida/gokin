package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"gokin/internal/chat"
)

// CloseSDKBackgroundTasks ends the agents owned by a closing SDK connection.
// Wait before the CLI releases the session writer and runs SessionEnd hooks.
func (a *App) CloseSDKBackgroundTasks(ctx context.Context, stream *HeadlessStreamState) (err error) {
	if stream != nil {
		stream.background.trace.Phase("background_tasks_close")
		defer func() {
			err = errors.Join(err, stream.taskReports.failure())
			if transcriptErr := stream.delegated.finish(false); transcriptErr != nil {
				err = errors.Join(err, fmt.Errorf("save delegated transcript: %w", transcriptErr))
			}
		}()
	}
	return a.stopSDKBackgroundTasks(ctx, stream)
}

func (a *App) finishSDKBackgroundBeforeSessionReset(ctx context.Context) error {
	stream, _ := ctx.Value(sdkBackgroundStreamKey{}).(*HeadlessStreamState)
	if stream == nil {
		return nil
	}
	stopCtx, stop := context.WithTimeout(ctx, GracefulShutdownTimeout)
	defer stop()
	if err := a.stopSDKBackgroundTasks(stopCtx, stream); err != nil {
		return fmt.Errorf("stop SDK agents before resetting session: %w", err)
	}
	if err := stream.delegated.finish(true); err != nil {
		return fmt.Errorf("save SDK transcript before resetting session: %w", err)
	}
	return nil
}

func (a *App) stopSDKBackgroundTasks(ctx context.Context, stream *HeadlessStreamState) error {
	if stream != nil {
		if err := stream.background.stopShells(ctx); err != nil {
			return err
		}
	}
	if a.agentRunner == nil {
		return nil
	}
	for {
		ids := a.agentRunner.CancelAll()
		if len(ids) == 0 {
			if stream != nil {
				return stream.background.stopShells(ctx)
			}
			return nil
		}
		if err := a.agentRunner.WaitAllWithContext(ctx, ids); err != nil {
			return err
		}
	}
}

// SDK presenters from multiple turns can receive background messages at once.
// Serialize emission and journal insertion so saved order matches stream order.
type sdkDelegatedTranscript struct {
	mu      sync.Mutex
	lineage conversationLineage
	save    func([]json.RawMessage) error
	frames  []json.RawMessage
	err     error
	inTurn  bool
}

func (s *sdkDelegatedTranscript) begin(lineage conversationLineage, save func([]json.RawMessage) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lineage != lineage {
		s.err = nil
	}
	s.lineage, s.save, s.inTurn = lineage, save, true
}

func (s *sdkDelegatedTranscript) record(lineage conversationLineage, encode func() (json.RawMessage, error), emit func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lineage != lineage || s.save == nil {
		return
	}
	data, err := encode()
	if s.err == nil {
		switch {
		case err != nil:
			s.err = err
		case s.inTurn:
			s.frames = append(s.frames, data)
		default:
			s.err = s.save([]json.RawMessage{data})
		}
	}
	emit()
}

func (s *sdkDelegatedTranscript) finish(saved bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.inTurn {
		return s.err
	}
	if !saved {
		s.save = nil
	} else if len(s.frames) > 0 && s.err == nil {
		s.err = s.save(s.frames)
	}
	s.frames, s.inTurn = nil, false
	return s.err
}

func (a *App) saveSDKDelegatedTranscript(lineage conversationLineage, frames []json.RawMessage) error {
	a.sessionLeaseMu.Lock()
	defer a.sessionLeaseMu.Unlock()
	if a.session.GetID() != lineage.sessionID || a.recoveryEpoch.Load() != lineage.epoch {
		return fmt.Errorf("delegated transcript session changed")
	}
	if a.sessionLease == nil {
		lease, err := chat.AcquireSessionWriterLease(lineage.sessionID)
		if err != nil {
			return err
		}
		a.sessionLease = lease
	}
	if a.sessionLease.SessionID() != lineage.sessionID {
		return fmt.Errorf("delegated transcript writer belongs to a different session")
	}
	return chat.AppendDelegatedTranscript(a.sessionLease, frames)
}
