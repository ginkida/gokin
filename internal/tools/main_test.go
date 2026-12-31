package tools

import (
	"os"
	"path/filepath"
	"testing"
)

// Native SSH tests must never create control sockets/config in the user's
// real .ssh directory. Keep the override short enough for Unix socket paths.
func TestMain(m *testing.M) {
	root, err := os.MkdirTemp("", "gkr-")
	if err != nil {
		panic(err)
	}
	os.Setenv("GOKIN_SSH_RUNTIME_DIR", root)
	// Hosted clients in these tests must not change the user's provider scores.
	os.Setenv("GOKIN_PROVIDER_HEALTH_FILE", filepath.Join(root, "provider_health.json"))
	code := m.Run()
	os.RemoveAll(root)
	os.Exit(code)
}
