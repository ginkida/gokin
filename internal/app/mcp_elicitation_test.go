package app

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"gokin/internal/chat"
	"gokin/internal/mcp"
	"gokin/internal/ui"
)

func appElicitationForm(t *testing.T) *mcp.ElicitationRequest {
	t.Helper()
	request, err := mcp.ParseElicitation(map[string]any{"message": "Choose display name", "requestedSchema": map[string]any{"type": "object", "properties": map[string]any{"name": map[string]any{"type": "string", "minLength": 1, "default": "Use empty string"}}, "required": []string{"name"}}})
	if err != nil {
		t.Fatal(err)
	}
	return request
}

func TestMCPElicitationUsesCorrelatedUIWithoutAddingModelMessages(t *testing.T) {
	program, model := newCapturingProgram(t)
	app := &App{program: program, session: chat.NewSession()}
	done := make(chan *mcp.ElicitationResult, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	go func() {
		result, _ := app.handleMCPElicitation(ctx, "profile-service", appElicitationForm(t))
		done <- result
	}()
	seen := map[string]bool{}
	for _, answer := range []string{"Continue", "Ada", "Submit"} {
		for {
			var question *ui.QuestionRequestMsg
			model.mu.Lock()
			for _, message := range model.msgs {
				if request, ok := message.(ui.QuestionRequestMsg); ok && !seen[request.ID] {
					copy := request
					question = &copy
					break
				}
			}
			model.mu.Unlock()
			if question != nil {
				seen[question.ID] = true
				app.handleQuestionAnswer(question.ID, answer)
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal("wizard did not reach the UI")
			case <-time.After(time.Millisecond):
			}
		}
	}
	select {
	case result := <-done:
		if result.Action != "accept" || result.Content["name"] != "Ada" || app.session.MessageCount() != 0 {
			t.Fatalf("form content escaped its direct UI flow: %+v", result)
		}
	case <-ctx.Done():
		t.Fatal("wizard did not finish")
	}
}

func TestMCPTaskURLInputContinuesExistingTaskWithLocalAttribution(t *testing.T) {
	id := "mcp_00000000-0000-0000-0000-000000000001"
	request := &mcp.ElicitationRequest{Mode: "url", Message: "Review remote job", URL: "https://example.com/approval", ConfirmContinuation: true, BackgroundTaskID: id}
	answers := []string{"I will open this URL myself", "Continue task"}
	result, err := runMCPElicitation(t.Context(), "remote", request, func(_ context.Context, question string, options []string, _ string) (string, error) {
		if !strings.Contains(question, id) {
			t.Error("background question omitted the task being continued")
		}
		for _, option := range options {
			if option == "Retry original operation" {
				t.Error("task input offered to repeat the original operation")
			}
		}
		if len(answers) == 0 {
			t.Fatal("unexpected extra input prompt")
		}
		answer := answers[0]
		answers = answers[1:]
		return answer, nil
	}, func(string) error { t.Fatal("manual URL flow opened the browser"); return nil })
	if err != nil || result.Action != "accept" || len(answers) != 0 {
		t.Fatalf("task URL flow: %#v %v", result, err)
	}
}

func TestMCPElicitationFormReviewEditAndDecline(t *testing.T) {
	for _, finish := range []string{"Submit", "Decline", ""} {
		t.Run(finish, func(t *testing.T) {
			answers := []string{"Continue", "Keep value: Use empty string", "Edit 1: name", "Ada", finish}
			var questions []string
			result, err := runMCPElicitation(t.Context(), "profile-service", appElicitationForm(t), func(_ context.Context, question string, options []string, defaultValue string) (string, error) {
				questions = append(questions, question)
				if !strings.Contains(question, "profile-service") {
					t.Error("server identity absent from prompt")
				}
				if len(answers) == 0 {
					t.Fatal("wizard did not finish")
				}
				answer := answers[0]
				answers = answers[1:]
				return answer, nil
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(questions[2], `"name": "Use empty string"`) || !strings.Contains(questions[4], `"name": "Ada"`) {
				t.Fatal("review/edit lost the entered value or misinterpreted a default as a UI action")
			}
			if finish == "Submit" {
				if result.Action != "accept" || result.Content["name"] != "Ada" {
					t.Fatalf("result: %+v", result)
				}
			} else if result.Content != nil || finish == "Decline" && result.Action != "decline" || finish == "" && result.Action != "cancel" {
				t.Fatalf("declined/cancelled form leaked data: %+v", result)
			}
		})
	}
}

func TestMCPElicitationStringCanPreserveSpacesAndLiteralOptionLabels(t *testing.T) {
	for _, text := range []string{`"  Ada  "`, `"Use empty string"`, `"Skip field"`, `"1. Option"`} {
		answers := []string{"Continue", text, "Submit"}
		result, err := runMCPElicitation(t.Context(), "profile-service", appElicitationForm(t), func(context.Context, string, []string, string) (string, error) {
			if len(answers) == 0 {
				t.Fatal("literal string input did not finish")
			}
			answer := answers[0]
			answers = answers[1:]
			return answer, nil
		}, nil)
		if err != nil || result.Action != "accept" || result.Content["name"] != strings.Trim(text, `"`) {
			t.Fatalf("literal input changed: %+v, %v", result, err)
		}
	}
}

func TestMCPElicitationURLRequiresConsentBeforeOpening(t *testing.T) {
	const address = "https://example.com:8443/connect?interaction=fixture#step"
	request, err := mcp.ParseElicitation(map[string]any{"mode": "url", "message": "Authorize outside the client", "url": address, "elicitationId": "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	for _, choice := range []string{"Decline", "", "Open in browser", "I will open this URL myself"} {
		t.Run(choice, func(t *testing.T) {
			asked, opened := false, false
			result, err := runMCPElicitation(t.Context(), "external-service", request, func(_ context.Context, question string, options []string, defaultValue string) (string, error) {
				asked = true
				if defaultValue != "Decline" || !strings.Contains(question, address) || !strings.Contains(question, "Target host: example.com:8443") || !strings.Contains(question, "external-service") {
					t.Error("consent prompt omitted origin, full URL, identity or safe default")
				}
				return choice, nil
			}, func(target string) error {
				if !asked || target != address {
					t.Error("browser opened before consent or at another URL")
				}
				opened = true
				return nil
			})
			if err != nil || result.Content != nil || opened != (choice == "Open in browser") {
				t.Fatalf("result=%+v, opened=%v, err=%v", result, opened, err)
			}
			if (choice == "Open in browser" || choice == "I will open this URL myself") && result.Action != "accept" {
				t.Fatal("explicit consent was not accepted")
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	result, err := runMCPElicitation(ctx, "external-service", request, func(context.Context, string, []string, string) (string, error) {
		cancel()
		return "Open in browser", nil
	}, func(string) error { t.Error("browser opened after cancellation"); return nil })
	if err != nil || result.Action != "cancel" {
		t.Fatal("late consent survived cancellation")
	}
	result, err = runMCPElicitation(t.Context(), "external-service", request, func(context.Context, string, []string, string) (string, error) {
		return "Open in browser", nil
	}, func(string) error { return errors.New("unavailable browser") })
	if err != nil || result.Action != "cancel" {
		t.Fatal("failed browser launch was accepted")
	}
}

func TestMCPElicitationHeadlessCancelsWithoutModelMessage(t *testing.T) {
	app, _ := newHeadlessPolicyTestApp(t, nil, &appHeadlessScriptedTool{name: "unused"})
	before := app.session.MessageCount()
	result, err := app.handleMCPElicitation(t.Context(), "profile-service", appElicitationForm(t))
	if err != nil || result.Action != "cancel" || result.Content != nil || app.session.MessageCount() != before {
		t.Fatalf("headless interaction changed session: %+v, %v", result, err)
	}
}

func TestModernURLConsentWaitsForExplicitContinuation(t *testing.T) {
	request := &mcp.ElicitationRequest{Mode: "url", Message: "Authorize", URL: "https://example.com/authorize", ConfirmContinuation: true}
	for _, finalChoice := range []string{"Retry original operation", "Cancel", ""} {
		answers := []string{"Open in browser", finalChoice}
		opened, asked := false, 0
		result, err := runMCPElicitation(t.Context(), "external-service", request, func(_ context.Context, question string, _ []string, defaultValue string) (string, error) {
			asked++
			if asked == 2 && (!opened || !strings.Contains(question, "example.com") || defaultValue != "Cancel") {
				t.Error("continuation prompt did not follow browser consent")
			}
			answer := answers[0]
			answers = answers[1:]
			return answer, nil
		}, func(string) error { opened = true; return nil })
		if err != nil || asked != 2 || result.Content != nil {
			t.Fatalf("modern URL consent: %+v, %v", result, err)
		}
		if finalChoice == "Retry original operation" && result.Action != "accept" || finalChoice != "Retry original operation" && result.Action != "cancel" {
			t.Fatal("browser launch alone resumed the original operation")
		}
	}
}
