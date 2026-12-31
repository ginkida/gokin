package client

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

func TestToolHeartbeatSkipsSubagentsAndStopsOnCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		got := make(chan MessageEvent, 4)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ctx = ContextWithMessageObserver(ctx, func(event MessageEvent) { got <- event })
		silent := StartToolHeartbeat(ctx, "disabled", "Read")
		defer silent()
		ctx = ContextWithToolHeartbeats(ctx)
		nested := ContextWithMessageParent(ctx, "subagent", "parent", "")
		doneNested := StartToolHeartbeat(nested, "nested", "Read")
		defer doneNested()
		done := StartToolHeartbeat(ctx, "root", "Read")
		defer done()
		synctest.Wait()
		time.Sleep(toolHeartbeatInterval)
		synctest.Wait()
		cancel()
		time.Sleep(toolHeartbeatInterval * 2)
		synctest.Wait()
		if len(got) != 1 {
			t.Fatalf("received %d heartbeats, want one", len(got))
		}
		event := <-got
		if event.ID != "root" || event.ToolName != "Read" || event.Duration != toolHeartbeatInterval {
			t.Fatalf("heartbeat = %+v", event)
		}
	})
}
