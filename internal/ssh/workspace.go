package ssh

import (
	"crypto/sha256"
	"fmt"
	"strings"
)

// Workspace identifies a user-selected remote directory and its resolved SSH destination.
type Workspace struct {
	Alias string `json:"alias"`
	Host  string `json:"host"`
	User  string `json:"user"`
	Port  int    `json:"port"`
	Dir   string `json:"directory"`
}

// ID binds tool permissions and retry arguments to the same SSH destination.
func (w Workspace) ID() string {
	input := fmt.Sprintf("%q %q %q %d %q", w.Alias, w.Host, w.User, w.Port, w.Dir)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(input)))
}

func ValidWorkDir(dir string) bool {
	return strings.HasPrefix(dir, "/") && !strings.ContainsAny(dir, "\x00\r\n")
}
