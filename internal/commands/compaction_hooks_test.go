package commands

import (
	"context"
	"strings"
	"testing"

	"gokin/internal/chat"
	"gokin/internal/config"
	appcontext "gokin/internal/context"
	"gokin/internal/testkit"
	"google.golang.org/genai"
)

type compactHookApp struct {
	*fakeAppForMCP
	manager *appcontext.ContextManager
}

func (a *compactHookApp) GetContextManager() *appcontext.ContextManager { return a.manager }

func TestCompactCommandInstructionsAndBlockedResult(t *testing.T) {
	session := chat.NewSession()
	history := make([]*genai.Content, 20)
	for i := range history {
		history[i] = genai.NewContentFromText(strings.Repeat("context ", 40), genai.RoleUser)
	}
	session.SetHistory(history)
	mock := testkit.NewMockClient()
	manager := appcontext.NewContextManager(t.Context(), session, mock, &config.ContextConfig{EnableAutoSummary: true})
	defer manager.Close()
	manager.SetSummaryStrategy(appcontext.SummaryStrategy{InitialMessageCount: 0, RecentMessageCount: 2, MinMessagesForSummary: 2, MaxHistorySize: 100})
	manager.SetCompactionHooks(appcontext.CompactionHooks{Before: func(ctx context.Context, event appcontext.CompactionEvent) (appcontext.CompactionPreparation, error) {
		if event.Trigger != "manual" || event.CustomInstructions == nil || *event.CustomInstructions != "retain API contracts" {
			t.Fatalf("command lost manual instructions: %#v", event)
		}
		return appcontext.CompactionPreparation{}, appcontext.CompactionBlock("retain original context")
	}})
	cmd := &CompactCommand{}
	result, err := cmd.Execute(t.Context(), []string{"retain", "API", "contracts"}, &compactHookApp{fakeAppForMCP: &fakeAppForMCP{}, manager: manager})
	if err != nil || !strings.HasPrefix(result, "Compaction blocked:") || !strings.Contains(result, "retain original context") || len(mock.Calls()) != 0 || len(session.GetHistory()) != 20 {
		t.Fatalf("blocked command did not preserve context: %q %v", result, err)
	}
	if cmd.Usage() != "/compact [instructions]" {
		t.Fatal("help does not expose instructions")
	}
}
