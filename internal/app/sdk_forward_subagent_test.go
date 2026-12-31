package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	"gokin/internal/agent"
	"gokin/internal/client"
	"gokin/internal/commands"
	"gokin/internal/skills"
	"gokin/internal/testkit"
	"gokin/internal/tools"

	"google.golang.org/genai"
)

func TestSDKForegroundSubagentForwardingPreservesJournal(t *testing.T) {
	for _, forward := range []bool{false, true} {
		name := "default"
		if forward {
			name = "enabled"
		}
		t.Run(name, func(t *testing.T) {
			var wire bytes.Buffer
			var saved []json.RawMessage
			lineage := conversationLineage{sessionID: "session", epoch: 1}
			p := newSDKJSONPresenter(&wire, lineage.sessionID, true, false)
			p.forwardSubagentText = forward
			p.lineage = lineage
			p.delegated = &sdkDelegatedTranscript{}
			p.delegated.begin(lineage, func(frames []json.RawMessage) error {
				saved = append(saved, frames...)
				return nil
			})
			event := client.MessageEvent{AgentID: "child", ParentToolUseID: "delegate", ID: "round"}
			event.Kind = "subagent_prompt"
			event.Content = genai.NewContentFromText("submitted child prompt", genai.RoleUser)
			p.Observe(event)
			event.Kind = "start"
			p.Observe(event)
			event.Kind, event.Text = "delta", "child partial text"
			p.Observe(event)
			event.Kind = "content"
			event.Content = &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
				{Text: "working on source"},
				{Text: "internal checkpoint", Thought: true, ThoughtSignature: []byte("signature")},
				{FunctionCall: &genai.FunctionCall{ID: "read-1", Name: "read"}},
			}}
			p.Observe(event)
			event.Content = &genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{
				{FunctionResponse: &genai.FunctionResponse{ID: "read-1", Name: "read", Response: map[string]any{"content": "source result"}}},
			}}
			p.Observe(event)
			event.Content = genai.NewContentFromText("child done", genai.RoleModel)
			event.Response = &client.Response{Thinking: "unsigned reasoning"}
			p.Observe(event)
			if err := p.delegated.finish(true); err != nil {
				t.Fatal(err)
			}
			output := wire.String()
			if strings.Contains(output, "stream_event") || !strings.Contains(output, "source result") ||
				!strings.Contains(output, "submitted child prompt") ||
				!strings.Contains(output, `"parent_tool_use_id":"delegate"`) ||
				strings.Contains(output, "working on source") != forward ||
				strings.Contains(output, "child done") != forward ||
				strings.Contains(output, "unsigned reasoning") != forward ||
				strings.Contains(output, `"type":"thinking"`) != forward {
				t.Fatalf("SDK output: %s", output)
			}
			if len(saved) != 4 || !bytes.Contains(saved[0], []byte("submitted child prompt")) ||
				!bytes.Contains(saved[1], []byte("working on source")) || !bytes.Contains(saved[3], []byte("child done")) {
				t.Fatalf("journal lost hidden text: %s", saved)
			}
			var visible, journal struct{ UUID string }
			if err := json.NewDecoder(&wire).Decode(&visible); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(saved[0], &journal); err != nil || visible.UUID == "" || visible.UUID != journal.UUID {
				t.Fatalf("wire UUID = %q, saved UUID = %q, error = %v", visible.UUID, journal.UUID, err)
			}
		})
	}
}

func TestSDKFirstDelegatedMessageUsesSubmittingTool(t *testing.T) {
	for _, name := range []string{"task", "skill"} {
		t.Run(name, func(t *testing.T) {
			const marker = "submitted child input"
			const callID = "model-launch"
			args := map[string]any{"prompt": marker, "subagent_type": "general"}
			if name == "skill" {
				args = map[string]any{"name": "fixture"}
			}
			model := &sharedBudgetTestClient{MockClient: testkit.NewMockClient()}
			model.SetModel("glm-5.3-flash")
			model.EnqueueScript(testkit.ResponseScript{Chunks: []client.ResponseChunk{
				{FunctionCalls: []*genai.FunctionCall{{ID: callID, Name: name, Args: args}}},
				{Done: true, InputTokens: 10, OutputTokens: 5},
			}}).EnqueueText("child answer").EnqueueText("root answer")
			task := tools.NewTaskTool()
			a, exec := newHeadlessPolicyTestApp(t, model.MockClient, task)
			a.client = model
			exec.SetClient(model)
			if name == "skill" {
				root := filepath.Join(a.workDir, "skills")
				skill := filepath.Join(root, "fixture", "SKILL.md")
				if err := os.MkdirAll(filepath.Dir(skill), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(skill, []byte("---\ndescription: Test a forked skill\ncontext: fork\nbackground: false\n---\n"+marker), 0o600); err != nil {
					t.Fatal(err)
				}
				catalog := skills.NewCatalog([]skills.Root{{Path: root, Source: "claude-global"}})
				if err := a.registry.Register(tools.NewSkillToolWithCatalogAndWorkDir(catalog, a.workDir)); err != nil {
					t.Fatal(err)
				}
			}
			runner := agent.NewRunner(a.ctx, model, a.registry, a.workDir)
			a.agentRunner = runner
			types := agent.NewAgentTypeRegistry()
			runner.SetTypeRegistry(types)
			task.SetRunner(&agentRunnerAdapter{runner: runner})
			task.SetAgentTypeProvider(types)

			var wire bytes.Buffer
			result, err := a.RunHeadlessWithOptions(t.Context(), "Run the fixture.", HeadlessOptions{
				SDKProtocol: true, SDKBackgroundTasks: true, StreamState: NewHeadlessStreamState(),
				OutputFormat: HeadlessOutputStreamJSON, Stdout: &wire, Stderr: io.Discard, NoSelfReview: true,
			})
			if err != nil || result.Result != "root answer" {
				t.Fatalf("turn = %+v, %v, stream = %s", result, err, &wire)
			}
			dec := json.NewDecoder(bytes.NewReader(wire.Bytes()))
			for dec.More() {
				var frame struct {
					Type    string `json:"type"`
					Parent  string `json:"parent_tool_use_id"`
					AgentID string `json:"agent_id"`
					Message struct {
						Content []struct {
							Type string `json:"type"`
							Text string `json:"text"`
						} `json:"content"`
					} `json:"message"`
				}
				if err := dec.Decode(&frame); err != nil {
					t.Fatal(err)
				}
				if frame.AgentID == "" {
					continue
				}
				content := frame.Message.Content
				if frame.Type != "user" || frame.Parent != callID || len(content) != 1 ||
					content[0].Type != "text" || content[0].Text != marker {
					t.Fatalf("first delegated frame = %+v, stream = %s", frame, &wire)
				}
				return
			}
			t.Fatalf("no delegated frames: %s", &wire)
		})
	}
}

func TestSDKSlashSkillBatchesMessagesUntilAgentFinishes(t *testing.T) {
	// Text of a background agent reaches the host without the forwarding flag.
	for _, tc := range []struct{ background, forward bool }{{false, true}, {true, true}, {true, false}} {
		background := tc.background
		t.Run(fmt.Sprintf("background=%t,forward=%t", background, tc.forward), func(t *testing.T) {
			t.Setenv("CLAUDE_CODE_DISABLE_BACKGROUND_TASKS", "0")
			synctest.Test(t, func(t *testing.T) {
				const prompt = "Fork this fixture with $ARGUMENTS."
				task := tools.NewTaskTool()
				model := &sharedBudgetTestClient{MockClient: testkit.NewMockClient()}
				model.SetModel("glm-5.3-flash")
				model.EnqueueText("fixture reply").EnqueueText("fixture reply")
				childWaiting, releaseChild := make(chan struct{}), make(chan struct{})
				defer func() {
					if releaseChild != nil {
						close(releaseChild)
					}
				}()
				gate := releaseChild
				model.OnSend = func(ctx context.Context) {
					if client.ObservedAgentID(ctx) != "" {
						close(childWaiting)
						<-gate
					}
				}
				a, exec := newHeadlessPolicyTestApp(t, model.MockClient, task)
				a.client = model
				exec.SetClient(model)
				root := filepath.Join(a.workDir, "skills")
				path := filepath.Join(root, "fixture", "SKILL.md")
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				content := fmt.Sprintf("---\ndescription: Test a forked skill\ncontext: fork\nbackground: %t\n---\n%s", background, prompt)
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
				catalog := skills.NewCatalog([]skills.Root{{Path: root, Source: "claude-global"}})
				skill := tools.NewSkillToolWithCatalogAndWorkDir(catalog, a.workDir)
				if err := a.registry.Register(skill); err != nil {
					t.Fatal(err)
				}
				a.commandHandler = commands.NewHandler()
				a.commandHandler.ConfigureSkillResolver(skill.HasUserSkill)
				a.commandHandler.SealBootPhase()
				runner := agent.NewRunner(a.ctx, model, a.registry, a.workDir)
				a.agentRunner = runner
				types := agent.NewAgentTypeRegistry()
				runner.SetTypeRegistry(types)
				task.SetRunner(&agentRunnerAdapter{runner: runner})
				task.SetAgentTypeProvider(types)

				var wire bytes.Buffer
				done := make(chan error, 1)
				go func() {
					result, err := a.RunHeadlessWithOptions(t.Context(), "/fixture sample", HeadlessOptions{
						SDKProtocol: true, SDKBackgroundTasks: true, StreamState: NewHeadlessStreamState(),
						OutputFormat: HeadlessOutputStreamJSON, Stdout: &wire, Stderr: io.Discard, NoSelfReview: true,
						ForwardSubagentText: tc.forward,
					})
					if err == nil && result.Result != "fixture reply" {
						err = fmt.Errorf("unexpected root result: %+v", result)
					}
					done <- err
				}()
				synctest.Wait()
				select {
				case <-childWaiting:
				default:
					t.Fatalf("slash command did not reach the child model: %s", &wire)
				}
				if strings.Contains(wire.String(), "Fork this fixture with sample.") {
					t.Fatalf("child prompt was streamed before the child finished: %s", &wire)
				}
				select {
				case err := <-done:
					if !background || err != nil {
						t.Fatalf("unexpected root completion with child pending: %v, stream: %s", err, &wire)
					}
				default:
					if background {
						t.Fatalf("background fork blocked root completion: %s", &wire)
					}
				}
				close(releaseChild)
				releaseChild = nil
				synctest.Wait()
				if !background {
					if err := <-done; err != nil {
						t.Fatalf("root turn: %v, stream: %s", err, &wire)
					}
				}
				type frame struct {
					Type  string `json:"type"`
					Agent string `json:"agent_id"`
					ID    string `json:"parent_tool_use_id"`
					Text  struct {
						Content []struct {
							Text string `json:"text"`
						} `json:"content"`
					} `json:"message"`
				}
				var child []frame
				dec := json.NewDecoder(&wire)
				for dec.More() {
					var msg frame
					if err := dec.Decode(&msg); err != nil {
						t.Fatal(err)
					}
					if msg.Agent != "" && (msg.Type == "user" || msg.Type == "assistant") {
						child = append(child, msg)
					}
				}
				if len(child) != 2 || child[0].Type != "user" || child[1].Type != "assistant" ||
					!strings.HasPrefix(child[0].ID, "forked-command-") || child[0].ID != child[1].ID ||
					child[0].Agent != child[1].Agent || len(child[0].Text.Content) != 1 ||
					child[0].Text.Content[0].Text != "Fork this fixture with sample." {
					t.Fatalf("unexpected child messages: %+v", child)
				}
			})
		})
	}
}

func TestSDKSlashSkillBatchKeepsNestedOriginsAndJournalUUIDs(t *testing.T) {
	var wire bytes.Buffer
	var saved []json.RawMessage
	lineage := conversationLineage{sessionID: "session", epoch: 1}
	p := newSDKJSONPresenter(&wire, lineage.sessionID, true, false)
	p.forwardSubagentText = true
	p.lineage = lineage
	p.delegated = &sdkDelegatedTranscript{}
	p.delegated.begin(lineage, func(frames []json.RawMessage) error {
		saved = append(saved, frames...)
		return nil
	})

	root := client.ContextWithMessageObserver(t.Context(), p.Observe)
	skill := client.ContextWithMessageParent(root, "skill", "forked-command-top", "")
	skill, finish := client.BeginMessageBatch(skill)
	nested := client.ContextWithMessageParent(skill, "nested", "nested-agent-tool", "skill")
	client.ObserveSubagentPrompt(skill, "Skill prompt")
	client.ObserveSubagentPrompt(nested, "Nested prompt")
	if wire.Len() != 0 {
		t.Fatalf("batch emitted before completion: %s", &wire)
	}
	finish()
	client.ObserveConversationMessage(nested, genai.NewContentFromText("Late reply", genai.RoleModel), "mock-model", nil)
	finish()
	if err := p.delegated.finish(true); err != nil {
		t.Fatal(err)
	}
	type frame struct {
		UUID   string `json:"uuid"`
		ToolID string `json:"parent_tool_use_id"`
		Parent string `json:"parent_agent_id"`
	}
	var live []frame
	dec := json.NewDecoder(&wire)
	for dec.More() {
		var row frame
		if err := dec.Decode(&row); err != nil {
			t.Fatal(err)
		}
		live = append(live, row)
	}
	wantOrigins := []string{"forked-command-top", "nested-agent-tool", "nested-agent-tool"}
	if len(live) != len(wantOrigins) || len(saved) != len(live) {
		t.Fatalf("live = %+v, journal = %s", live, saved)
	}
	for i, row := range live {
		var entry frame
		if err := json.Unmarshal(saved[i], &entry); err != nil {
			t.Fatal(err)
		}
		if row.ToolID != wantOrigins[i] || entry.UUID == "" || entry.UUID != row.UUID ||
			entry.ToolID != row.ToolID || (i > 0 && entry.Parent != "skill") {
			t.Fatalf("live = %+v, journal = %+v", row, entry)
		}
	}
}

func TestSDKSubagentTextStartsAfterPromotion(t *testing.T) {
	t.Setenv("CLAUDE_CODE_DISABLE_BACKGROUND_TASKS", "0")
	var wire bytes.Buffer
	state := NewHeadlessStreamState()
	p := newSDKJSONPresenter(&wire, "session", false, false)
	p.backgroundAgent = state.background.isBackgroundAgent
	finish := state.background.start("session", agent.BackgroundTask{
		ID: "child", ToolUseID: "launch", Promote: func() bool { return true },
	}, p.emitTask, nil, nil)
	defer finish(&agent.AgentResult{Status: agent.AgentStatusCompleted})
	emit := func(text string) {
		p.Observe(client.MessageEvent{Kind: "content", AgentID: "child", ParentToolUseID: "launch",
			Content: genai.NewContentFromText(text, genai.RoleModel)})
	}
	emit("prior to promotion")
	ctx := ContextWithSDKBackgroundTasks(t.Context(), state)
	response, err := backgroundSDKTasks(ctx, json.RawMessage(`"launch"`))
	if err != nil || response["backgrounded"] != true {
		t.Fatalf("background response = %v, %v", response, err)
	}
	emit("after promotion")
	if strings.Contains(wire.String(), "prior to promotion") || !strings.Contains(wire.String(), "after promotion") {
		t.Fatalf("unexpected wire output: %s", &wire)
	}
}
