package tasks

import (
	"strings"
	"testing"
)

func TestSDKOutputTailKeepsLatestBytesAfterDiskCut(t *testing.T) {
	task := NewTask("shell", "", t.TempDir())
	task.Output.sdkTail = make([]byte, 0, sdkOutputLimit)
	task.Output.diskCut = true
	task.Output.truncated = true
	first := strings.Repeat("a", 4*sdkOutputLimit)
	second := strings.Repeat("b", sdkOutputLimit-7) + "ENDING!"
	for _, chunk := range []string{first, second[:9], second[9:]} {
		_, _ = task.Output.Write([]byte(chunk))
	}
	wantTotal := int64(len(first) + len(second))
	if got := task.SDKOutputTail(); got.Output != second || got.TotalBytes != wantTotal || !got.Truncated {
		t.Fatalf("running snapshot = %d bytes (%d total), truncated %v", len(got.Output), got.TotalBytes, got.Truncated)
	}
	task.Status, task.ExitCode = StatusFailed, 7
	close(task.done)
	const footer = "\n[exited with code 7]\n"
	want := second[len(footer):] + footer
	if got := task.SDKOutputTail(); got.Output != want || got.TotalBytes != wantTotal+int64(len(footer)) || !got.Truncated {
		t.Fatalf("terminal snapshot = %d bytes (%d total), truncated %v", len(got.Output), got.TotalBytes, got.Truncated)
	}
}
