package claudesources

import "testing"

func TestSettingsReportPreservesEmptyHookListAndIsDetached(t *testing.T) {
	settings, err := ParseFlagSettings([]byte(`{"hooks":{"PostToolUse":[]}}`), false)
	if err != nil {
		t.Fatal(err)
	}
	raw := settings.ReportFields()
	raw["hooks"][0] = '!'
	next := settings.ReportFields()
	merged := MergeSettingsReport(nil, next)
	if got := string(merged["hooks"]); got != `{"PostToolUse":[]}` {
		t.Fatalf("merged hooks = %s", got)
	}
}
