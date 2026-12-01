package chat

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"gokin/internal/fileutil"
)

const sdkShellOutputDir = "sdk-shell-output"
const MaxSDKShellOutputs = 128
const maxSDKShellOutputFile = MaxSDKShellOutputs * (6*(8<<10) + 256)

// SDKShellOutput is kept separately from model history and exported sessions.
type SDKShellOutput struct {
	TaskID     string `json:"task_id"`
	Output     string `json:"output"`
	TotalBytes int64  `json:"total_bytes"`
	Truncated  bool   `json:"truncated"`
}

func sdkShellOutputPath(sessionID string, create bool) (string, error) {
	if err := ValidateSessionID(sessionID); err != nil {
		return "", err
	}
	sessions, err := getSessionsDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(sessions, sdkShellOutputDir, sessionID)
	for _, path := range []string{sessions, filepath.Dir(dir), dir} {
		f, err := openPrivateDir(path, create)
		if err != nil {
			return "", err
		}
		if err := f.Close(); err != nil {
			return "", err
		}
	}
	return filepath.Join(dir, "tails.json"), nil
}

func ReadSDKShellOutputs(sessionID string) ([]SDKShellOutput, error) {
	path, err := sdkShellOutputPath(sessionID, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return readSDKShellOutputs(path)
}

func readSDKShellOutputs(path string) ([]SDKShellOutput, error) {
	data, err := fileutil.ReadPrivateFile(path, maxSDKShellOutputFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var records []SDKShellOutput
	if err := json.Unmarshal(data, &records); err != nil {
		return nil, err
	}
	if len(records) > MaxSDKShellOutputs {
		return nil, fmt.Errorf("too many saved SDK shell outputs")
	}
	for _, record := range records {
		if !validSDKShellOutput(record) {
			return nil, fmt.Errorf("invalid saved SDK shell output")
		}
	}
	return records, nil
}

func validSDKShellOutput(record SDKShellOutput) bool {
	return len(record.TaskID) > 0 && len(record.TaskID) <= 128 &&
		len(record.Output) <= 3*(8<<10) && record.TotalBytes >= 0
}

func SaveSDKShellOutput(lease *SessionWriterLease, record SDKShellOutput) error {
	if !lease.IsActive() {
		return errors.New("SDK shell output requires an active session writer")
	}
	if !validSDKShellOutput(record) {
		return errors.New("invalid SDK shell output")
	}
	path, err := sdkShellOutputPath(lease.SessionID(), true)
	if err != nil {
		return err
	}
	records, err := readSDKShellOutputs(path)
	if err != nil {
		return err
	}
	records = slices.DeleteFunc(records, func(saved SDKShellOutput) bool { return saved.TaskID == record.TaskID })
	if len(records) >= MaxSDKShellOutputs {
		records = records[len(records)-MaxSDKShellOutputs+1:]
	}
	data, err := json.Marshal(append(records, record))
	if err != nil {
		return err
	}
	return writeSessionSnapshot(path, data)
}
