//go:build !unix

package securefs

import "os"

const rootReadFlags = os.O_RDONLY
