package agent

import (
	"context"
	"strings"
	"sync"
)

const maxBackgroundReportInboxBytes = 256 << 10

type backgroundReportInboxKey struct{}

type backgroundReportInbox struct {
	mu       sync.Mutex
	pending  []backgroundReport
	admitted []func()
	bytes    int
	closed   bool
}

type backgroundReport struct {
	text     string
	fallback func()
	admit    func() bool
	finish   func()
}

func backgroundReportsFromContext(ctx context.Context) *backgroundReportInbox {
	inbox, _ := ctx.Value(backgroundReportInboxKey{}).(*backgroundReportInbox)
	return inbox
}

// ReportToParent offers a report to the invocation that started this task.
// The caller delivers it to the main conversation if the parent cannot accept
// it. An accepted report falls back there only if the parent stops before its
// next model request.
func (t BackgroundTask) ReportToParent(text string, fallback func(), admit func() bool, finish func()) bool {
	inbox := t.parentReports
	if inbox == nil {
		return false
	}
	inbox.mu.Lock()
	defer inbox.mu.Unlock()
	if inbox.closed || len(text) > maxBackgroundReportInboxBytes-inbox.bytes {
		return false
	}
	inbox.pending = append(inbox.pending, backgroundReport{text: text, fallback: fallback, admit: admit, finish: finish})
	inbox.bytes += len(text)
	return true
}

func (i *backgroundReportInbox) take() string {
	if i == nil {
		return ""
	}
	i.mu.Lock()
	pending := i.pending
	i.pending, i.bytes = nil, 0
	i.mu.Unlock()
	var text strings.Builder
	for _, report := range pending {
		if report.admit != nil && !report.admit() {
			continue
		}
		if report.finish != nil {
			i.mu.Lock()
			i.admitted = append(i.admitted, report.finish)
			i.mu.Unlock()
		}
		if text.Len() > 0 {
			text.WriteString("\n\n")
		}
		text.WriteString(report.text)
	}
	return text.String()
}

func (i *backgroundReportInbox) close() {
	i.mu.Lock()
	pending := i.pending
	admitted := i.admitted
	i.closed, i.pending, i.bytes = true, nil, 0
	i.admitted = nil
	i.mu.Unlock()
	for _, finish := range admitted {
		finish()
	}
	for _, report := range pending {
		if report.fallback != nil {
			report.fallback()
		}
	}
}
