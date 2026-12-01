package tools

import (
	"context"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"

	"gokin/internal/security"

	"google.golang.org/genai"
)

const (
	pathRuleIDsKey           = "gokin_path_rule_ids"
	maxPathRuleBytes         = 8 << 10
	maxResponsePathRuleBytes = 16 << 10
	maxTurnPathRuleBytes     = 48 << 10
)

type pathRuleDeliveryKey struct{}

type PathRuleContext struct {
	ID, Text string
}

type PathRuleLookup func(file string, discoverDirectory bool) []PathRuleContext

type pathRuleDelivery struct {
	lookup              PathRuleLookup
	workspace, original string
	mu                  sync.Mutex
	seen                map[string]bool
	bytes               int
}

var pathRuleRedactor = sync.OnceValue(security.NewSecretRedactor)

func (e *Executor) SetPathRuleLookup(lookup PathRuleLookup) {
	e.updateWorkspace(func(binding *ExecutorWorkspace) { binding.PathRules = lookup })
}

// ContextWithPathRuleDelivery binds deduplication to the actual model history.
// A delegated conversation may inherit discovery while starting its own history.
func ContextWithPathRuleDelivery(ctx context.Context, lookup PathRuleLookup, history []*genai.Content, workspace, original string) context.Context {
	if lookup == nil {
		parent, _ := ctx.Value(pathRuleDeliveryKey{}).(*pathRuleDelivery)
		if parent == nil {
			return ctx
		}
		lookup = parent.lookup
	}
	delivery := &pathRuleDelivery{lookup: lookup, workspace: workspace, original: original, seen: make(map[string]bool)}
	for _, message := range history {
		if message == nil {
			continue
		}
		for _, part := range message.Parts {
			if part == nil || part.FunctionResponse == nil {
				continue
			}
			switch ids := part.FunctionResponse.Response[pathRuleIDsKey].(type) {
			case []string:
				for _, id := range ids {
					delivery.seen[id] = true
				}
			case []any:
				for _, value := range ids {
					if id, ok := value.(string); ok {
						delivery.seen[id] = true
					}
				}
			}
		}
	}
	return context.WithValue(ctx, pathRuleDeliveryKey{}, delivery)
}

func (r ToolResult) pathRuleFile() string {
	if r.PolicyBlock != nil || r.HookStopReason != "" {
		return ""
	}
	return r.accessedFile
}

func AddPathRuleContext(ctx context.Context, response map[string]any, result ToolResult, read bool) {
	addPathRuleContext(ctx, response, result.pathRuleFile(), read)
}

func addPathRuleContext(ctx context.Context, response map[string]any, file string, read bool) {
	delivery, _ := ctx.Value(pathRuleDeliveryKey{}).(*pathRuleDelivery)
	if delivery == nil || file == "" || ctx.Err() != nil {
		return
	}
	if delivery.workspace != "" && delivery.original != "" {
		relative, err := filepath.Rel(delivery.workspace, file)
		if err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			file = filepath.Join(delivery.original, relative)
		}
	}
	success, _ := response["success"].(bool)
	matches := delivery.lookup(file, read && success)
	if len(matches) == 0 {
		return
	}
	delivery.mu.Lock()
	defer delivery.mu.Unlock()
	var ids []string
	var instructions strings.Builder
	for _, rule := range matches {
		if delivery.seen[rule.ID] {
			continue
		}
		text := pathRuleRedactor().Redact(rule.Text)
		if len(text) > maxPathRuleBytes {
			end := maxPathRuleBytes
			for !utf8.RuneStart(text[end]) {
				end--
			}
			text = text[:end] + "\n[Rule truncated]"
		}
		size := len(text) + 2
		if instructions.Len()+size > maxResponsePathRuleBytes || delivery.bytes+size > maxTurnPathRuleBytes {
			continue
		}
		instructions.WriteString(text)
		instructions.WriteString("\n\n")
		delivery.seen[rule.ID] = true
		delivery.bytes += size
		ids = append(ids, rule.ID)
	}
	if len(ids) > 0 {
		contextText := "[Path-scoped project instructions]\n" + instructions.String()
		if failure, _ := response["error"].(string); failure != "" {
			response["error"] = failure + "\n\n" + contextText
		} else {
			content, _ := response["content"].(string)
			response["content"] = contextText + content
		}
		response[pathRuleIDsKey] = ids
	}
}

// Recognize one literal operand. Expansions, pipes, redirects and command
// lists are outside this observer's grammar. This grants no shell permission.
var singleBashReadPattern = regexp.MustCompile(
	`^[ \t]*(?:(?:/usr)?/bin/)?(?:cat[ \t]+|(?:head|tail)[ \t]+(?:-(?:n[ \t]+)?[0-9]+[ \t]+)?)(--[ \t]+)?(?:'([^'\r\n]+)'|"([^"\\$\x60\r\n]+)"|([a-zA-Z0-9_./-]+))[ \t]*$`,
)

func singleBashReadFile(command string) string {
	fields := singleBashReadPattern.FindStringSubmatch(command)
	if len(fields) == 0 {
		return ""
	}
	for _, path := range fields[2:] {
		if path != "" && path != "-" && (!strings.HasPrefix(path, "-") || fields[1] != "") {
			return path
		}
	}
	return ""
}
