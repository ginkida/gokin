package agent

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMain keeps provider-health scores out of the user's configuration.
// Tests here run real fallback chains, and their simulated outages would
// reorder the providers of an installed gokin.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "gokin-agent-test-")
	if err != nil {
		panic(err)
	}
	os.Setenv("GOKIN_PROVIDER_HEALTH_FILE", filepath.Join(dir, "provider_health.json"))
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
