package chat

import (
	"fmt"
	"slices"
	"strings"
)

const MaxSDKTaskReports = 128

// SerializedSDKTaskReport records the report before its terminal SDK event.
// Claimed reports may have already dispatched model or tool calls.
type SerializedSDKTaskReport struct {
	RunID   string `json:"run_id"`
	Text    string `json:"text"`
	Claimed bool   `json:"claimed,omitempty"`
}

func ValidateSDKTaskReports(reports []SerializedSDKTaskReport) error {
	if len(reports) > MaxSDKTaskReports {
		return fmt.Errorf("SDK background task report queue exceeded its capacity")
	}
	ids := make(map[string]bool, len(reports))
	for _, report := range reports {
		if report.RunID == "" || len(report.RunID) > 128 || strings.ContainsAny(report.RunID, "\x00\n\r") ||
			report.Text == "" || len(report.Text) > 128<<10 || ids[report.RunID] {
			return fmt.Errorf("invalid saved SDK background task report")
		}
		ids[report.RunID] = true
	}
	return nil
}

func (s *Session) GetSDKTaskReports() []SerializedSDKTaskReport {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.sdkTaskReports)
}

func (s *Session) SetSDKTaskReports(reports []SerializedSDKTaskReport) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sdkTaskReports = slices.Clone(reports)
}
