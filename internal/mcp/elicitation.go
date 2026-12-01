package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/dlclark/regexp2"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"gokin/internal/security"
)

type ElicitationHandler func(context.Context, string, *ElicitationRequest) (*ElicitationResult, error)
type ElicitationRequest struct {
	Mode                string         `json:"mode,omitempty"`
	Message             string         `json:"message"`
	URL                 string         `json:"url,omitempty"`
	ElicitationID       string         `json:"elicitationId,omitempty"`
	RequestedSchema     map[string]any `json:"requestedSchema,omitempty"`
	ConfirmContinuation bool           `json:"-"`
	BackgroundTaskID    string         `json:"-"` // trusted local UI attribution, never server-supplied
	form                *ElicitationForm
}
type ElicitationResult struct {
	Action  string         `json:"action"`
	Content map[string]any `json:"content,omitempty"`
}

// Preserve an accepted empty form as content:{}, while URL/decline/cancel
// responses omit content entirely.
func (r ElicitationResult) MarshalJSON() ([]byte, error) {
	var content *map[string]any
	if r.Content != nil {
		content = &r.Content
	}
	return json.Marshal(struct {
		Action  string          `json:"action"`
		Content *map[string]any `json:"content,omitempty"`
	}{r.Action, content})
}

type ElicitationField struct {
	Name, Title, Description, Type string
	Required                       bool
	Default                        any
	Choices                        []ElicitationChoice
	schema                         *jsonschema.Schema
}
type ElicitationChoice struct{ Title, Value string }
type ElicitationForm struct {
	Fields []ElicitationField
	schema *jsonschema.Schema
}

type noElicitationResources struct{}

func (noElicitationResources) Load(string) (any, error) {
	return nil, fmt.Errorf("external elicitation schema resources are unavailable")
}

func credentialField(text string) bool {
	name := strings.ToLower(strings.NewReplacer(" ", "", "_", "", "-", "").Replace(text))
	for _, secret := range []string{"password", "passphrase", "apikey", "accesstoken", "refreshtoken", "privatekey", "creditcard", "creditcardnumber", "cvv"} {
		if name == secret {
			return true
		}
	}
	return false
}

func ParseElicitation(params any) (*ElicitationRequest, error) {
	return parseElicitation(params, true)
}

func parseElicitation(params any, legacy bool) (*ElicitationRequest, error) {
	data, err := json.Marshal(params)
	if err != nil || len(data) > 128<<10 {
		return nil, fmt.Errorf("elicitation parameters exceed size limits")
	}
	var request ElicitationRequest
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&request); err != nil || strings.TrimSpace(request.Message) == "" || len(request.Message) > 16<<10 {
		return nil, fmt.Errorf("invalid elicitation request")
	}
	if request.Mode == "" {
		request.Mode = "form"
	}
	switch request.Mode {
	case "url":
		u, err := url.Parse(request.URL)
		if err != nil || len(request.URL) > 8192 || u.Hostname() == "" || u.User != nil || u.Scheme != "https" && u.Scheme != "http" || strings.ContainsAny(request.URL, "\x00\r\n") || legacy && request.ElicitationID == "" || len(request.ElicitationID) > 4096 {
			return nil, fmt.Errorf("invalid elicitation URL or identifier")
		}
		request.ConfirmContinuation = !legacy
		if u.Scheme == "http" && !strings.EqualFold(u.Hostname(), "localhost") && !net.ParseIP(u.Hostname()).IsLoopback() {
			return nil, fmt.Errorf("elicitation URLs require HTTPS except on loopback hosts")
		}
	case "form":
		form, err := compileElicitationForm(request.RequestedSchema)
		if err != nil {
			return nil, err
		}
		request.form = form
	default:
		return nil, fmt.Errorf("unsupported elicitation mode")
	}
	return &request, nil
}

func compilerForElicitation(document map[string]any) (*jsonschema.Schema, error) {
	if !boundedElicitationNumbers(document, 0) {
		return nil, fmt.Errorf("elicitation schema numbers exceed limits")
	}
	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft2020)
	compiler.UseLoader(noElicitationResources{})
	compiler.AssertFormat()
	compiler.UseRegexpEngine(func(pattern string) (jsonschema.Regexp, error) {
		compiled, err := regexp2.Compile(pattern, regexp2.ECMAScript)
		if err != nil {
			return nil, err
		}
		compiled.MatchTimeout = 25 * time.Millisecond
		return elicitationRegexp{compiled}, nil
	})
	const name = "https://gokin.invalid/elicitation-schema"
	if err := compiler.AddResource(name, document); err != nil {
		return nil, fmt.Errorf("invalid elicitation schema")
	}
	schema, err := compiler.Compile(name)
	if err != nil {
		return nil, fmt.Errorf("invalid or unsupported elicitation schema")
	}
	return schema, nil
}

// The schema library expands json.Number with big.Rat. Bound exponent and
// precision before compiling/validating; a short remote literal such as
// 1e999999999 must not trigger an enormous allocation.
func boundedElicitationNumbers(value any, depth int) bool {
	if depth > 64 {
		return false
	}
	switch value := value.(type) {
	case json.Number:
		raw := string(value)
		if len(raw) > 256 {
			return false
		}
		if index := strings.IndexAny(raw, "eE"); index >= 0 {
			exponent, err := strconv.Atoi(raw[index+1:])
			return err == nil && exponent >= -1024 && exponent <= 1024
		}
	case map[string]any:
		for _, child := range value {
			if !boundedElicitationNumbers(child, depth+1) {
				return false
			}
		}
	case []any:
		for _, child := range value {
			if !boundedElicitationNumbers(child, depth+1) {
				return false
			}
		}
	}
	return true
}

type elicitationRegexp struct{ *regexp2.Regexp }

func (r elicitationRegexp) MatchString(value string) bool {
	matched, err := r.Regexp.MatchString(value)
	return err == nil && matched
}

func allowedSchemaKeys(document map[string]any, allowed ...string) bool {
	for key := range document {
		found := false
		for _, candidate := range allowed {
			if key == candidate {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func compileElicitationForm(document map[string]any) (*ElicitationForm, error) {
	if document == nil || document["type"] != "object" || !allowedSchemaKeys(document, "type", "title", "description", "properties", "required", "additionalProperties", "$schema") {
		return nil, fmt.Errorf("elicitation requires a flat object schema")
	}
	properties, ok := document["properties"].(map[string]any)
	if !ok || len(properties) > 64 {
		return nil, fmt.Errorf("elicitation form exceeds field limits")
	}
	required := map[string]bool{}
	if list, ok := document["required"].([]any); ok {
		for _, name := range list {
			if key, ok := name.(string); ok {
				required[key] = true
			}
		}
	}
	for name := range required {
		if _, exists := properties[name]; !exists {
			return nil, fmt.Errorf("required elicitation field is missing from properties")
		}
	}
	form := &ElicitationForm{}
	names := make([]string, 0, len(properties))
	for name := range properties {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		fieldSchema, ok := properties[name].(map[string]any)
		if !ok || len(name) == 0 || len(name) > 256 || !allowedSchemaKeys(fieldSchema, "type", "title", "description", "default", "minLength", "maxLength", "pattern", "format", "minimum", "maximum", "enum", "enumNames", "oneOf", "items", "minItems", "maxItems", "uniqueItems") {
			return nil, fmt.Errorf("unsupported elicitation field schema")
		}
		kind, _ := fieldSchema["type"].(string)
		if kind != "string" && kind != "number" && kind != "integer" && kind != "boolean" && kind != "array" {
			return nil, fmt.Errorf("elicitation fields must be primitive values or enum selections")
		}
		field := ElicitationField{Name: name, Type: kind, Required: required[name], Default: fieldSchema["default"]}
		field.Title, _ = fieldSchema["title"].(string)
		field.Description, _ = fieldSchema["description"].(string)
		if len(field.Title) > 4096 || len(field.Description) > 8192 || credentialField(name) || credentialField(field.Title) {
			return nil, fmt.Errorf("sensitive information requires URL elicitation")
		}
		choicesSchema := fieldSchema
		if kind == "array" {
			var ok bool
			choicesSchema, ok = fieldSchema["items"].(map[string]any)
			if !ok || !allowedSchemaKeys(choicesSchema, "type", "enum", "anyOf") {
				return nil, fmt.Errorf("only enum arrays are supported for elicitation")
			}
		}
		if values, ok := choicesSchema["enum"].([]any); ok {
			for i, value := range values {
				text, ok := value.(string)
				if !ok {
					return nil, fmt.Errorf("elicitation enums must contain strings")
				}
				title := text
				if titles, ok := fieldSchema["enumNames"].([]any); ok && i < len(titles) {
					if label, ok := titles[i].(string); ok {
						title = label
					}
				}
				field.Choices = append(field.Choices, ElicitationChoice{Title: title, Value: text})
			}
		}
		alternatives := choicesSchema["oneOf"]
		if kind == "array" {
			alternatives = choicesSchema["anyOf"]
		}
		if values, ok := alternatives.([]any); ok {
			for _, value := range values {
				item, ok := value.(map[string]any)
				if !ok || !allowedSchemaKeys(item, "const", "title") {
					return nil, fmt.Errorf("invalid elicitation enum")
				}
				text, ok := item["const"].(string)
				if !ok {
					return nil, fmt.Errorf("elicitation enum values must be strings")
				}
				title, _ := item["title"].(string)
				if title == "" {
					title = text
				}
				field.Choices = append(field.Choices, ElicitationChoice{Title: title, Value: text})
			}
		}
		if len(field.Choices) > 256 || kind == "array" && len(field.Choices) == 0 {
			return nil, fmt.Errorf("elicitation enum exceeds limits or is empty")
		}
		for _, choice := range field.Choices {
			if len(choice.Title) > 4096 || len(choice.Value) > 16<<10 {
				return nil, fmt.Errorf("elicitation enum exceeds size limits")
			}
		}
		compiled, err := compilerForElicitation(fieldSchema)
		if err != nil {
			return nil, err
		}
		field.schema = compiled
		if field.Default != nil {
			data, _ := json.Marshal(field.Default)
			if security.ContainsHighConfidenceSecret(string(data)) || compiled.Validate(field.Default) != nil {
				return nil, fmt.Errorf("invalid or sensitive elicitation default")
			}
		}
		form.Fields = append(form.Fields, field)
	}
	compiled, err := compilerForElicitation(document)
	if err != nil {
		return nil, err
	}
	form.schema = compiled
	return form, nil
}

func (r *ElicitationRequest) Form() *ElicitationForm { return r.form }
func (f ElicitationField) Parse(text string) (any, error) {
	if len(text) > 16<<10 || security.ContainsHighConfidenceSecret(text) {
		return nil, fmt.Errorf("do not enter credentials in an MCP form")
	}
	var value any = text
	if f.Type != "string" {
		decoder := json.NewDecoder(strings.NewReader(text))
		decoder.UseNumber()
		if decoder.Decode(&value) != nil {
			return nil, fmt.Errorf("enter a valid %s value", f.Type)
		}
		var extra any
		if decoder.Decode(&extra) != io.EOF {
			return nil, fmt.Errorf("enter a single value")
		}
	}
	if !boundedElicitationNumbers(value, 0) {
		return nil, fmt.Errorf("value exceeds numeric limits")
	}
	if f.schema.Validate(value) != nil {
		return nil, fmt.Errorf("value does not meet the field constraints")
	}
	return value, nil
}
func (f *ElicitationForm) Validate(content map[string]any) error {
	data, err := json.Marshal(content)
	if err != nil || len(data) > 1<<20 {
		return fmt.Errorf("elicitation response exceeds size limits or is invalid")
	}
	var normalized any
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if decoder.Decode(&normalized) != nil || !boundedElicitationNumbers(normalized, 0) || f.schema.Validate(normalized) != nil {
		return fmt.Errorf("form does not meet the requested constraints")
	}
	for key, value := range content {
		known := false
		for _, field := range f.Fields {
			if field.Name == key {
				known = true
			}
		}
		if !known {
			return fmt.Errorf("unexpected elicitation field")
		}
		data, _ := json.Marshal(value)
		if security.ContainsHighConfidenceSecret(string(data)) {
			return fmt.Errorf("credentials must be entered outside the MCP client")
		}
	}
	return nil
}
func (r *ElicitationRequest) ValidateResult(result *ElicitationResult) error {
	if result == nil {
		return fmt.Errorf("missing elicitation response")
	}
	if result.Action == "decline" || result.Action == "cancel" {
		result.Content = nil
		return nil
	}
	if result.Action != "accept" {
		return fmt.Errorf("invalid elicitation action")
	}
	if r.Mode == "url" {
		result.Content = nil
		return nil
	}
	return r.form.Validate(result.Content)
}
