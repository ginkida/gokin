package main

import (
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"gokin/internal/agent"
	"gokin/internal/hooks"
	"gokin/internal/securefs"
)

func resolveClaudeSessionAgents(source string, supplied, nonInteractive bool) (agent.ClaudeSessionAgents, error) {
	if !supplied {
		return agent.ClaudeSessionAgents{}, nil
	}
	if err := agent.CheckClaudeAgentSideloads(hooks.ClaudeManagedSettingsDir()); err != nil {
		return agent.ClaudeSessionAgents{}, fmt.Errorf("--agents: %w", err)
	}
	source = strings.TrimSpace(source)
	if source == "" {
		return agent.ClaudeSessionAgents{}, fmt.Errorf("--agents requires a JSON object")
	}
	data := []byte(source)
	if !strings.HasPrefix(source, "{") && !strings.HasPrefix(source, "[") {
		if !nonInteractive {
			return agent.ClaudeSessionAgents{}, fmt.Errorf("--agents requires inline JSON in interactive mode")
		}
		var err error
		data, err = readClaudeSessionAgentFile(source)
		if err != nil {
			return agent.ClaudeSessionAgents{}, fmt.Errorf("--agents: %w", err)
		}
	}
	result, err := agent.DecodeClaudeSessionAgents(data)
	if err != nil {
		return agent.ClaudeSessionAgents{}, fmt.Errorf("--agents: %w", err)
	}
	return result, nil
}

func readClaudeSessionAgentFile(path string) ([]byte, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	file, err := securefs.OpenRootRegularRead(filepath.Dir(path), filepath.Base(path))
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, agent.MaxClaudeSessionAgentsBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > agent.MaxClaudeSessionAgentsBytes {
		return nil, fmt.Errorf("agent definitions exceed %d bytes", agent.MaxClaudeSessionAgentsBytes)
	}
	if strings.TrimSpace(string(data)) == "" {
		return nil, fmt.Errorf("agent definitions file is empty")
	}
	return data, nil
}
