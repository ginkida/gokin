package mcp

import (
	"encoding/json"
	"strings"
	"testing"
)

func formRequest(t *testing.T, schema string) *ElicitationRequest {
	t.Helper()
	var document any
	if err := json.Unmarshal([]byte(schema), &document); err != nil {
		t.Fatal(err)
	}
	request, err := ParseElicitation(map[string]any{"message": "Choose profile settings", "requestedSchema": document})
	if err != nil {
		t.Fatal(err)
	}
	return request
}

func TestElicitationFormPrimitiveAndEnumValidation(t *testing.T) {
	request := formRequest(t, `{"type":"object","properties":{
		"email":{"type":"string","format":"email"},
		"count":{"type":"integer","minimum":1,"maximum":9,"default":2},
		"fraction":{"type":"number","minimum":0.1},
		"enabled":{"type":"boolean","default":false},
		"plan":{"type":"string","oneOf":[{"const":"a","title":"Plan A"},{"const":"b","title":"Plan B"}]},
		"tags":{"type":"array","minItems":1,"maxItems":2,"items":{"anyOf":[{"const":"x","title":"X"},{"const":"y","title":"Y"}]}},
		"code":{"type":"string","pattern":"^(?=.{3}$)[a-z]+$"}
	},"required":["email","count","enabled","plan","tags","code"]}`)
	valid := map[string]string{"email": "a@example.com", "count": "3", "fraction": "1.2", "enabled": "false", "plan": "a", "tags": `["x","y"]`, "code": "abc"}
	invalid := map[string]string{"email": "invalid-email", "count": "1.5", "fraction": "0.01", "enabled": "0", "plan": "c", "tags": `["unknown"]`, "code": "abcd"}
	content := map[string]any{}
	for _, field := range request.Form().Fields {
		value, err := field.Parse(valid[field.Name])
		if err != nil {
			t.Fatalf("%s: %v", field.Name, err)
		}
		content[field.Name] = value
		if _, err := field.Parse(invalid[field.Name]); err == nil {
			t.Errorf("%s accepted an invalid value", field.Name)
		}
	}
	if err := request.ValidateResult(&ElicitationResult{Action: "accept", Content: content}); err != nil {
		t.Fatal(err)
	}
	delete(content, "email")
	if request.Form().Validate(content) == nil {
		t.Fatal("missing required value was accepted")
	}
	for _, action := range []string{"cancel", "decline"} {
		result := &ElicitationResult{Action: action, Content: content}
		if request.ValidateResult(result) != nil || result.Content != nil {
			t.Fatalf("%s retained form content", action)
		}
	}
}

func TestElicitationRejectsUnsafeOrUnsupportedSchema(t *testing.T) {
	for _, schema := range []string{
		`{"type":"object","properties":{"password":{"type":"string"}}}`,
		`{"type":"object","properties":{"value":{"type":"string","title":"API Key"}}}`,
		`{"type":"object","properties":{"object":{"type":"object"}}}`,
		`{"type":"object","properties":{"v":{"type":"string","$ref":"http://localhost/private"}}}`,
		`{"type":"object","properties":{"v":{"type":"array","items":{"type":"string"}}}}`,
		`{"type":"object","properties":{},"required":["missing"]}`,
		`{"type":"object","properties":{"v":{"type":"integer","minimum":2,"default":1}}}`,
		`{"type":"object","properties":{"v":{"type":"string","format":"email","default":"bad"}}}`,
		`{"type":"object","properties":{"v":{"type":"number","minimum":1e999999999}}}`,
		`{"type":"object","properties":{"v":{"type":"integer","default":1e-999999999}}}`,
	} {
		var document any
		decoder := json.NewDecoder(strings.NewReader(schema))
		decoder.UseNumber()
		if err := decoder.Decode(&document); err != nil {
			t.Fatal(err)
		}
		if _, err := ParseElicitation(map[string]any{"message": "Input", "requestedSchema": document}); err == nil {
			t.Errorf("accepted schema %s", schema)
		}
	}
	request := formRequest(t, `{"type":"object","properties":{"count":{"type":"integer"}}}`)
	for _, text := range []string{"1 2", "1 trailing", "1 null", "1e999999999", "1e-999999999", strings.Repeat("1", 17<<10)} {
		if _, err := request.Form().Fields[0].Parse(text); err == nil {
			t.Errorf("accepted malformed numeric input")
		}
	}
	if request.Form().Validate(map[string]any{"surprise": "value"}) == nil {
		t.Fatal("accepted an unrequested field")
	}
}

func TestElicitationURLValidationAndDataSeparation(t *testing.T) {
	for _, address := range []string{"https://example.com/connect?state=fixture", "http://localhost:1234/", "http://[::1]:1234/"} {
		request, err := ParseElicitation(map[string]any{"message": "Authorize", "mode": "url", "url": address, "elicitationId": "fixture-id"})
		if err != nil {
			t.Fatal(err)
		}
		result := &ElicitationResult{Action: "accept", Content: map[string]any{"credential": "never send"}}
		if request.ValidateResult(result) != nil || result.Content != nil {
			t.Fatal("URL acceptance carried form data")
		}
	}
	for _, address := range []string{"javascript:alert(1)", "file:///etc/passwd", "http://example.com/", "https://user:password@example.com/", "https://example.com/\nmalicious"} {
		if _, err := ParseElicitation(map[string]any{"message": "Authorize", "mode": "url", "url": address, "elicitationId": "fixture-id"}); err == nil {
			t.Errorf("accepted unsafe URL %q", address)
		}
	}
}

func TestEmptyAcceptedFormStillCarriesContentObject(t *testing.T) {
	request := formRequest(t, `{"type":"object","properties":{}}`)
	result := &ElicitationResult{Action: "accept", Content: map[string]any{}}
	if err := request.ValidateResult(result); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(result)
	if err != nil || string(data) != `{"action":"accept","content":{}}` {
		t.Fatalf("empty form changed on the wire: %s, %v", data, err)
	}
}
