package app

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"

	"gokin/internal/chat"
	"gokin/internal/tasks"
)

type sdkShellOutputKey struct {
	sessionID string
	taskID    string
}

// Called under the background task lock before publishing the terminal event.
func (s *sdkBackgroundTasks) rememberShellOutput(run *sdkBackgroundTask) tasks.SDKOutputTail {
	if s.outputs == nil {
		s.outputs = make(map[sdkShellOutputKey]tasks.SDKOutputTail)
	}
	if len(s.outputOrder) == chat.MaxSDKShellOutputs {
		delete(s.outputs, s.outputOrder[0])
		s.outputOrder = s.outputOrder[1:]
	}
	key := sdkShellOutputKey{run.sessionID, run.ID}
	output := run.ReadOutput()
	s.outputs[key] = output
	s.outputOrder = append(s.outputOrder, key)
	return output
}

func (s *sdkBackgroundTasks) shellOutput(key sdkShellOutputKey) (tasks.SDKOutputTail, bool) {
	s.mu.Lock()
	live := s.tasks[key.taskID]
	if live != nil && live.sessionID == key.sessionID && live.ReadOutput != nil {
		read := live.ReadOutput
		s.mu.Unlock()
		return read(), true
	}
	output, ok := s.outputs[key]
	s.mu.Unlock()
	return output, ok
}

var sdkReferenceShellID = regexp.MustCompile(`^b[a-z0-9]{8}$`)

func (a *App) getSDKTaskOutput(ctx context.Context, rawID json.RawMessage) (map[string]any, error) {
	stream, _ := ctx.Value(sdkBackgroundStreamKey{}).(*HeadlessStreamState)
	if stream == nil {
		return nil, fmt.Errorf("get_task_output requires a streaming SDK connection")
	}
	var id string
	if err := json.Unmarshal(rawID, &id); err != nil || id == "" {
		return nil, fmt.Errorf("get_task_output requires a task_id")
	}
	sessionID := a.captureConversationLineage().sessionID
	output, found := stream.background.shellOutput(sdkShellOutputKey{sessionID, id})
	if !found {
		if !tasks.IsManagedTaskID(id) && !sdkReferenceShellID.MatchString(id) {
			return nil, fmt.Errorf("get_task_output: no shell or Monitor task with that task_id in this session")
		}
		if sessionID != "" && a.sdkTaskReportsDurable() && tasks.IsManagedTaskID(id) {
			records, err := chat.ReadSDKShellOutputs(sessionID)
			if err != nil {
				return nil, fmt.Errorf("read SDK shell output: %w", err)
			}
			for _, record := range records {
				if record.TaskID == id {
					output = tasks.SDKOutputTail{Output: record.Output, TotalBytes: record.TotalBytes, Truncated: record.Truncated}
					break
				}
			}
		}
	}
	return map[string]any{"output": output.Output, "total_bytes": output.TotalBytes, "truncated": output.Truncated}, nil
}

func (a *App) saveSDKShellOutput(sessionID, id string, output tasks.SDKOutputTail) error {
	if !a.sdkTaskReportsDurable() {
		return nil
	}
	a.sessionLeaseMu.Lock()
	defer a.sessionLeaseMu.Unlock()
	if a.session.GetID() != sessionID {
		return nil
	}
	if a.sessionLease == nil {
		lease, err := chat.AcquireSessionWriterLease(sessionID)
		if err != nil {
			return err
		}
		a.sessionLease = lease
	}
	if a.sessionLease.SessionID() != sessionID {
		return fmt.Errorf("SDK shell output writer belongs to a different session")
	}
	return chat.SaveSDKShellOutput(a.sessionLease, chat.SDKShellOutput{
		TaskID: id, Output: output.Output, TotalBytes: output.TotalBytes, Truncated: output.Truncated,
	})
}
