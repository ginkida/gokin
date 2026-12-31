package context

import (
	"slices"
	"sort"
	"strings"

	"gokin/internal/skills"

	"google.golang.org/genai"
)

const regroundingPrefix = "[Context was truncated to fit the model's limit — re-grounding so you keep the thread.]" +
	"\n\nOriginal task: "

func isRegroundingNote(msg *genai.Content) bool {
	return msg != nil && msg.Role == genai.RoleUser && len(msg.Parts) == 1 && msg.Parts[0] != nil &&
		strings.HasPrefix(msg.Parts[0].Text, regroundingPrefix)
}

// A tool result, a previous summary and a retry prompt can all have the
// user role. Don't promote any of them into the user's current instruction.
func instructionText(msg *genai.Content) string {
	if msg == nil || msg.Role != genai.RoleUser {
		return ""
	}
	var text string
	for _, part := range msg.Parts {
		if part == nil || part.Thought {
			continue
		}
		if part.FunctionResponse != nil || part.FunctionCall != nil {
			return ""
		}
		if text == "" {
			text = strings.TrimSpace(part.Text)
		}
	}
	if strings.HasPrefix(text, regroundingPrefix) || strings.HasPrefix(text, "[Previous conversation summary]") ||
		strings.HasPrefix(text, "[Long-term conversation summary]") || strings.HasPrefix(text, "[System note:") ||
		strings.HasPrefix(text, "Final completion review before finishing this task.\n") ||
		strings.HasPrefix(text, "The hard done-gate failed.") || skills.IsSyntheticCarryText(text) {
		return ""
	}
	return text
}

func latestInstruction(history []*genai.Content) *genai.Content {
	for i := len(history) - 1; i >= 0; i-- {
		if instructionText(history[i]) != "" {
			return history[i]
		}
	}
	return nil
}

func hasToolReply(msg *genai.Content) bool {
	if msg == nil {
		return false
	}
	for _, part := range msg.Parts {
		if part != nil && part.FunctionResponse != nil {
			return true
		}
	}
	return false
}

// emergencyWindow reserves space for one reminder, the most recent turns
// and older evidence. Never put a reminder between a tool call and its reply.
func (m *ContextManager) emergencyWindow(history []*genai.Content, target int) ([]*genai.Content, int) {
	messages := slices.DeleteFunc(slices.Clone(history), isRegroundingNote)
	latest := latestInstruction(messages)
	// A short correction should outrank routine output at either end of
	// the history. A large pasted file still competes for space normally.
	reserved := EstimateContentsTokens([]*genai.Content{latest})
	if reserved > target/2 {
		reserved = 0
	}
	head := min(2, len(messages))
	if len(history) > 0 && isRegroundingNote(history[0]) {
		head = 0 // keep the original task before any later user messages
	}
	for head > 0 {
		cost := EstimateContentsTokens(messages[:head])
		if !slices.Contains(messages[:head], latest) {
			cost += reserved
		}
		if cost <= target && (head == len(messages) || !hasToolReply(messages[head])) {
			break
		}
		head--
	}
	preserved, tail := messages[:head], messages[head:]
	if slices.Contains(preserved, latest) {
		reserved = 0
	}
	budget := target - EstimateContentsTokens(preserved)
	note := m.buildRegroundingNote(history)
	if note != nil {
		cost := EstimateContentsTokens([]*genai.Content{note})
		if cost <= budget-reserved {
			budget -= cost
		} else {
			note = nil
		}
	}

	// Give the recent tail three quarters of the remaining budget. Any
	// unused space goes to the latest instruction and scored older exchanges.
	cutoff, used := len(tail), 0
	for cutoff > 0 {
		start := cutoff - 1
		for start > 0 && hasToolReply(tail[start]) {
			start--
		}
		if tail[start] == latest {
			reserved = 0
		}
		cost := EstimateContentsTokens(tail[start:cutoff])
		if used+cost > budget-max(budget/4, reserved) {
			break
		}
		used += cost
		cutoff = start
	}
	rescued := m.selectImportantWithinBudget(tail[:cutoff], budget-used, latest)

	window := slices.Clone(preserved)
	if note != nil {
		window = append(window, note)
	}
	carryAt := len(window)
	window = append(window, rescued...)
	window = append(window, tail[cutoff:]...)
	return pruneOrphanedToolParts(window), carryAt
}

// Rank a call and its replies as one exchange. Picking just the high-scoring
// half wastes budget when the orphan is pruned before submission.
func (m *ContextManager) selectImportantWithinBudget(
	msgs []*genai.Content, budget int, latest *genai.Content,
) []*genai.Content {
	if budget <= 0 || len(msgs) == 0 || m.messageScorer == nil {
		return nil
	}
	type exchange struct {
		start, end int
		score      float64
		pinned     bool
	}
	items := make([]exchange, 0, len(msgs))
	for i, msg := range msgs {
		if msg == nil {
			continue
		}
		if len(items) == 0 || !hasToolReply(msg) {
			items = append(items, exchange{start: i})
		}
		item := &items[len(items)-1]
		item.end = i + 1
		item.pinned = item.pinned || msg == latest
		s := m.messageScorer.ScoreMessage(msg)
		item.score = max(item.score, float64(s.Priority)+s.Score)
	}
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.pinned != b.pinned {
			return a.pinned
		}
		if a.score != b.score {
			return a.score > b.score
		}
		return a.start > b.start
	})
	keep := make([]bool, len(msgs))
	for _, item := range items {
		cost := EstimateContentsTokens(msgs[item.start:item.end])
		if cost <= budget {
			budget -= cost
			for i := item.start; i < item.end; i++ {
				keep[i] = true
			}
		}
	}
	var out []*genai.Content
	for i, msg := range msgs {
		if msg != nil && keep[i] {
			out = append(out, msg)
		}
	}
	return out
}
