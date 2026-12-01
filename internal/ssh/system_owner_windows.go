//go:build windows

package ssh

import (
	"fmt"
	"os"
	"os/exec"
)

func startOwnedSystemMaster(string, []string, []string, string) (*exec.Cmd, *os.File, error) {
	return nil, nil, fmt.Errorf("persistent OpenSSH masters are unavailable on Windows")
}
