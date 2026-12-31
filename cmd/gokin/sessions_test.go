package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"gokin/internal/chat"
	"gokin/internal/rewind"
	"gokin/internal/testkit"

	"github.com/google/uuid"
)

func TestOfflineSessionsCLI(t *testing.T) {
	dataDir := testkit.ResolvedTempDir(t)
	project := testkit.ResolvedTempDir(t)
	otherProject := testkit.ResolvedTempDir(t)
	t.Setenv("HOME", testkit.ResolvedTempDir(t))
	t.Setenv("XDG_DATA_HOME", dataDir)
	history, err := chat.NewHistoryManager()
	if err != nil {
		t.Fatal(err)
	}
	state := &chat.SessionState{
		SDKUsage: &chat.SDKSessionUsage{
			Models: map[string]chat.SDKModelUsage{
				"glm-5.4":  {InputTokens: 12, CacheReadInputTokens: 5, CacheCreationInputTokens: 2, OutputTokens: 3, CostUSD: .001, CostBasis: "list"},
				"k3.1-pro": {InputTokens: 11, CacheReadInputTokens: 4, CacheCreationInputTokens: 1, OutputTokens: 6, CostBasis: "unknown"},
			},
			CostUSD: .001, Incomplete: true, APITime: 2 * time.Second, DurationMS: 2123,
		},
		ID: "offline-session", WorkDir: project, StartTime: time.Unix(1, 0), LastActive: time.Unix(4, 0),
		History: []chat.SerializedContent{
			{Role: "user", Parts: []chat.SerializedPart{{Type: "text", Text: "Read the file"}}},
			{Role: "model", Parts: []chat.SerializedPart{{Type: "function_call", FunctionCall: &chat.SerializedFunc{
				ID: "read-1", Name: "read", Args: map[string]any{"file_path": "main.go"},
			}}}},
		},
	}
	other := &chat.SessionState{ID: "other-session", WorkDir: otherProject, LastActive: time.Unix(8, 0)}
	if err := history.SaveFullState(state); err != nil {
		t.Fatal(err)
	}
	if err := history.SaveFullState(other); err != nil {
		t.Fatal(err)
	}
	path, err := chat.SessionSnapshotPath(state.ID)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	fields["future_field"] = json.RawMessage(`{"id":9007199254740993}`)
	data, err = json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	run := func(wantError string, args ...string) string {
		t.Helper()
		argv := append([]string{"--config", filepath.Join(dataDir, "missing-config.yaml"), "sessions"}, args...)
		cmd := exec.CommandContext(t.Context(), binary, argv...)
		cmd.Dir = project
		cmd.Env = append(os.Environ(), "GOKIN_TEST_AGENT_CALLER_CLI=1")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if wantError != "" {
			if err == nil || !strings.Contains(stderr.String(), wantError) {
				t.Fatalf("sessions %v: stdout=%s stderr=%s err=%v", args, out, &stderr, err)
			}
		} else if err != nil {
			t.Fatalf("sessions %v: stdout=%s stderr=%s err=%v", args, out, &stderr, err)
		}
		return string(out)
	}
	var sessions []chat.SessionInfo
	if err := json.Unmarshal([]byte(run("", "list", "--limit", "1")), &sessions); err != nil || len(sessions) != 1 || sessions[0].ID != other.ID {
		t.Fatalf("newest session: %+v, %v", sessions, err)
	}
	if err := json.Unmarshal([]byte(run("", "list", "--dir", ".")), &sessions); err != nil || len(sessions) != 1 || sessions[0].ID != state.ID {
		t.Fatalf("project sessions: %+v, %v", sessions, err)
	}
	var messages []chat.SerializedContent
	out := run("", "messages", state.ID, "--offset", "1", "--limit", "1")
	if err := json.Unmarshal([]byte(out), &messages); err != nil || len(messages) != 1 ||
		len(messages[0].Parts) != 1 || messages[0].Parts[0].FunctionCall == nil || messages[0].Parts[0].FunctionCall.ID != "read-1" {
		t.Fatalf("message page: %s, %v", out, err)
	}
	if out := strings.TrimSpace(run("", "messages", state.ID, "--offset", "200")); out != "[]" {
		t.Fatalf("empty message page: %s", out)
	}
	run("different project", "info", other.ID, "--dir", ".")
	run("non-negative", "messages", state.ID, "--limit", "-1")
	lease, err := chat.AcquireSessionWriterLease(state.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lease.Release() })
	var usage chat.SessionUsageReport
	if err := json.Unmarshal([]byte(run("", "usage", state.ID, "--dir", ".")), &usage); err != nil || usage.SessionID != state.ID || !usage.Recorded || usage.TotalTokens != 44 || usage.InputTokens != 35 || usage.OutputTokens != 9 || usage.CostTracked || usage.EstimatedUSD != .001 || usage.APIDurationMS != 2000 || usage.DurationMS != 2123 || len(usage.Models) != 2 {
		t.Fatalf("offline usage with active writer: %+v, %v", usage, err)
	}
	var legacy chat.SessionUsageReport
	if err := json.Unmarshal([]byte(run("", "usage", other.ID)), &legacy); err != nil || legacy.Recorded || legacy.CostTracked || legacy.Models == nil || len(legacy.Models) != 0 {
		t.Fatalf("legacy usage: %+v, %v", legacy, err)
	}
	run("different project", "usage", other.ID, "--dir", ".")
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, data) {
		t.Fatalf("usage changed saved session: %v", err)
	}
	run("lease already held", "rename", state.ID, "Blocked")
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
	run("", "rename", state.ID, "  My   reviewed session  ", "--dir", ".")
	run("", "tag", state.ID, "review")
	var info chat.SessionInfo
	out = run("", "info", state.ID)
	if err := json.Unmarshal([]byte(out), &info); err != nil || info.Title != "My reviewed session" ||
		info.Summary != info.Title || info.Tag != "review" || info.MessageCount != 2 || !info.LastActive.Equal(state.LastActive) {
		t.Fatalf("saved metadata: %s, %v", out, err)
	}
	tagged, err := history.LoadFull(state.ID)
	if err != nil {
		t.Fatal(err)
	}
	resumed := chat.NewSession()
	if err := resumed.RestoreFromState(tagged); err != nil {
		t.Fatal(err)
	}
	if resumed.GetState().Tag != "review" {
		t.Fatal("resuming discarded the saved tag")
	}
	run("", "tag", state.ID)
	actual, err := history.LoadFull(state.ID)
	if err != nil || actual.Tag != "" || actual.Title != info.Title || actual.Version != 3 {
		t.Fatalf("updated transcript: %+v, %v", actual, err)
	}
	data, err = os.ReadFile(path)
	if err != nil || !bytes.Contains(data, []byte("9007199254740993")) {
		t.Fatalf("metadata update lost future field: %v", err)
	}
}

func TestOfflineSessionsCLIExpandsArchivedHistory(t *testing.T) {
	t.Setenv("HOME", testkit.ResolvedTempDir(t))
	t.Setenv("XDG_DATA_HOME", testkit.ResolvedTempDir(t))
	project := testkit.ResolvedTempDir(t)
	session := chat.NewSession()
	session.SetWorkDir(project)
	state := session.GetState()
	root, err := chat.RewindStorageDir()
	if err != nil {
		t.Fatal(err)
	}
	store, err := rewind.Open(root, state.ID, project)
	if err != nil {
		t.Fatal(err)
	}
	textMessage := func(text string) chat.SerializedContent {
		return chat.SerializedContent{Role: "user", Parts: []chat.SerializedPart{{Type: "text", Text: text}}}
	}
	original := []chat.SerializedContent{
		textMessage("Review the result"),
		{Role: "model", Parts: []chat.SerializedPart{{Type: "function_call", FunctionCall: &chat.SerializedFunc{
			Name: "read", ID: "call-one", Args: map[string]any{"record": json.Number("9007199254740993")},
		}}}},
		{Role: "user", Parts: []chat.SerializedPart{{Type: "function_response", FunctionResp: &chat.SerializedFunc{
			Name: "read", ID: "call-one", Response: map[string]any{"record": json.Number("9007199254740993")},
		}}}},
		textMessage("After the first compression"),
	}
	userID, assistantID := uuid.New(), uuid.New()
	original[0].SDKIdentity = &chat.TranscriptMessageIdentity{SessionID: state.ID, UUID: userID.String()}
	original[1].SDKIdentity = &chat.TranscriptMessageIdentity{SessionID: state.ID, UUID: assistantID.String(), Aborted: true}
	firstResultID, secondResultID := uuid.New(), uuid.New()
	original[2].Parts = append(original[2].Parts, chat.SerializedPart{Type: "function_response",
		FunctionResp: &chat.SerializedFunc{Name: "read", ID: "call-two", Response: map[string]any{"record": "another result"}}})
	original[2].SDKResultFrames = []chat.TranscriptResultFrame{
		{TranscriptMessageIdentity: chat.TranscriptMessageIdentity{SessionID: state.ID, UUID: firstResultID.String()}, EndPart: 1},
		{TranscriptMessageIdentity: chat.TranscriptMessageIdentity{SessionID: state.ID, UUID: secondResultID.String()}, EndPart: 2},
	}
	compacted, err := store.ArchiveCompaction(original, []chat.SerializedContent{textMessage("Summary"), original[3]})
	if err != nil {
		t.Fatal(err)
	}
	state.History = compacted
	if err := session.RestoreFromState(state); err != nil {
		t.Fatal(err)
	}
	session.SetHistoryWindowHandler(func(string) {})
	if !session.TrimHistoryPrefixIfVersion(1, session.GetState().Version) {
		t.Fatal("could not create pending window")
	}
	session.AddUserMessage("Later turn")
	history, err := chat.NewHistoryManager()
	if err != nil {
		t.Fatal(err)
	}
	if err := history.SaveFull(session); err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(root, state.ID, "index.json")
	snapshot, err := chat.SessionSnapshotPath(state.ID)
	if err != nil {
		t.Fatal(err)
	}
	readFile := func(path string) []byte {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	indexBefore, snapshotBefore := readFile(index), readFile(snapshot)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, error) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), binary, append([]string{"sessions", "messages", state.ID}, args...)...)
		cmd.Env = append(os.Environ(), "GOKIN_TEST_AGENT_CALLER_CLI=1")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	readMessages := func(args ...string) []chat.SerializedContent {
		t.Helper()
		out, err := run(args...)
		if err != nil {
			t.Fatalf("read messages: %v, %s", err, out)
		}
		var messages []chat.SerializedContent
		decoder := json.NewDecoder(strings.NewReader(out))
		decoder.UseNumber()
		if err := decoder.Decode(&messages); err != nil {
			t.Fatalf("decode messages: %v, %s", err, out)
		}
		return messages
	}
	expected := append(original, textMessage("Later turn"))
	expected[0].SDKIdentity, expected[1].SDKIdentity = nil, nil
	expected[2].SDKResultFrames = nil
	if messages := readMessages(); !reflect.DeepEqual(messages, expected) {
		t.Fatalf("recovered transcript differs: %+v", messages)
	}
	var identified []savedSessionMessage
	out, err := run("--with-ids", "--limit", "2")
	if err != nil || json.Unmarshal([]byte(out), &identified) != nil ||
		len(identified) != 2 || identified[0].UUID != userID || identified[1].UUID != assistantID || !identified[1].Aborted {
		t.Fatalf("pending archive lost SDK message UUIDs: %v %s", err, out)
	}
	out, err = run("--with-ids", "--offset", "2", "--limit", "2")
	if err != nil || json.Unmarshal([]byte(out), &identified) != nil || len(identified) != 2 ||
		identified[0].UUID != firstResultID || identified[1].UUID != secondResultID ||
		len(identified[0].Message.Parts) != 1 || len(identified[1].Message.Parts) != 1 {
		t.Fatalf("pending archive lost SDK result frame boundaries: %v %s", err, out)
	}
	if !bytes.Equal(indexBefore, readFile(index)) || !bytes.Equal(snapshotBefore, readFile(snapshot)) {
		t.Fatal("export changed persisted history during pending archive recovery")
	}
	_, pending := session.PendingHistoryWindows()
	if err := store.ImportHistoryWindows(pending); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(project); err != nil {
		t.Fatal(err)
	}
	if messages := readMessages("--offset", "1", "--limit", "2"); !reflect.DeepEqual(messages, expected[1:3]) {
		t.Fatalf("expanded page after workspace removal differs: %+v", messages)
	}
	if err := os.Rename(index, index+".hidden"); err != nil {
		t.Fatal(err)
	}
	if out, err := run(); err == nil || !strings.Contains(out, "original messages for archive") {
		t.Fatalf("missing archive not detected: %v, %s", err, out)
	}
	if retained := readMessages("--retained"); len(retained) != 2 || retained[1].Parts[0].Text != "Later turn" {
		t.Fatalf("retained context unavailable after archive loss: %+v", retained)
	}
}

func TestOfflineSessionsForkArchivesLongPrefix(t *testing.T) {
	root, project := testkit.ResolvedTempDir(t), testkit.ResolvedTempDir(t)
	t.Setenv("HOME", root)
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	history, err := chat.NewHistoryManager()
	if err != nil {
		t.Fatal(err)
	}
	source := &chat.SessionState{
		ID: "offline-fork-source", WorkDir: project, Provider: "glm", Title: "Source",
		Tag: "original", Scratchpad: "Later private state",
		ToolCheckpoints: []chat.SerializedToolCheckpoint{{CallID: "write-1", ToolName: "write"}},
		Checkpoints:     map[string]int{"original-checkpoint": 1},
		RunPolicy:       &chat.SessionRunPolicy{PermissionMode: "default", ToolCeiling: []string{"read"}},
	}
	for range chat.MaxMessages + 4 {
		source.History = append(source.History, chat.SerializedContent{
			Role: "user", Parts: []chat.SerializedPart{{Type: "text", Text: "Repeated message"}},
		})
	}
	transcript := source.History
	archiveRoot, err := chat.RewindStorageDir()
	if err != nil {
		t.Fatal(err)
	}
	journal, err := rewind.Open(archiveRoot, source.ID, project)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := journal.Begin("source checkpoint", source); err != nil {
		t.Fatal(err)
	}
	source.History, err = journal.ArchiveCompaction(transcript, transcript[len(transcript)-5:])
	if err != nil {
		t.Fatal(err)
	}
	if err := history.SaveFullState(source); err != nil {
		t.Fatal(err)
	}
	path, err := chat.SessionSnapshotPath(source.ID)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sourceLease, err := chat.AcquireSessionWriterLease(source.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sourceLease.Release() })
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	run := func(errorText string, args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), binary, append([]string{"sessions"}, args...)...)
		cmd.Dir = project
		cmd.Env = replaceEnvironmentValue(os.Environ(), "GOKIN_TEST_AGENT_CALLER_CLI", "1")
		output, err := cmd.CombinedOutput()
		if errorText == "" && err != nil || errorText != "" && (err == nil || !bytes.Contains(output, []byte(errorText))) {
			t.Fatalf("sessions %v: %v\n%s", args, err, output)
		}
		return output
	}
	var page []savedSessionMessage
	output := run("", "messages", source.ID, "--with-ids", "--offset", "100", "--limit", "2")
	sourcePage := output
	if err := json.Unmarshal(output, &page); err != nil || len(page) != 2 || page[0].UUID == page[1].UUID || page[0].SessionID != source.ID {
		t.Fatalf("invalid source message identities: %v %s", err, output)
	}
	run("absent from session", "fork", source.ID, "--up-to", uuid.NewString())
	var receipt struct {
		SessionID string `json:"sessionId"`
	}
	output = run("", "fork", source.ID, "--up-to", page[0].UUID.String(), "--dir", ".")
	if err := json.Unmarshal(output, &receipt); err != nil || receipt.SessionID == "" || receipt.SessionID == source.ID {
		t.Fatalf("invalid fork receipt: %v %s", err, output)
	}
	saved, err := history.LoadFull(receipt.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Title != "Source (fork)" || saved.Tag != "" || saved.Provider != source.Provider ||
		!reflect.DeepEqual(source.RunPolicy, saved.RunPolicy) || saved.Scratchpad != "" ||
		len(saved.Checkpoints) != 0 || len(saved.ToolCheckpoints) != 0 || len(saved.History) > chat.MaxMessages {
		t.Fatalf("invalid fork state: %+v", saved)
	}
	var messages []chat.SerializedContent
	output = run("", "messages", receipt.SessionID)
	if err := json.Unmarshal(output, &messages); err != nil || !reflect.DeepEqual(messages, transcript[:101]) {
		t.Fatalf("fork did not preserve the selected prefix: %v (%d messages)", err, len(messages))
	}
	var forkPage []savedSessionMessage
	output = run("", "messages", receipt.SessionID, "--with-ids", "--offset", "100")
	if err := json.Unmarshal(output, &forkPage); err != nil || len(forkPage) != 1 || forkPage[0].UUID == page[0].UUID {
		t.Fatalf("new identity not assigned to fork messages: %v %s", err, output)
	}
	forkJournal, err := rewind.Open(archiveRoot, receipt.SessionID, project)
	if err != nil || len(forkJournal.Points()) != 0 {
		t.Fatalf("fork copied the source file checkpoints: %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("fork changed the source snapshot: %v", err)
	}
	if after := run("", "messages", source.ID, "--with-ids", "--offset", "100", "--limit", "2"); !bytes.Equal(sourcePage, after) {
		t.Fatal("fork changed identifiers in the source transcript")
	}
	full := run("", "fork", source.ID)
	if err := json.Unmarshal(full, &receipt); err != nil || receipt.SessionID == "" {
		t.Fatalf("full fork receipt: %v %s", err, full)
	}
	full = run("", "messages", receipt.SessionID)
	if err := json.Unmarshal(full, &messages); err != nil || !reflect.DeepEqual(messages, transcript) {
		t.Fatalf("full fork differs: %v (%d messages)", err, len(messages))
	}
}
