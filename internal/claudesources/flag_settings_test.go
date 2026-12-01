package claudesources

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadFlagSettingsAcceptsInlineAndRegularFile(t *testing.T) {
	const data = `{"agent":"reviewer","model":"haiku","effortLevel":"medium","permissions":{"allow":["Read"],"deny":["Write"],"defaultMode":"dontAsk"}}`
	path := filepath.Join(t.TempDir(), "settings with spaces.json")
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{data, path} {
		settings, err := LoadFlagSettings(source)
		if err != nil {
			t.Fatal(err)
		}
		if settings.Agent != "reviewer" || settings.Model == nil || *settings.Model != "haiku" ||
			settings.EffortLevel == nil || *settings.EffortLevel != "high" || settings.Permissions.DefaultMode != "dontAsk" ||
			strings.Join(settings.Permissions.Allow, ",") != "Read" || strings.Join(settings.Permissions.Deny, ",") != "Write" {
			t.Fatalf("decoded settings = %+v", settings)
		}
	}
	if _, err := LoadFlagSettings(filepath.Dir(path)); err == nil {
		t.Fatal("directory accepted as a settings file")
	}
	if _, err := LoadFlagSettings(data + strings.Repeat(" ", maxFlagSettingsBytes)); err == nil {
		t.Fatal("oversized settings accepted")
	}
}

func TestFlagSettingsRejectUnsupportedPolicyAndAmbiguousInput(t *testing.T) {
	for _, tc := range []struct {
		data string
		live bool
	}{
		{data: `{"permissions":{"deny":["Write"],"deny":[]}}`},
		{data: `{"permissions":{"DENY":["Write"]}}`},
		{data: `{"permissions":{"ask":"Write"}}`},
		{data: `{"permissions":{"deny":"Write"}}`},
		{data: `{"permissions":[{"deny":["Write"]}]}`},
		{data: `{"permissions":{"defaultMode":true}}`, live: true},
		{data: `{"agent":"reviewer"}`, live: true},
	} {
		if _, err := ParseFlagSettings([]byte(tc.data), tc.live); err == nil {
			t.Errorf("accepted %s (live=%t)", tc.data, tc.live)
		}
	}
}
