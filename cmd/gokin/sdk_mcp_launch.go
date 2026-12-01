package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"gokin/internal/pluginpolicy"
)

type sdkMCPLaunchOptions struct {
	awaitInitialize bool
	servers         map[string]json.RawMessage
	bootstrap       *sdkInitializeBootstrap
}

func sdkMCPLaunchConfig(sources []string) (map[string]json.RawMessage, error) {
	result := map[string]json.RawMessage{}
	total := 0
	for index, source := range sources {
		var data []byte
		if strings.HasPrefix(strings.TrimSpace(source), "{") {
			data = []byte(source)
		} else {
			info, err := os.Stat(source)
			if err != nil || !info.Mode().IsRegular() {
				return nil, fmt.Errorf("--mcp-config source %d must be a regular file", index+1)
			}
			file, err := os.Open(source)
			if err != nil {
				return nil, fmt.Errorf("cannot open --mcp-config source %d", index+1)
			}
			info, err = file.Stat()
			if err != nil || !info.Mode().IsRegular() {
				file.Close()
				return nil, fmt.Errorf("--mcp-config source %d must be a regular file", index+1)
			}
			data, err = io.ReadAll(io.LimitReader(file, maxHeadlessStdinBytes+1))
			file.Close()
			if err != nil {
				return nil, fmt.Errorf("cannot read --mcp-config source %d", index+1)
			}
		}
		total += len(data)
		if total > maxHeadlessStdinBytes {
			return nil, fmt.Errorf("--mcp-config exceeds 16 MiB")
		}
		var document struct {
			Servers map[string]json.RawMessage `json:"mcpServers"`
		}
		if pluginpolicy.ValidateJSON(data) != nil || json.Unmarshal(data, &document) != nil || document.Servers == nil {
			return nil, fmt.Errorf("--mcp-config source %d requires a valid mcpServers object", index+1)
		}
		for name, raw := range document.Servers {
			result[name] = raw
		}
		if len(result) > 128 {
			return nil, fmt.Errorf("--mcp-config exceeds 128 servers")
		}
	}
	return result, nil
}
