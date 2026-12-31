//go:build unix

package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"gokin/internal/chat"
	"gokin/internal/config"
	"gokin/internal/permission"
	"gokin/internal/testkit"
	"gokin/internal/tools"
)

func previewReviewExecutor(t *testing.T, maxFiles int) (string, *tools.Executor) {
	t.Helper()
	root, b := previewReviewBuilder(t, maxFiles)
	return root, b.executor
}

func previewReviewBuilder(t *testing.T, maxFiles int) (string, *Builder) {
	t.Helper()
	root := testkit.ResolvedTempDir(t)
	cfg := &config.Config{}
	cfg.Tools.ProactiveContext.Enabled = true
	cfg.Tools.ProactiveContext.MaxFiles = maxFiles
	cfg.Tools.ProactiveContext.MaxLinesPerFile = 40
	b := NewBuilder(cfg, root)
	t.Cleanup(b.cancel)
	b.session = chat.NewSession()
	b.registry = tools.NewRegistry()
	b.registry.MustRegister(tools.NewReadTool(root))
	b.executor = tools.NewExecutor(b.registry, nil, 5*time.Second)
	b.readTracker = tools.NewFileReadTracker()
	b.executor.SetReadTracker(b.readTracker)
	b.executor.SetToolCache(tools.NewToolResultCache(tools.DefaultCacheConfig()))
	if err := b.initIntegrations(); err != nil {
		t.Fatal(err)
	}
	return root, b
}

func writePreviewReviewFile(t *testing.T, root, name, content string) string {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func readPreviewReviewFile(t *testing.T, executor *tools.Executor, path string) tools.ToolResult {
	t.Helper()
	result, err := executor.InvokeTool(t.Context(), "read", map[string]any{"file_path": path})
	if err != nil || !result.Success {
		t.Fatalf("read %s: %+v, %v", path, result, err)
	}
	return result
}

// blockingPreview stands for preview I/O on a disk that does not answer.
type blockingPreview struct{ entered, release chan struct{} }

func (p blockingPreview) RelatedBlock(string, map[string]bool) string {
	close(p.entered)
	<-p.release
	return ""
}

func TestCancelledPreviewDoesNotBlockSessionReset(t *testing.T) {
	root, executor := previewReviewExecutor(t, 1)
	source := writePreviewReviewFile(t, root, "foo.go", "package fixture\n")
	preview := blockingPreview{entered: make(chan struct{}), release: make(chan struct{})}
	readTool, _ := executor.Registry().Get("read")
	readTool.(*tools.ReadTool).SetProactiveContext(preview)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		_, _ = executor.InvokeTool(ctx, "read", map[string]any{"file_path": source})
	}()
	select {
	case <-preview.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("the read did not reach the preview")
	}
	resetDone := make(chan struct{})
	t.Cleanup(func() {
		close(preview.release)
		select {
		case <-resetDone:
		case <-time.After(3 * time.Second):
			t.Error("reset did not complete after releasing preview I/O")
		}
	})
	cancel()
	select {
	case <-readDone:
	case <-time.After(time.Second):
		t.Error("executor did not abandon the cancelled read")
	}
	go func() { executor.ResetSession(); close(resetDone) }()
	select {
	case <-resetDone:
	case <-time.After(500 * time.Millisecond):
		t.Error("cancelled preview I/O blocked session reset")
	}
}

func TestPreviewIgnoresSpecialFilesAndHonorsReadRules(t *testing.T) {
	root, b := previewReviewBuilder(t, 3)
	a := writePreviewReviewFile(t, root, "a.go", "package fixture\n")
	writePreviewReviewFile(t, root, "b.go", "package fixture\n// denied\n")
	writePreviewReviewFile(t, root, "c.go", "package fixture\n// shown\n")
	if err := syscall.Mkfifo(filepath.Join(root, "a_test.go"), 0600); err != nil {
		t.Fatal(err)
	}
	b.permManager = permission.NewManager(nil, true)
	b.permManager.SetRunToolRules(nil, []string{"read(./b.go)"})
	got := readPreviewReviewFile(t, b.executor, a).Content
	if strings.Contains(got, "// denied") || !strings.Contains(got, "// shown") {
		t.Fatalf("previews: %s", got)
	}
}

func TestUndeliveredPreviewRemainsAvailable(t *testing.T) {
	root, executor := previewReviewExecutor(t, 1)
	a := writePreviewReviewFile(t, root, "a.go", "package fixture\n")
	b := writePreviewReviewFile(t, root, "b.go", "package fixture\n")
	writePreviewReviewFile(t, root, "c.go", "package fixture\n")
	if first := readPreviewReviewFile(t, executor, a); !strings.Contains(first.Content, "### b.go") {
		t.Fatalf("first read did not preview b: %s", first.Content)
	}
	if duplicate := readPreviewReviewFile(t, executor, a); !strings.HasPrefix(duplicate.Content, "[Unchanged since turn ") {
		t.Fatalf("duplicate did not return a stub: %s", duplicate.Content)
	}
	// Remove a so it cannot consume the sole preview slot on the next read.
	if err := os.Remove(a); err != nil {
		t.Fatal(err)
	}
	if next := readPreviewReviewFile(t, executor, b); !strings.Contains(next.Content, "### c.go") {
		t.Fatalf("c was suppressed without ever being delivered: %s", next.Content)
	}
}

func TestChangedPreviewFileIsUncovered(t *testing.T) {
	root, executor := previewReviewExecutor(t, 3)
	a := writePreviewReviewFile(t, root, "a.go", "package fixture\n")
	writePreviewReviewFile(t, root, "b.go", "package fixture\n// old\n")
	c := writePreviewReviewFile(t, root, "c.go", "package fixture\n")
	if first := readPreviewReviewFile(t, executor, a); !strings.Contains(first.Content, "// old") {
		t.Fatalf("fixture did not preview b: %s", first.Content)
	}
	writePreviewReviewFile(t, root, "b.go", "package fixture\n// changed outside the executor\n")
	if next := readPreviewReviewFile(t, executor, c); !strings.Contains(next.Content, "// changed outside the executor") {
		t.Fatalf("changed b was suppressed by stale preview coverage: %s", next.Content)
	}
}
