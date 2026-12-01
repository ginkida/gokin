//go:build unix

package securefs

import "golang.org/x/sys/unix"

// NONBLOCK prevents a regular file replaced with a FIFO from stalling open.
const rootReadFlags = unix.O_RDONLY | unix.O_NONBLOCK | unix.O_NOFOLLOW
