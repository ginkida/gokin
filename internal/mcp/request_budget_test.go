package mcp

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestRPCBudgetNestedPauseResumesProcessingDeadline(t *testing.T) {
	budget := newRPCBudget(t.Context(), 150*time.Millisecond)
	defer budget.close()
	first := budget.pause()
	second := budget.pause()
	for i := 0; i < 2; i++ {
		select {
		case <-budget.Done():
			t.Fatal("human wait consumed the processing deadline")
		case <-time.After(200 * time.Millisecond):
		}
		first() // idempotent; second still owns a pause
	}
	second()
	select {
	case <-budget.Done():
		if !errors.Is(budget.Err(), context.DeadlineExceeded) {
			t.Fatalf("processing timeout lost its cause: %v", budget.Err())
		}
	case <-time.After(time.Second):
		t.Fatal("resuming human input permanently disabled the processing timeout")
	}
}
