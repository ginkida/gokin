//go:build unix

package chat

import (
	"fmt"
	"os"
	"syscall"
)

func openDirectoryIdentity(_ *os.File, info os.FileInfo) (string, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", fmt.Errorf("could not identify worktree directory")
	}
	return fmt.Sprintf("%d:%d", stat.Dev, stat.Ino), nil
}
