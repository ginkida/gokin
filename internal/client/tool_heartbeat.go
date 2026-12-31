package client

import (
	"context"
	"time"

	"github.com/google/uuid"
)

const toolHeartbeatInterval = 30 * time.Second

type toolHeartbeatsKey struct{}

func ContextWithToolHeartbeats(ctx context.Context) context.Context {
	return context.WithValue(ctx, toolHeartbeatsKey{}, true)
}

// StartToolHeartbeat publishes SDK liveness events for a main-thread tool or
// hook. Hooks pass an empty ID and receive a distinct synthetic ID. The caller
// joins the emitter before publishing completion of the invocation.
func StartToolHeartbeat(ctx context.Context, id, name string) func() {
	enabled, _ := ctx.Value(toolHeartbeatsKey{}).(bool)
	observer, _ := ctx.Value(messageObserverKey{}).(messageObserver)
	if !enabled || observer.observe == nil || observer.agentID != "" || observer.parentID != "" || name == "" || ctx.Err() != nil {
		return func() {}
	}
	if id == "" {
		id = "hook-" + uuid.NewString()
	}
	start := time.Now()
	lifetime, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(toolHeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-lifetime.Done():
				return
			case <-ticker.C:
				if lifetime.Err() != nil {
					return
				}
				observer.emit(MessageEvent{Kind: "tool_heartbeat", ID: id, ToolName: name, Duration: time.Since(start)})
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}
