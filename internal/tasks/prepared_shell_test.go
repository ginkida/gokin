package tasks

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"gokin/internal/workspace"
)

func TestPreparedShellTransferOwnsCancellationAndWriteCompletion(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses a Unix shell")
	}
	dir := t.TempDir()
	manager := NewManager(dir)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	completed := make(chan bool, 1)
	ctx = ContextWithWriteCompletion(ctx, func(success bool) workspace.Delta {
		completed <- success
		return workspace.Delta{Paths: []string{"written"}}
	})
	cmd := exec.Command("sh", "-c", "printf before; while [ ! -f release ]; do sleep 0.02; done; printf after; touch written")
	cmd.Dir = dir
	setProcAttr(cmd)
	var stdout, stderr bytes.Buffer
	task, err := manager.StartPreparedShell(ctx, cmd, "fixture", func() {}, func() {}, &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		task.Cancel()
		select {
		case <-task.Done():
		case <-time.After(time.Second):
			t.Error("prepared shell did not stop")
		}
	})
	detached := make(chan struct{})
	if !task.DetachPreparedShell(ctx, time.Minute, detached) {
		t.Fatal("could not transfer live process")
	}
	<-detached
	cancel()
	task.CancelIfForeground()
	if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-task.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("transferred process did not finish")
	}
	select {
	case success := <-completed:
		if !success {
			t.Fatal("workspace observation received a failed process")
		}
	default:
		t.Fatal("process completion did not publish workspace observation")
	}
	info := task.GetInfo()
	if info.WriteDelta == nil || len(info.WriteDelta.Paths) != 1 || info.WriteDelta.Paths[0] != "written" {
		t.Fatalf("workspace delta = %+v", info.WriteDelta)
	}
	if stdout.String() != "beforeafter" || task.GetOutput() != "beforeafter" {
		t.Fatalf("stdout = %q, task output = %q", stdout.String(), task.GetOutput())
	}
}
