//go:build !unix

package claudesources

import "os"

func ownedByCurrentUser(os.FileInfo) bool { return false }
