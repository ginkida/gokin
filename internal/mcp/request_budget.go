package mcp

import (
	"context"
	"sync"
	"time"
)

type budgetContextKey struct{}

// rpcBudget measures server processing time. Human input pauses this budget;
// the caller's deadline/cancellation remains authoritative throughout.
type rpcBudget struct {
	context.Context
	mu        sync.Mutex
	cancel    context.CancelCauseFunc
	timer     *time.Timer
	left      time.Duration
	since     time.Time
	pauses    int
	closed    bool
	canElicit bool // immutable after publishing in Client.pendingBudgets
}

func newRPCBudget(parent context.Context, timeout time.Duration) *rpcBudget {
	base, cancel := context.WithCancelCause(parent)
	b := &rpcBudget{Context: base, cancel: cancel, left: timeout, since: time.Now()}
	if timeout > 0 {
		b.timer = time.AfterFunc(timeout, func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			if !b.closed && b.pauses == 0 {
				b.cancel(context.DeadlineExceeded)
			}
		})
	}
	b.Context = context.WithValue(base, budgetContextKey{}, b)
	context.AfterFunc(base, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.closed = true
		if b.timer != nil {
			b.timer.Stop()
		}
	})
	return b
}

func (b *rpcBudget) Err() error {
	if b.Context.Err() != nil && context.Cause(b.Context) == context.DeadlineExceeded {
		return context.DeadlineExceeded
	}
	return b.Context.Err()
}

func (b *rpcBudget) pause() func() {
	if b == nil {
		return func() {}
	}
	b.mu.Lock()
	if !b.closed && b.pauses == 0 && b.timer != nil {
		b.timer.Stop()
		b.left -= time.Since(b.since)
	}
	b.pauses++
	b.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			b.pauses--
			if !b.closed && b.pauses == 0 && b.timer != nil {
				b.since = time.Now()
				b.timer.Reset(max(b.left, time.Nanosecond))
			}
		})
	}
}

func (b *rpcBudget) close() {
	b.mu.Lock()
	b.closed = true
	if b.timer != nil {
		b.timer.Stop()
	}
	b.mu.Unlock()
	b.cancel(context.Canceled)
}
func rpcBudgetFrom(ctx context.Context) *rpcBudget {
	b, _ := ctx.Value(budgetContextKey{}).(*rpcBudget)
	return b
}
