//go:build !unix && !windows

package chat

import (
	"fmt"
	"os"
)

func openDirectoryIdentity(_ *os.File, _ os.FileInfo) (string, error) {
	return "", fmt.Errorf("worktree directory identity is unavailable on this platform")
}
