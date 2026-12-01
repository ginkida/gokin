package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"gokin/internal/claudesources"
)

type sdkInitializeFields struct {
	settings        bool
	disallowedTools bool
}

func parseSDKInitializeFields(arg string) (sdkInitializeFields, error) {
	var fields sdkInitializeFields
	for _, name := range strings.Split(arg, ",") {
		switch strings.TrimSpace(name) {
		case "settings":
			fields.settings = true
		case "disallowedTools":
			fields.disallowedTools = true
		default:
			return sdkInitializeFields{}, fmt.Errorf("invalid --initialize-fields entry %q", name)
		}
	}
	return fields, nil
}

type sdkInitializeBootstrap struct {
	records         *headlessInputRecords
	first           headlessInputFrame
	requestID       string
	fields          sdkInitializeFields
	settings        claudesources.FlagSettings
	disallowedTools []string
}

func readSDKInitializeBootstrap(reader io.Reader, fields sdkInitializeFields) (*sdkInitializeBootstrap, error) {
	boot := &sdkInitializeBootstrap{records: newHeadlessInputRecords(reader), fields: fields}
	frame, ok := boot.records.next()
	if !ok {
		return boot, fmt.Errorf("stdin ended before the required initialize request")
	}
	if frame.err != nil {
		return boot, frame.err
	}
	boot.first = frame
	var envelope headlessControlEnvelope
	if err := json.Unmarshal(frame.data, &envelope); err != nil ||
		envelope.Type != "control_request" || !validHeadlessRequestID(envelope.ID) {
		return boot, fmt.Errorf("first SDK input record must be initialize with a bounded request_id")
	}
	var request struct {
		Subtype         string          `json:"subtype"`
		Settings        json.RawMessage `json:"settings"`
		DisallowedTools json.RawMessage `json:"disallowedTools"`
	}
	if err := json.Unmarshal(envelope.Request, &request); err != nil || request.Subtype != "initialize" {
		return boot, fmt.Errorf("first SDK input record must be initialize")
	}
	boot.requestID = envelope.ID
	if fields.settings {
		settings, err := claudesources.ParseFlagSettings(request.Settings, false)
		if err != nil {
			return boot, fmt.Errorf("initialize settings: %w", err)
		}
		boot.settings = settings
	}
	if fields.disallowedTools {
		data := bytes.TrimSpace(request.DisallowedTools)
		if len(data) == 0 || data[0] != '[' || json.Unmarshal(data, &boot.disallowedTools) != nil {
			return boot, fmt.Errorf("initialize disallowedTools must be an array of tool rules")
		}
		for _, rule := range boot.disallowedTools {
			if strings.TrimSpace(rule) == "" {
				return boot, fmt.Errorf("initialize disallowedTools contains an empty or null tool rule")
			}
		}
	}
	return boot, nil
}

func (f sdkInitializeFields) acknowledge(payload map[string]any, err error) map[string]any {
	if err != nil {
		return payload
	}
	if payload == nil {
		payload = make(map[string]any)
	}
	if f.settings {
		payload["settings_applied"] = true
	}
	if f.disallowedTools {
		payload["disallowed_tools_applied"] = true
	}
	return payload
}
