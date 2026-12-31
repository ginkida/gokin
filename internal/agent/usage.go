package agent

import (
	"strings"

	"gokin/internal/client"
	appcontext "gokin/internal/context"
)

func (a *Agent) populateResultIdentity(result *AgentResult) {
	if result == nil || a.client == nil {
		return
	}
	result.Model = a.client.GetModel()
	if identified, ok := a.client.(client.ProviderIdentity); ok {
		result.Provider = identified.GetProvider()
	}
}

// recordResponseUsageLocked adds one successful provider round to the current
// run's ledger. Caller must hold stateMu.
func (a *Agent) recordResponseUsageLocked(resp *client.Response) {
	if resp == nil {
		return
	}
	input := resp.TotalInputTokens()
	cacheRead := min(max(resp.CacheReadInputTokens, 0), input)
	client.RecordContextTokenUsage(a.runCtx, input, resp.OutputTokens)
	a.usageInputTokens += input
	a.usageOutputTokens += max(resp.OutputTokens, 0)
	a.usageCacheReadTokens += cacheRead

	// Price each provider request immediately. FallbackClient may switch
	// providers between tool rounds, so repricing the aggregate at Run end with
	// the final provider silently applies one tariff to several backends.
	if a.client != nil {
		model := strings.TrimSpace(a.client.GetModel())
		provider := ""
		if identified, ok := a.client.(client.ProviderIdentity); ok {
			provider = strings.ToLower(strings.TrimSpace(identified.GetProvider()))
		}
		cost, known := appcontext.UsageCost(provider, model, input, max(resp.OutputTokens, 0), cacheRead)
		a.usageEstimatedCost += cost
		a.usageCostIncomplete = a.usageCostIncomplete || !known
		a.usageCostTracked = known && !a.usageCostIncomplete
	}
}
