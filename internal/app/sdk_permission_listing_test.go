package app

import (
	"encoding/json"
	"strings"
	"testing"

	"gokin/internal/claudesources"
	"gokin/internal/config"
	"gokin/internal/permission"
)

func TestSDKPermissionListingWithholdsSessionStateAndRuleContent(t *testing.T) {
	a := &App{config: &config.Config{}, workDir: "/fixture-private-work", permManager: permission.NewManager(nil, true)}
	flags, err := claudesources.ParseFlagSettings([]byte(`{"permissions":{"ask":["Bash(fixture-private-command:*)"],"allow":["Read"]}}`), false)
	if err != nil {
		t.Fatal(err)
	}
	a.ConfigureSDKLaunchSettings("", flags)
	a.ConfigureSDKPermissionListing(nil, []string{"Write"}, []string{"/fixture-private-arg"})
	err = a.ConfigureRunPermissionRules(permission.RunToolRules{Ask: flags.Permissions.Ask, Allow: flags.Permissions.Allow, Deny: []string{"Write"}})
	if err != nil {
		t.Fatal(err)
	}
	result, err := a.HandleSDKControl(t.Context(), json.RawMessage(`{"subtype":"list_permission_rules"}`))
	if err != nil {
		t.Fatal(err)
	}
	state := result["state"].(sdkPermissionState)
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if !state.Withheld || len(state.WorkspaceDirectories) != 0 || len(state.Rules) != 2 ||
		state.Rules[1].Rule != "Bash(withheld)" || state.Rules[1].Description != nil ||
		strings.Contains(string(data), "fixture-private") || strings.Contains(string(data), "Write") {
		t.Fatalf("unexpected withheld state: %s", data)
	}
}
