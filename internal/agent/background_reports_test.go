package agent

import (
	"sync"
	"sync/atomic"
	"testing"
)

func TestBackgroundReportsUseTheLaunchingInvocation(t *testing.T) {
	inbox := &backgroundReportInbox{}
	task := BackgroundTask{parentReports: inbox}
	var fallback []string
	offer := func(text string) bool {
		return task.ReportToParent(text, func() { fallback = append(fallback, text) }, nil, nil)
	}

	if !offer("first") || !offer("second") {
		t.Fatal("running parent rejected reports")
	}
	if got := inbox.take(); got != "first\n\nsecond" {
		t.Fatalf("parent inbox read %q", got)
	}
	if !offer("after the last request") {
		t.Fatal("active parent rejected the final report")
	}
	inbox.close()
	if len(fallback) != 1 || fallback[0] != "after the last request" {
		t.Fatalf("fallback reports = %v", fallback)
	}
	if offer("child finished after parent") {
		t.Fatal("old invocation accepted a report after closing")
	}
}

func TestBackgroundReportOfferRacingParentExitHasOneFallback(t *testing.T) {
	for range 20 {
		inbox := &backgroundReportInbox{}
		task := BackgroundTask{parentReports: inbox}
		var fallbacks atomic.Int32
		fallback := func() { fallbacks.Add(1) }
		var workers sync.WaitGroup
		workers.Go(func() {
			if !task.ReportToParent("child result", fallback, nil, nil) {
				fallback()
			}
		})
		workers.Go(inbox.close)
		workers.Wait()
		if got := fallbacks.Load(); got != 1 {
			t.Fatalf("fallback invoked %d times", got)
		}
	}
}
