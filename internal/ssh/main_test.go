package ssh

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	root, err := os.MkdirTemp("", "gkr-")
	if err != nil {
		panic(err)
	}
	os.Setenv("GOKIN_SSH_RUNTIME_DIR", root)
	code := m.Run()
	os.RemoveAll(root)
	os.Exit(code)
}
