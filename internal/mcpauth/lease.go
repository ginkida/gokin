package mcpauth

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"gokin/internal/fileutil"
)

// A descriptor-owned lock serializes refresh-token rotation against other
// Gokin processes. File existence never implies that a lock is still held.
func (s FileStore) Acquire(ctx context.Context, account string) (func(), error) {
	path, err := s.path(account, true)
	if err != nil {
		return nil, err
	}
	file, err := fileutil.OpenPrivateReadWrite(filepath.Join(filepath.Dir(path), "refresh.lock"))
	if err != nil {
		return nil, fmt.Errorf("MCP OAuth credential lock is unavailable")
	}
	for {
		if err := ctx.Err(); err != nil {
			file.Close()
			return nil, err
		}
		locked, err := tryLockCredential(file)
		if err != nil {
			file.Close()
			return nil, fmt.Errorf("MCP OAuth credential locking failed")
		}
		if locked {
			return func() { unlockCredential(file); file.Close() }, nil
		}
		timer := time.NewTimer(20 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			file.Close()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}
