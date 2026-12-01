package tools

import (
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/genai"
)

func TestPathRuleDeliveryUsesConversationHistoryAndIsolatedBase(t *testing.T) {
	original := t.TempDir()
	isolated := t.TempDir()
	ruleFile := filepath.Join(original, "doc.md")
	lookup := func(path string, _ bool) []PathRuleContext {
		if path == ruleFile {
			return []PathRuleContext{{ID: "rule-id", Text: "RULE_TEXT"}}
		}
		return nil
	}
	result := NewSuccessResult("read contents")
	result.accessedFile = ruleFile
	first := result.ToMap()
	ctx := ContextWithPathRuleDelivery(t.Context(), lookup, nil, "", "")
	AddPathRuleContext(ctx, first, result, true)
	if !strings.Contains(first["content"].(string), "RULE_TEXT") {
		t.Fatal("first read did not deliver the rule")
	}
	history := []*genai.Content{{Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{Response: first}}}}}
	resumed := ContextWithPathRuleDelivery(t.Context(), lookup, history, "", "")
	next := result.ToMap()
	AddPathRuleContext(resumed, next, result, true)
	if next["content"] != "read contents" {
		t.Fatalf("rule duplicated in resumed history: %v", next)
	}
	child := ContextWithPathRuleDelivery(ctx, nil, nil, isolated, original)
	result.accessedFile = filepath.Join(isolated, "doc.md")
	childReply := result.ToMap()
	AddPathRuleContext(child, childReply, result, true)
	if !strings.Contains(childReply["content"].(string), "RULE_TEXT") {
		t.Fatal("isolated child failed to attach the rule from its base workspace")
	}
}

func TestSingleBashReadFile(t *testing.T) {
	for command, want := range map[string]string{
		`head -n 1 'src/shell file.txt'`: "src/shell file.txt",
		`cat -- "src/file.txt"`:          "src/file.txt",
		`tail -10 src/file.txt`:          "src/file.txt",
		`cat src/a.txt src/b.txt`:        "",
		`cat src/*.txt`:                  "",
		`cat "$FILE"`:                    "",
		`cat src/a.txt | head`:           "",
		`cat src/a.txt > output.txt`:     "",
	} {
		if got := singleBashReadFile(command); got != want {
			t.Errorf("%q: got %q, want %q", command, got, want)
		}
	}
}
