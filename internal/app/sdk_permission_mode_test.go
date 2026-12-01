package app

import (
	"testing"

	"gokin/internal/mcp"
	"gokin/internal/permission"
)

func TestSDKAcceptEditsCallbackRequiresCurrentLocalAuthority(t *testing.T) {
	a := &App{workDir: t.TempDir(), permManager: permission.NewManager(nil, true)}
	ctx := mcp.ContextWithLocalSDKMCPControl(mcp.ContextWithSDKConnection(t.Context(), nil))
	current := func() bool { return true }
	a.ConfigureSDKPermissionModes("default", []string{"default"})
	if a.SDKCanOfferAcceptEdits(ctx) || a.CommitSDKAcceptEdits(ctx, a.workDir, current) == nil {
		t.Fatal("accepted a mode outside the retained session ceiling")
	}
	a.ConfigureSDKPermissionModes("default", []string{"default", "acceptEdits"})
	if a.SDKCanOfferAcceptEdits(t.Context()) || a.CommitSDKAcceptEdits(t.Context(), a.workDir, current) == nil {
		t.Fatal("accepted a mode update without a local SDK connection")
	}
	a.permManager.InstallFileToolPolicy(permission.FileToolPolicy{ManagedOnly: true})
	if a.SDKCanOfferAcceptEdits(ctx) || a.CommitSDKAcceptEdits(ctx, a.workDir, current) == nil {
		t.Fatal("offered or accepted the mode under managed-only permissions")
	}
	a.permManager.InstallFileToolPolicy(permission.FileToolPolicy{})
	if !a.SDKCanOfferAcceptEdits(ctx) {
		t.Fatal("expected an offer for the default local mode")
	}
	if err := a.CommitSDKAcceptEdits(ctx, a.workDir, func() bool { return false }); err == nil {
		t.Fatal("accepted a stale mode update")
	}
	if err := a.CommitSDKAcceptEdits(ctx, a.workDir, current); err != nil {
		t.Fatal(err)
	}
	if a.permManager.SDKMode() != "acceptEdits" || a.SDKCanOfferAcceptEdits(ctx) {
		t.Fatal("expected the selected mode to take effect and stop being offered")
	}
}
