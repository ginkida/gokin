package hooks

import (
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"
)

type sdkHookEvent struct {
	Name            string `json:"name"`
	Summary         string `json:"summary"`
	SupportsMatcher bool   `json:"supportsMatcher"`
}

type sdkHookEventCount struct {
	sdkHookEvent
	HookCount int `json:"hookCount"`
}

type sdkHookRow struct {
	Event            string  `json:"event"`
	Matcher          string  `json:"matcher"`
	Source           string  `json:"source"`
	SourceLabel      string  `json:"sourceLabel"`
	PluginName       string  `json:"pluginName,omitempty"`
	Type             string  `json:"type"`
	DisplayText      string  `json:"displayText"`
	CommandText      string  `json:"commandText"`
	ContentLabel     string  `json:"contentLabel"`
	Condition        string  `json:"condition,omitempty"`
	Timeout          float64 `json:"timeout,omitempty"`
	RunsOnce         bool    `json:"runsOnce,omitempty"`
	RunsInBackground bool    `json:"runsInBackground,omitempty"`
	Disabled         bool    `json:"disabled,omitempty"`
}

type sdkHookListingPolicy struct {
	DisabledByPolicy bool `json:"disabledByPolicy"`
	ManagedOnly      bool `json:"managedOnly"`
	PluginOnly       bool `json:"pluginOnly"`
	AllDisabled      bool `json:"allDisabled"`
	PolicyHookCount  int  `json:"policyHookCount"`
	PolicyUnreadable bool `json:"policyUnreadable,omitempty"`
}

// The SDK host can use the catalog to discover the events Gokin implements.
// Keep the supported subset in Claude Code's lifecycle order.
var sdkHookCatalog = []sdkHookEvent{
	{"PreToolUse", "Before tool execution", true},
	{"PostToolUse", "After tool execution", true},
	{"PostToolUseFailure", "After a tool fails", true},
	{"UserPromptSubmit", "When the user submits a prompt", false},
	{"SessionStart", "When a session starts", true},
	{"Stop", "Before the assistant finishes its response", false},
	{"SubagentStart", "When a subagent starts", true},
	{"SubagentStop", "Before a subagent finishes its response", true},
	{"PreCompact", "Before context compaction", true},
	{"PostCompact", "After context compaction", true},
	{"SessionEnd", "When a session ends", true},
	{"CwdChanged", "After the working directory changes", false},
	{"FileChanged", "When a watched file changes", true},
	{"DirectoryAdded", "After adding a working directory", true},
}

// SDKListing snapshots configured hooks without running the handlers. Host
// callbacks are connection transport registrations, outside this listing.
func (m *Manager) SDKListing(bare bool, skillHooks []*Hook) map[string]any {
	rows := []sdkHookRow{}
	catalog := append([]sdkHookEvent(nil), sdkHookCatalog...)
	events := []sdkHookEventCount{}
	var policy sdkHookListingPolicy
	payload := map[string]any{"eventCatalog": catalog}
	if bare {
		payload["bareMode"] = map[string]string{"exitHint": "restart without --bare"}
	}
	if m != nil {
		_ = m.RefreshClaudeSettings()
		m.claudeMu.Lock()
		defer m.claudeMu.Unlock()
		m.mu.RLock()
		defer m.mu.RUnlock()
		policy.DisabledByPolicy = m.claudeManagedDisabled
		policy.ManagedOnly = m.claudeManagedOnly
		policy.AllDisabled = m.claudeDisabled || m.claudeManagedDisabled
		policy.PolicyUnreadable = m.claudeError != nil && m.claudeManagedPresent
		if m.claudeError != nil {
			payload["errors"] = []map[string]string{{"path": "", "message": "Claude hook settings could not be loaded"}}
		} else {
			configured := m.claudeScope.Hooks()
			for _, hook := range configured {
				if hook.claudeManaged && hook.claudePlugin == nil {
					policy.PolicyHookCount++
				}
			}
			if !policy.ManagedOnly && !policy.DisabledByPolicy {
				for _, group := range [][]*Hook{m.hooks, configured, skillHooks} {
					for _, hook := range group {
						rows = append(rows, makeSDKHookRow(hook, m.hookEnabledLocked(hook)))
					}
				}
				if bare || !m.unmanagedHooksEnabledLocked() {
					for _, layer := range []*ClaudeFlagHooks{m.claudeLaunchFlagHooks, m.claudeLiveFlagHooks} {
						if layer == nil {
							continue
						}
						for _, command := range layer.definitions {
							rows = append(rows, makeSDKHookRow(&Hook{
								Claude: &command, Command: command.Command, Source: flagHookProvenance + ":disabled",
							}, false))
						}
					}
				}
			}
		}
	}
	ranks := make(map[string]int, len(catalog))
	sources := make(map[string]int)
	type matcherGroup struct{ event, matcher string }
	groupRanks := make(map[matcherGroup]int)
	for i, event := range catalog {
		ranks[event.Name] = i
	}
	for _, row := range rows {
		if _, known := sources[row.Source]; !known {
			sources[row.Source] = len(sources)
		}
		group := matcherGroup{row.Event, row.Matcher}
		rank := sources[row.Source]
		if previous, known := groupRanks[group]; !known || rank < previous {
			groupRanks[group] = rank
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Event != rows[j].Event {
			iRank, iKnown := ranks[rows[i].Event]
			jRank, jKnown := ranks[rows[j].Event]
			if iKnown && jKnown {
				return iRank < jRank
			}
			return iKnown || !jKnown && rows[i].Event < rows[j].Event
		}
		iGroup := groupRanks[matcherGroup{rows[i].Event, rows[i].Matcher}]
		jGroup := groupRanks[matcherGroup{rows[j].Event, rows[j].Matcher}]
		if iGroup != jGroup {
			return iGroup < jGroup
		}
		if iRank, jRank := hookMatcherRank(rows[i].Matcher), hookMatcherRank(rows[j].Matcher); iRank != jRank {
			return iRank < jRank
		}
		if rows[i].Matcher != rows[j].Matcher {
			return rows[i].Matcher < rows[j].Matcher
		}
		return sources[rows[i].Source] < sources[rows[j].Source]
	})
	counts := make(map[string]int, len(catalog))
	for _, row := range rows {
		counts[row.Event]++
	}
	for _, event := range catalog {
		if count := counts[event.Name]; count > 0 {
			events = append(events, sdkHookEventCount{event, count})
		}
	}
	payload["events"], payload["hooks"], payload["policy"] = events, rows, policy
	return payload
}

func hookMatcherRank(matcher string) int {
	switch matcher {
	case "":
		return 0
	case "*":
		return 1
	case ".*":
		return 2
	}
	return 3
}

func makeSDKHookRow(hook *Hook, enabled bool) sdkHookRow {
	source, label := sdkHookSource(hook)
	row := sdkHookRow{
		Event: nativeSDKHookEvent(hook.Type), Matcher: hook.ToolName,
		Source: source, SourceLabel: label, Type: "command",
		ContentLabel: "Command", CommandText: hook.Command, Disabled: !enabled,
	}
	if hook.Condition != ConditionAlways {
		row.Condition = hookListingText(string(hook.Condition), true)
	}
	if hook.claudePlugin != nil {
		name, _, _ := strings.Cut(hook.claudePlugin.ID, "@")
		row.PluginName = hookListingText(name, true)
	}
	if h := hook.Claude; h != nil {
		row.Event, row.Matcher = h.Event, h.Matcher
		row.RunsOnce, row.RunsInBackground = h.Once, h.Async || h.AsyncRewake
		defaultTimeout := 600 * time.Second
		switch h.Event {
		case "UserPromptSubmit":
			defaultTimeout = 30 * time.Second
		case "SessionEnd":
			defaultTimeout = defaultSessionEndTimeout
		}
		if h.Timeout > 0 && (h.TimeoutExplicit || h.Timeout != defaultTimeout) {
			row.Timeout = h.Timeout.Seconds()
		}
		switch h.Handler {
		case "prompt", "agent":
			row.Type, row.ContentLabel, row.CommandText = h.Handler, "Prompt", h.Prompt
		case "http":
			// Use the same privacy boundary as Gokin's terminal /hooks.
			row.Type, row.ContentLabel, row.CommandText = "http", "URL", ""
			row.DisplayText = "HTTP POST"
		case "mcp_tool":
			row.Type, row.ContentLabel, row.CommandText = "mcp_tool", "Tool", h.MCPServer+"/"+h.MCPTool
		}
	}
	row.Matcher = hookListingText(row.Matcher, true)
	if row.DisplayText == "" {
		row.DisplayText = hookListingText(row.CommandText, true)
	}
	row.CommandText = hookListingText(row.CommandText, false)
	return row
}

func nativeSDKHookEvent(kind Type) string {
	switch kind {
	case OnStart:
		return "SessionStart"
	case OnExit:
		return "SessionEnd"
	}
	for event, native := range claudeEventTypes {
		if native == kind && event != "SubagentStop" {
			return event
		}
	}
	return string(kind)
}

func sdkHookSource(h *Hook) (string, string) {
	source := h.Source
	switch {
	case h.claudePlugin != nil:
		return "pluginHook", "Plugin hooks"
	case h.claudeManaged:
		return "policySettings", "Managed settings"
	case strings.HasPrefix(source, flagHookProvenance+":"):
		return "flagSettings", "Startup settings (--settings option)"
	case strings.HasPrefix(source, "claude:user:"):
		return "userSettings", "User settings (~/.claude/settings.json)"
	case strings.HasPrefix(source, "claude:local:") ||
		strings.HasPrefix(source, "claude:repository:") && strings.Contains(source, ":local:"):
		return "localSettings", "Local settings (.claude/settings.local.json)"
	case strings.HasPrefix(source, "claude:project:") ||
		strings.HasPrefix(source, "claude:repository:") && strings.Contains(source, ":project:"):
		return "projectSettings", "Project settings (.claude/settings.json)"
	case strings.HasPrefix(source, "skill:"):
		return "sessionHook", "Session hooks"
	case source == "project":
		return "gokinProject", "Gokin project hooks"
	default:
		return "gokinConfig", "Gokin configuration"
	}
}

func hookListingText(text string, singleLine bool) string {
	var result strings.Builder
	for _, r := range text {
		switch {
		case r == '\n' && singleLine:
			result.WriteRune('␤')
		case r != '\n' && (unicode.IsControl(r) || unicode.IsOneOf([]*unicode.RangeTable{unicode.Cf, unicode.Zl, unicode.Zp}, r)):
			fmt.Fprintf(&result, "\\u%04x", r)
		default:
			result.WriteRune(r)
		}
	}
	return result.String()
}
