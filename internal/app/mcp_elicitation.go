package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"gokin/internal/mcp"
	"gokin/internal/mcpauth"
)

// runMCPElicitation uses only human UI prompts; no values are added to model
// messages, task metadata, journals or command history.
func runMCPElicitation(ctx context.Context, server string, request *mcp.ElicitationRequest, ask func(context.Context, string, []string, string) (string, error), open func(string) error) (*mcp.ElicitationResult, error) {
	prompt := ask
	ask = func(ctx context.Context, question string, options []string, defaultValue string) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		answer, err := prompt(ctx, question, options, defaultValue)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return answer, err
	}
	cancel := func() (*mcp.ElicitationResult, error) { return &mcp.ElicitationResult{Action: "cancel"}, nil }
	decline := func() (*mcp.ElicitationResult, error) { return &mcp.ElicitationResult{Action: "decline"}, nil }
	prefix := fmt.Sprintf("MCP server %q requests input.\n%s", server, request.Message)
	if request.BackgroundTaskID != "" {
		prefix = fmt.Sprintf("MCP task %s on server %q requests input.\n%s", request.BackgroundTaskID, server, request.Message)
	}
	if request.Mode == "url" {
		u, _ := url.Parse(request.URL)
		question := prefix + "\n\nTarget host: " + u.Host + "\nFull URL:\n" + request.URL + "\n\nComplete the interaction in your browser; do not paste credentials here."
		choice, err := ask(ctx, question, []string{"Decline", "Open in browser", "I will open this URL myself"}, "Decline")
		if err != nil || choice == "" {
			return cancel()
		}
		if choice == "Decline" {
			return decline()
		}
		if choice == "Open in browser" {
			if open == nil || open(request.URL) != nil {
				return cancel()
			}
		} else if choice != "I will open this URL myself" {
			return cancel()
		}
		if request.ConfirmContinuation {
			action := "Retry original operation"
			question := fmt.Sprintf("MCP server %q: finish the interaction at %s, then retry the original operation.", server, u.Host)
			if request.BackgroundTaskID != "" {
				action = "Continue task"
				question = fmt.Sprintf("MCP task %s on server %q: finish the interaction at %s, then continue the existing task.", request.BackgroundTaskID, server, u.Host)
			}
			choice, err := ask(ctx, question, []string{"Cancel", action}, "Cancel")
			if err != nil || choice != action {
				return cancel()
			}
		}
		return &mcp.ElicitationResult{Action: "accept"}, nil
	}
	choice, err := ask(ctx, prefix+"\n\nReview the fields before sharing. Enter credentials only through an external URL flow.", []string{"Continue", "Decline"}, "Decline")
	if err != nil || choice == "" {
		return cancel()
	}
	if choice != "Continue" {
		return decline()
	}
	form := request.Form()
	values := map[string]any{}
	editField := func(index int) error {
		field := form.Fields[index]
		label := field.Title
		if label == "" {
			label = field.Name
		}
		question := fmt.Sprintf("MCP %q — %s (%s)\n%s", server, label, field.Type, field.Description)
		if field.Required {
			question += "\nRequired field"
		} else {
			question += "\nOptional field"
		}
		current, present := values[field.Name]
		if !present {
			current = field.Default
		}
		var options []string
		defaultOpt := ""
		if current != nil {
			raw, _ := json.Marshal(current)
			if text, ok := current.(string); ok {
				raw = []byte(text)
			}
			defaultOpt = "Keep value: " + string(raw)
			options = append(options, defaultOpt)
		}
		if field.Type == "boolean" {
			options = append(options, "true", "false")
		}
		for i, option := range field.Choices {
			options = append(options, fmt.Sprintf("%d. %s", i+1, option.Title))
		}
		if !field.Required {
			options = append(options, "Skip field")
		}
		if field.Type == "string" {
			options = append(options, "Use empty string")
		}
		if field.Type == "array" {
			question += "\nSelect one option or enter a JSON list of enum values."
		}
		if field.Type == "string" {
			question += "\nEnter text, or a JSON string to preserve surrounding spaces and literal option labels."
		}
		for {
			answer, err := ask(ctx, question, options, defaultOpt)
			if err != nil || answer == "" {
				return context.Canceled
			}
			if answer == defaultOpt && current != nil {
				values[field.Name] = current
				return nil
			}
			literal := false
			if field.Type == "string" && strings.HasPrefix(answer, `"`) {
				var decoded string
				if json.Unmarshal([]byte(answer), &decoded) != nil {
					question = fmt.Sprintf("MCP %q — %s\nEnter a valid JSON string, or unquoted text.", server, label)
					continue
				}
				answer, literal = decoded, true
			}
			if !literal && answer == "Skip field" && !field.Required {
				delete(values, field.Name)
				return nil
			}
			if !literal && answer == "Use empty string" && field.Type == "string" {
				answer = ""
			}
			for i, option := range field.Choices {
				if !literal && answer == fmt.Sprintf("%d. %s", i+1, option.Title) {
					if field.Type == "array" {
						raw, _ := json.Marshal([]string{option.Value})
						answer = string(raw)
					} else {
						answer = option.Value
					}
					break
				}
			}
			value, err := field.Parse(answer)
			if err != nil {
				question = fmt.Sprintf("MCP %q — %s\n%s", server, label, err.Error())
				continue
			}
			values[field.Name] = value
			return nil
		}
	}
	for i := range form.Fields {
		if err := editField(i); err != nil {
			return cancel()
		}
	}
	for {
		data, _ := json.MarshalIndent(values, "", "  ")
		options := []string{"Submit", "Decline"}
		for i, field := range form.Fields {
			options = append(options, fmt.Sprintf("Edit %d: %s", i+1, field.Name))
		}
		choice, err := ask(ctx, fmt.Sprintf("Review data to share with MCP server %q:\n%s", server, data), options, "Decline")
		if err != nil || choice == "" {
			return cancel()
		}
		if choice == "Decline" {
			return decline()
		}
		if choice == "Submit" {
			if err := form.Validate(values); err == nil {
				return &mcp.ElicitationResult{Action: "accept", Content: values}, nil
			}
		}
		for i, field := range form.Fields {
			if choice == fmt.Sprintf("Edit %d: %s", i+1, field.Name) {
				if err := editField(i); err != nil {
					return cancel()
				}
				break
			}
		}
	}
}

func (a *App) handleMCPElicitation(ctx context.Context, server string, request *mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
	if !a.hasProgram() {
		return &mcp.ElicitationResult{Action: "cancel"}, nil
	}
	lineage := a.captureConversationLineage()
	a.mu.Lock()
	if a.mcpInputGate == nil {
		a.mcpInputGate = make(chan struct{}, 1)
	}
	gate := a.mcpInputGate
	a.mu.Unlock()
	select {
	case gate <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-gate }()
	if lineage.sessionID != "" && !a.conversationLineageMatches(lineage) || ctx.Err() != nil {
		return &mcp.ElicitationResult{Action: "cancel"}, nil
	}
	ask := func(ctx context.Context, question string, options []string, defaultOpt string) (string, error) {
		if lineage.sessionID != "" && !a.conversationLineageMatches(lineage) {
			return "", fmt.Errorf("conversation changed during MCP input")
		}
		return a.promptQuestionWithQueue(ctx, question, options, defaultOpt, true)
	}
	return runMCPElicitation(ctx, server, request, ask, mcpauth.OpenBrowser)
}
