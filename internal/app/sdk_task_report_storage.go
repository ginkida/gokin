package app

import (
	"fmt"
	"io"
	"slices"

	"gokin/internal/chat"
)

// RestoreSDKTaskReports loads the ready reports of the selected SDK session.
// Claims left by another process are ambiguous and must never dispatch again.
func (a *App) RestoreSDKTaskReports(stream *HeadlessStreamState, stderr io.Writer) error {
	lineage := a.captureConversationLineage()
	if !a.sdkTaskReportsDurable() {
		return nil
	}
	var ready []chat.SerializedSDKTaskReport
	var dropped int
	if err := a.updateSDKTaskReports(lineage, func(reports []chat.SerializedSDKTaskReport) []chat.SerializedSDKTaskReport {
		ready = slices.DeleteFunc(reports, func(report chat.SerializedSDKTaskReport) bool { return report.Claimed })
		dropped = len(reports) - len(ready)
		return ready
	}); err != nil {
		return err
	}
	if dropped != 0 {
		fmt.Fprintf(stderr, "Warning: %d interrupted SDK task report turn(s) may have run before exit and were not replayed. Inspect the session before retrying.\n", dropped)
	}
	for _, report := range ready {
		stream.taskReports.enqueue(&SDKTaskReport{lineage: lineage, runID: report.RunID, text: report.Text, durable: true})
	}
	return nil
}

// SDKTaskReportsCanRun leaves notices queued while human recovery is pending.
func (a *App) SDKTaskReportsCanRun() bool {
	return a.session != nil && len(a.session.GetPendingRecoveries()) == 0
}

func (a *App) sdkTaskReportsDurable() bool {
	return a.sessionManager != nil && a.sessionManager.PersistenceEnabled()
}

func (a *App) updateSDKTaskReports(lineage conversationLineage, change func([]chat.SerializedSDKTaskReport) []chat.SerializedSDKTaskReport) error {
	a.sessionLeaseMu.Lock()
	defer a.sessionLeaseMu.Unlock()
	if a.session.GetID() != lineage.sessionID {
		return nil
	}
	before := a.session.GetSDKTaskReports()
	after := change(slices.Clone(before))
	if slices.Equal(before, after) {
		return nil
	}
	if err := chat.ValidateSDKTaskReports(after); err != nil {
		return err
	}
	if a.sessionLease == nil {
		lease, err := chat.AcquireSessionWriterLease(lineage.sessionID)
		if err != nil {
			return err
		}
		a.sessionLease = lease
	}
	if !a.sessionLease.IsActive() || a.sessionLease.SessionID() != lineage.sessionID {
		return fmt.Errorf("SDK task report writer belongs to a different session")
	}
	return a.sessionManager.ApplyAndSave(func() (func(), error) {
		a.session.SetSDKTaskReports(after)
		return func() { a.session.SetSDKTaskReports(before) }, nil
	})
}

func (a *App) saveSDKTaskReport(report *SDKTaskReport) error {
	if !a.sdkTaskReportsDurable() {
		return nil
	}
	report.durable = true
	return a.updateSDKTaskReports(report.lineage, func(reports []chat.SerializedSDKTaskReport) []chat.SerializedSDKTaskReport {
		if a.recoveryEpoch.Load() != report.lineage.epoch {
			return reports
		}
		return append(reports, chat.SerializedSDKTaskReport{RunID: report.runID, Text: report.text})
	})
}

func (a *App) claimSDKTaskReport(report *SDKTaskReport) (bool, error) {
	if !report.durable {
		return a.conversationLineageMatches(report.lineage), nil
	}
	admitted := false
	err := a.updateSDKTaskReports(report.lineage, func(reports []chat.SerializedSDKTaskReport) []chat.SerializedSDKTaskReport {
		for i, saved := range reports {
			if saved.RunID == report.runID && saved.Text == report.text && !saved.Claimed {
				reports[i].Claimed = true
				admitted = true
				break
			}
		}
		return reports
	})
	return admitted && err == nil, err
}

func (a *App) completeSDKTaskReport(report *SDKTaskReport) error {
	return a.updateSDKTaskReports(report.lineage, func(reports []chat.SerializedSDKTaskReport) []chat.SerializedSDKTaskReport {
		return slices.DeleteFunc(reports, func(saved chat.SerializedSDKTaskReport) bool {
			return saved.RunID == report.runID && saved.Claimed
		})
	})
}

func (a *App) prepareSDKTaskReportDelivery(stream *HeadlessStreamState, task *sdkBackgroundTask, report *SDKTaskReport) func() {
	if err := a.saveSDKTaskReport(report); err != nil {
		return func() { stream.taskReports.fail(fmt.Errorf("persist SDK task report: %w", err)) }
	}
	toMain := func() { stream.taskReports.enqueue(report) }
	admit := func() bool {
		admitted, err := a.claimSDKTaskReport(report)
		if err != nil {
			stream.taskReports.fail(fmt.Errorf("claim nested SDK task report: %w", err))
		}
		return admitted
	}
	finish := func() {
		if report.durable {
			if err := a.completeSDKTaskReport(report); err != nil {
				stream.taskReports.fail(fmt.Errorf("complete nested SDK task report: %w", err))
			}
		}
	}
	return func() {
		if !task.ReportToParent(report.text, toMain, admit, finish) {
			toMain()
		}
	}
}
