package tasks

import (
	"context"
	"fmt"
	"strings"
)

const sdkOutputLimit = 8 << 10

type sdkOutputContextKey struct{}

func WithSDKOutputTail(ctx context.Context) context.Context {
	return context.WithValue(ctx, sdkOutputContextKey{}, true)
}

// SDKOutputTail is a byte-counted snapshot of the end of a shell transcript.
type SDKOutputTail struct {
	Output     string
	TotalBytes int64
	Truncated  bool
}

func (t *Task) SDKOutputTail() SDKOutputTail {
	var footer string
	select {
	case <-t.Done():
		t.mu.RLock()
		if t.Status != StatusCancelled && t.ExitCode >= 0 {
			footer = fmt.Sprintf("\n[exited with code %d]\n", t.ExitCode)
		}
		t.mu.RUnlock()
	default:
	}

	b := &t.Output
	b.mu.Lock()
	total := b.totalBytes + int64(len(footer))
	tail := string(b.sdkTail) + footer
	b.mu.Unlock()
	if len(tail) > sdkOutputLimit {
		tail = tail[len(tail)-sdkOutputLimit:]
	}
	return SDKOutputTail{
		Output: strings.ToValidUTF8(tail, "\uFFFD"), TotalBytes: total, Truncated: total > sdkOutputLimit,
	}
}

func (b *safeBuffer) appendSDKOutput(p []byte) {
	if b.sdkTail == nil {
		return
	}
	if len(p) >= sdkOutputLimit {
		b.sdkTail = append(b.sdkTail[:0], p[len(p)-sdkOutputLimit:]...)
		return
	}
	if excess := len(b.sdkTail) + len(p) - sdkOutputLimit; excess > 0 {
		b.sdkTail = b.sdkTail[:copy(b.sdkTail, b.sdkTail[excess:])]
	}
	b.sdkTail = append(b.sdkTail, p...)
}
