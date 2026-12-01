package tools

import (
	"context"
	"strings"
	"testing"
)

type fakeRemoteTaskRunner struct {
	info    RemoteTaskInfo
	cancels int
}

func (r *fakeRemoteTaskRunner) ListRemoteTasks() []RemoteTaskInfo { return []RemoteTaskInfo{r.info} }
func (r *fakeRemoteTaskRunner) RemoteTask(id string) (RemoteTaskInfo, bool) {
	return r.info, id == r.info.ID
}
func (r *fakeRemoteTaskRunner) WaitRemoteTask(ctx context.Context, id string) (RemoteTaskInfo, error) {
	return r.info, nil
}
func (r *fakeRemoteTaskRunner) CancelRemoteTask(ctx context.Context, id string) error {
	r.cancels++
	r.info.CancelRequested = true
	return nil
}

func TestRemoteTaskOutputPaginationRetainsEntireResult(t *testing.T) {
	text := strings.Repeat("long remote output\n", 5000)
	runner := &fakeRemoteTaskRunner{info: RemoteTaskInfo{ID: "mcp_test", Server: "fixture", Tool: "long", Status: "completed", Completed: true, Output: text}}
	tool := NewTaskOutputTool()
	tool.SetRemoteRunner(runner)
	var collected strings.Builder
	offset := int64(0)
	for attempts := 0; attempts < 10; attempts++ {
		result, err := tool.Execute(t.Context(), map[string]any{"task_id": runner.info.ID, "offset": offset})
		if err != nil || !result.Success {
			t.Fatalf("output: %#v %v", result, err)
		}
		data := result.Data.(map[string]any)
		page := data["output"].(string)
		if int64(len(page)) > maxTaskOutputReadBytes {
			t.Fatal("output escaped page bounds")
		}
		collected.WriteString(page)
		next := data["next_offset"].(int64)
		if next == int64(len(text)) {
			break
		}
		if next <= offset {
			t.Fatal("pagination stopped making progress")
		}
		offset = next
	}
	if collected.String() != text {
		t.Fatal("remote result lost bytes between pages")
	}
}
