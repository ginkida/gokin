package agent

import (
	"context"
	"errors"
	"testing"

	"gokin/internal/tools"
)

func TestForegroundTaskCallerCancellation(t *testing.T) {
	for _, promoted := range []bool{false, true} {
		name := "before-transfer"
		if promoted {
			name = "after-transfer"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			started := make(chan *foregroundTask, 1)
			release := make(chan struct{})
			defer close(release)
			workerErr := make(chan error, 1)
			result := make(chan error, 1)
			go func() {
				_, err := runForegroundTask(ctx, func(worker context.Context, task *foregroundTask) (string, error) {
					started <- task
					if promoted {
						select {
						case <-ctx.Done():
						case <-release:
						}
					} else {
						<-worker.Done()
					}
					workerErr <- worker.Err()
					return "worker", worker.Err()
				})
				result <- err
			}()
			task := <-started
			if promoted {
				if !task.promote("worker") || task.promote("worker") {
					t.Fatal("expected exactly one transfer")
				}
				if err := <-result; !errors.Is(err, tools.ErrTaskBackgrounded) {
					t.Fatalf("foreground result = %v", err)
				}
			}
			cancel()
			if promoted {
				if err := <-workerErr; err != nil {
					t.Fatalf("transferred worker was canceled: %v", err)
				}
			} else {
				if task.promote("worker") {
					t.Fatal("canceled caller transferred its task")
				}
				if err := <-result; !errors.Is(err, context.Canceled) {
					t.Fatalf("foreground result = %v", err)
				}
			}
		})
	}
}
