package client

import (
	"encoding/json"
	"fmt"
	"unicode/utf8"

	"google.golang.org/genai"
)

// ContextFootprint estimates the context prepared by the active transport.
// It carries only counts and tool names, never prompts or schema bodies.
type ContextFootprint struct {
	Provider     string
	Model        string
	Instructions int
	Messages     int
	Tools        []ContextToolFootprint
}

type ContextToolFootprint struct {
	Name   string
	Tokens int
}

func EstimateContextFootprint(c Client, history []*genai.Content) (ContextFootprint, error) {
	switch c := RequestSettingsBase(c).(type) {
	case *AnthropicClient:
		return c.contextFootprint(history), nil
	case *OllamaClient:
		return c.contextFootprint(history), nil
	case *FallbackClient:
		return EstimateContextFootprint(c.clients[c.getCurrent()], history)
	default:
		return ContextFootprint{}, fmt.Errorf("context accounting unavailable for this client")
	}
}

func (c *AnthropicClient) contextFootprint(history []*genai.Content) ContextFootprint {
	c.mu.RLock()
	model, instructions, snapshot, tools := c.config.Model, c.systemInstruction, c.turnContext, c.tools
	c.mu.RUnlock()
	historyCount, _ := c.estimateTokens(history, model, "", snapshot, nil)
	report := ContextFootprint{
		Provider: c.GetProvider(), Model: model, Messages: int(historyCount.TotalTokens),
		Instructions: int(float64(utf8.RuneCountInString(instructions)) / anthropicCharsPerToken(model)),
	}
	for _, tool := range c.convertToolsToAnthropicFrom(tools) {
		name, _ := tool["name"].(string)
		value, err := json.Marshal(tool)
		if err == nil {
			report.Tools = append(report.Tools, ContextToolFootprint{
				Name: name, Tokens: int(float64(utf8.RuneCount(value)) / anthropicCharsPerToken(model)),
			})
		}
	}
	return report
}

func (c *OllamaClient) contextFootprint(history []*genai.Content) ContextFootprint {
	c.mu.RLock()
	model, tools := c.config.Model, c.tools
	c.mu.RUnlock()
	report := ContextFootprint{Provider: c.GetProvider(), Model: model}
	messages := c.convertHistoryToMessages(history, "")
	if c.NeedsToolCallFallback() {
		messages = c.convertHistoryForFallback(history, nil)
	} else {
		for _, tool := range c.convertToolsToOllamaFrom(tools) {
			encoded, err := json.Marshal(tool)
			if err == nil {
				report.Tools = append(report.Tools, ContextToolFootprint{
					Name: tool.Function.Name, Tokens: utf8.RuneCount(encoded) / 4,
				})
			}
		}
	}
	for _, message := range messages {
		if message.Role == "system" {
			report.Instructions += 4 + utf8.RuneCountInString(message.Content)/4
			continue
		}
		report.Messages += 4 + utf8.RuneCountInString(message.Content)/4
		for _, call := range message.ToolCalls {
			if value, err := json.Marshal(call); err == nil {
				report.Messages += utf8.RuneCount(value) / 4
			}
		}
	}
	return report
}
