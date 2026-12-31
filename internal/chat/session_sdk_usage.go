package chat

import (
	"maps"
	"time"
)

type SDKModelUsage struct {
	InputTokens              int     `json:"inputTokens"`
	OutputTokens             int     `json:"outputTokens"`
	CacheReadInputTokens     int     `json:"cacheReadInputTokens"`
	CacheCreationInputTokens int     `json:"cacheCreationInputTokens"`
	WebSearchRequests        int     `json:"webSearchRequests"`
	CostUSD                  float64 `json:"costUSD"`
	ContextWindow            int     `json:"contextWindow"`
	MaxOutputTokens          int     `json:"maxOutputTokens"`
	CanonicalModel           string  `json:"canonicalModel"`
	Provider                 string  `json:"provider,omitempty"`
	CostBasis                string  `json:"costBasis"`
}

// SDKSessionUsage records observed spend independently of the retained history.
type SDKSessionUsage struct {
	Models     map[string]SDKModelUsage `json:"models,omitempty"`
	CostUSD    float64                  `json:"cost_usd"`
	Incomplete bool                     `json:"incomplete,omitempty"`
	APITime    time.Duration            `json:"api_time_ns"`
	DurationMS int64                    `json:"duration_ms"`
}

func (usage SDKSessionUsage) clone() SDKSessionUsage {
	usage.Models = maps.Clone(usage.Models)
	return usage
}

func (usage SDKSessionUsage) empty() bool {
	return len(usage.Models) == 0 && usage.APITime == 0 && usage.DurationMS == 0
}

func (s *Session) SDKUsage() SDKSessionUsage {
	s.mu.RLock()
	defer s.mu.RUnlock()
	usage := s.sdkUsage.clone()
	if usage.Models == nil {
		usage.Models = map[string]SDKModelUsage{}
	}
	return usage
}

func (s *Session) AddSDKTurnDuration(id string, elapsedMS int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ID == id {
		s.sdkUsage.DurationMS += elapsedMS
	}
}

func (s *Session) AddSDKModelUsage(id, model string, delta SDKModelUsage, elapsed time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ID != id {
		return
	}
	usage := &s.sdkUsage
	usage.APITime += elapsed
	if delta.InputTokens == 0 && delta.OutputTokens == 0 && delta.CacheReadInputTokens == 0 && delta.CacheCreationInputTokens == 0 {
		return
	}
	if usage.Models == nil {
		usage.Models = make(map[string]SDKModelUsage)
	}
	key := model
	if existing, ok := usage.Models[key]; ok && existing.Provider != delta.Provider {
		key = delta.Provider + ":" + model
	}
	row := usage.Models[key]
	delta.InputTokens += row.InputTokens
	delta.OutputTokens += row.OutputTokens
	delta.CacheReadInputTokens += row.CacheReadInputTokens
	delta.CacheCreationInputTokens += row.CacheCreationInputTokens
	delta.WebSearchRequests += row.WebSearchRequests
	usage.CostUSD += delta.CostUSD
	delta.CostUSD += row.CostUSD
	usage.Incomplete = usage.Incomplete || delta.CostBasis == "unknown"
	usage.Models[key] = delta
}

// SessionUsageReport is a read-only projection of observed model calls. The
// session input total includes both cache categories, while the SDK per-model
// inputTokens field excludes them. An old transcript is not a usage ledger.
type SessionUsageReport struct {
	SessionID                string                   `json:"session_id"`
	Recorded                 bool                     `json:"recorded"`
	InputTokens              int                      `json:"input_tokens"`
	UncachedInputTokens      int                      `json:"uncached_input_tokens"`
	CacheReadInputTokens     int                      `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int                      `json:"cache_creation_input_tokens"`
	OutputTokens             int                      `json:"output_tokens"`
	TotalTokens              int                      `json:"total_tokens"`
	CostTracked              bool                     `json:"cost_tracked"`
	EstimatedUSD             float64                  `json:"estimated_usd"`
	APIDurationMS            int64                    `json:"api_duration_ms"`
	DurationMS               int64                    `json:"duration_ms"`
	Models                   map[string]SDKModelUsage `json:"models"`
}

func (usage SDKSessionUsage) Report(sessionID string) SessionUsageReport {
	report := SessionUsageReport{
		SessionID: sessionID, Recorded: len(usage.Models) > 0,
		APIDurationMS: usage.APITime.Milliseconds(), DurationMS: usage.DurationMS,
		CostTracked: len(usage.Models) > 0 && !usage.Incomplete, EstimatedUSD: usage.CostUSD,
		Models: maps.Clone(usage.Models),
	}
	if report.Models == nil {
		report.Models = make(map[string]SDKModelUsage)
	}
	for _, row := range report.Models {
		report.UncachedInputTokens += row.InputTokens
		report.CacheReadInputTokens += row.CacheReadInputTokens
		report.CacheCreationInputTokens += row.CacheCreationInputTokens
		report.OutputTokens += row.OutputTokens
		if row.CostBasis == "unknown" {
			report.CostTracked = false
		}
	}
	report.InputTokens = report.UncachedInputTokens + report.CacheReadInputTokens + report.CacheCreationInputTokens
	report.TotalTokens = report.InputTokens + report.OutputTokens
	return report
}
