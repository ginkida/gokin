package tools

import (
	"testing"

	"gokin/internal/permission"
)

// Both dispatchers build their permission context with this function.
func TestDispatchContextCarriesReadDenyRules(t *testing.T) {
	manager := permission.NewManager(nil, true)
	manager.SetRunToolRules(nil, []string{"read(./private/**)"})
	ctx := ContextWithLSPReadPolicy(t.Context(), manager, NewRegistry(), t.TempDir())
	if !permission.ReadDenied(ctx, "private/a") || permission.ReadDenied(ctx, "public/a") {
		t.Fatal("tools cannot see the Read deny rules")
	}
}
