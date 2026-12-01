package client

import "context"

type thinkingBudgetKey struct{}

// ContextWithThinkingBudget sets the budget for one turn, including calls
// that continue the turn after tool results and retries.
func ContextWithThinkingBudget(ctx context.Context, budget int32) context.Context {
	return context.WithValue(ctx, thinkingBudgetKey{}, budget)
}

func ThinkingBudgetFromContext(ctx context.Context) (int32, bool) {
	budget, ok := ctx.Value(thinkingBudgetKey{}).(int32)
	return budget, ok
}
