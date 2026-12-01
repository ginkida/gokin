package app

import (
	"context"
	"encoding/json"
	"fmt"

	"gokin/internal/mcp"
)

// ConfigureSDKPermissionModes is called once by the local CLI at launch.
// The CLI supplies the modes allowed by its retained session and bypass policy.
func (a *App) ConfigureSDKPermissionModes(initial string, allowed []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sdkPermissionModes = make(map[string]bool, len(allowed))
	for _, mode := range allowed {
		a.sdkPermissionModes[mode] = true
	}
	a.permManager.SetSDKMode(initial)
}

func (a *App) SDKCanOfferAcceptEdits(ctx context.Context) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.canOfferSDKAcceptEditsLocked(ctx)
}

func (a *App) canOfferSDKAcceptEditsLocked(ctx context.Context) bool {
	if !mcp.IsLocalSDKMCPControl(ctx) || a.shuttingDown || !a.sdkPermissionModes["acceptEdits"] ||
		a.permManager == nil || a.permManager.FileToolPolicySnapshot().ManagedOnly {
		return false
	}
	mode := a.permManager.SDKMode()
	return mode == "" || mode == "default"
}

func (a *App) CommitSDKAcceptEdits(ctx context.Context, workDir string, current func() bool) error {
	a.mu.Lock()
	if workDir != a.workDir || !a.canOfferSDKAcceptEditsLocked(ctx) || ctx.Err() != nil || !current() {
		a.mu.Unlock()
		return fmt.Errorf("SDK permission mode approval is stale or unavailable")
	}
	a.applySDKPermissionModeLocked("acceptEdits")
	return nil
}

func (a *App) setSDKPermissionMode(ctx context.Context, raw json.RawMessage) (map[string]any, error) {
	var mode string
	if json.Unmarshal(raw, &mode) != nil || mode == "" {
		return nil, fmt.Errorf("set_permission_mode requires a mode")
	}
	switch mode {
	case "default", "acceptEdits", "dontAsk", "bypassPermissions", "plan":
	case "auto":
		return nil, fmt.Errorf("Cannot set permission mode to auto: auto mode unavailable for this model")
	default:
		return nil, fmt.Errorf("unsupported permission mode %q", mode)
	}
	a.mu.Lock()
	if err := ctx.Err(); err != nil {
		a.mu.Unlock()
		return nil, err
	}
	if !a.sdkPermissionModes[mode] || a.shuttingDown {
		a.mu.Unlock()
		return nil, fmt.Errorf("permission mode %q is unavailable under this session's launch policy", mode)
	}
	a.applySDKPermissionModeLocked(mode)
	return map[string]any{}, nil
}

func (a *App) applySDKPermissionModeLocked(mode string) {
	a.permManager.SetSDKMode(mode)
	if wantPlan := mode == "plan"; a.planningModeEnabled != wantPlan {
		a.updatePlanningModeLocked(wantPlan)
	} else {
		a.mu.Unlock()
	}
}
