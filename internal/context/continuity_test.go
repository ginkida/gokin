package context

import (
	"slices"
	"strings"
	"testing"

	"gokin/internal/chat"

	"google.golang.org/genai"
)

func TestSummaryPlanPreservesInputAndDoesNotSplitToolExchange(t *testing.T) {
	call := &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{
		FunctionCall: &genai.FunctionCall{ID: "c", Name: "edit"},
	}}}
	result := &genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{
		FunctionResponse: &genai.FunctionResponse{ID: "c", Name: "edit"},
	}}}
	original := []*genai.Content{
		genai.NewContentFromText("start", genai.RoleUser),
		genai.NewContentFromText("routine", genai.RoleModel),
		call, result,
		genai.NewContentFromText("recent", genai.RoleUser),
	}
	strategy := SummaryStrategy{MinMessagesForSummary: 1, InitialMessageCount: 1, RecentMessageCount: 1,
		UseImportanceScoring: true, KeepToolCalls: true, MaxHistorySize: 100}
	history := slices.Clone(original)
	CreateSummaryPlan(history, strategy, NewMessageScorer())
	if !slices.Equal(history, original) {
		t.Error("scoring overwrote the caller's source messages")
	}
	for _, limits := range [][2]int{{2, 2}, {100, 3}, {-1, 1}, {1, -3}} {
		strategy.InitialMessageCount, strategy.RecentMessageCount = limits[0], limits[1]
		plan := CreateSummaryPlan(original, strategy, nil)
		if !slices.Equal(slices.Concat(plan.KeepStart, plan.ToSummarize, plan.KeepEnd), original) {
			t.Fatalf("limits %v changed message order", limits)
		}
		for _, group := range [][]*genai.Content{plan.KeepStart, plan.ToSummarize, plan.KeepEnd} {
			if slices.Contains(group, call) != slices.Contains(group, result) {
				t.Errorf("limits %v left a split tool exchange", limits)
			}
		}
	}
}

func TestEmergencyTruncatePreservesLatestInstructionWithoutStackingNotes(t *testing.T) {
	const maxInput = 1200
	m := &ContextManager{
		session:       chat.NewSession(),
		tokenCounter:  &TokenCounter{limits: TokenLimits{MaxInputTokens: maxInput}},
		messageScorer: NewMessageScorer(),
	}
	goal := genai.NewContentFromText("Add a shipping calculation.", genai.RoleUser)
	correction := genai.NewContentFromText(
		"Исправь только границу. Не меняй цены. Оставь прежний API. Проверь переход ровно на 100.", genai.RoleUser)
	history := []*genai.Content{goal, genai.NewContentFromText("Checking.", genai.RoleModel), correction}
	// A synthetic user turn after the correction must not outrank it.
	history = append(history, genai.NewContentFromText(
		"[Previous conversation summary]\nOld task.\n[End of summary]", genai.RoleUser))
	for range 2 {
		for range 55 {
			history = append(history, genai.NewContentFromText(
				"error: old build failed, code generation failed. "+strings.Repeat("small logs ", 4), genai.RoleModel))
		}
		m.session.SetHistory(history)
		if m.EmergencyTruncate() <= 0 {
			t.Fatal("no messages removed")
		}
		history = m.session.GetHistory()
		notes, corrections := 0, 0
		for _, message := range history {
			if message == correction {
				corrections++
			}
			for _, part := range message.Parts {
				notes += strings.Count(part.Text, "[Context was truncated")
			}
		}
		if corrections != 1 || notes != 1 {
			t.Errorf("corrections=%d, re-grounding notes=%d", corrections, notes)
		}
		if got := EstimateContentsTokens(history); got > maxInput*7/10 {
			t.Errorf("used %d tokens beyond budget", got)
		}
	}
}

func TestEmergencyTruncateRetainsOriginalGoalAfterReplacingOversizedInput(t *testing.T) {
	m := &ContextManager{session: chat.NewSession(), messageScorer: NewMessageScorer(),
		tokenCounter: &TokenCounter{limits: TokenLimits{MaxInputTokens: 1500}}}
	question := genai.NewContentFromText("Fix the parser. "+strings.Repeat("input sample ", 800), genai.RoleUser)
	update := genai.NewContentFromText("Only touch parse.go.", genai.RoleUser)
	history := []*genai.Content{
		question, genai.NewContentFromText("Reading.", genai.RoleModel), update,
		genai.NewContentFromText("Checking.", genai.RoleModel), genai.NewContentFromText("Ready.", genai.RoleModel),
	}
	for range 2 {
		m.session.SetHistory(history)
		recovery, err := m.RecoverFromContextLimit(t.Context())
		if err != nil || !recovery.Changed {
			t.Fatalf("smaller context must permit retry, got %+v, %v", recovery, err)
		}
		history = m.session.GetHistory()
		if len(history) == 0 || !isRegroundingNote(history[0]) ||
			!strings.Contains(history[0].Parts[0].Text, "Fix the parser.") ||
			!slices.Contains(history, update) || slices.Contains(history, question) {
			t.Fatal("lost original goal or latest correction")
		}
		history = append(history, genai.NewContentFromText(strings.Repeat("build output ", 800), genai.RoleModel))
	}
}

func TestEmergencyTruncateBudgetsForUserSteeringBeforeFiller(t *testing.T) {
	m := &ContextManager{messageScorer: NewMessageScorer()}
	goal := genai.NewContentFromText("Fix the parser.", genai.RoleUser)
	steering := genai.NewContentFromText("Only these files: "+strings.Repeat("foo.go ", 100), genai.RoleUser)
	history := []*genai.Content{
		goal, genai.NewContentFromText(strings.Repeat("early output ", 130), genai.RoleModel), steering,
	}
	for range 40 {
		history = append(history, genai.NewContentFromText("more routine output for the user", genai.RoleModel))
	}
	window, _ := m.emergencyWindow(history, 550)
	if !slices.Contains(window, goal) || !slices.Contains(window, steering) || EstimateContentsTokens(window) > 550 {
		t.Fatal("routine output displaced the latest user instruction")
	}
}

func TestEmergencyTruncateKeepsFirstExchangeAdjacent(t *testing.T) {
	m := &ContextManager{session: chat.NewSession(), messageScorer: NewMessageScorer(),
		tokenCounter: &TokenCounter{limits: TokenLimits{MaxInputTokens: 2000}}}
	call := &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{
		FunctionCall: &genai.FunctionCall{ID: "edit-1", Name: "edit"},
	}}}
	result := &genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{
		FunctionResponse: &genai.FunctionResponse{ID: "edit-1", Name: "edit", Response: map[string]any{"success": true}},
	}}}
	m.session.SetHistory([]*genai.Content{
		genai.NewContentFromText("Fix it.", genai.RoleUser), call, result,
		genai.NewContentFromText(strings.Repeat("lots of output ", 1600), genai.RoleModel),
		genai.NewContentFromText("Next step.", genai.RoleUser),
		genai.NewContentFromText("Checking.", genai.RoleModel),
	})
	recovery, err := m.RecoverByTruncation(t.Context())
	if err != nil || !recovery.Changed {
		t.Fatalf("no truncation: %+v, %v", recovery, err)
	}
	history := m.session.GetHistory()
	if i := slices.Index(history, call); i < 0 || i+1 >= len(history) || history[i+1] != result {
		t.Fatalf("truncation lost or interrupted the first tool exchange: %v", history)
	}
}
