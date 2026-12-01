package permission

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

type FileToolRule struct {
	Behavior      Level
	Source        string
	Raw           string
	canonical     string
	anchor        string
	file          string
	relative      string
	exclude       bool
	directoryOnly bool
}

type FileToolPolicy struct {
	Rules       []FileToolRule
	ManagedOnly bool
	Errors      []FileToolPolicyError
}

type FileToolPolicyError struct {
	Path    string `json:"path"`
	Message string `json:"message"`
}

func NewFileToolRule(behavior Level, source, raw, anchor, file string) (FileToolRule, error) {
	canonical, err := canonicalTemporaryToolRule(raw, true, "settings permission")
	if err != nil || canonical == "" {
		return FileToolRule{}, fmt.Errorf("invalid or unsupported settings permission rule")
	}
	rule := FileToolRule{Behavior: behavior, Source: source, Raw: raw, canonical: canonical, anchor: anchor, file: file}
	name, scope, scoped := strings.Cut(canonical, "(")
	if scoped && isPathRuleName(name) {
		pattern := strings.TrimSpace(strings.TrimSuffix(scope, ")"))
		rule.relative, rule.exclude, err = relativeFileRulePattern(behavior, pattern)
		if err != nil {
			return FileToolRule{}, err
		}
		rule.directoryOnly = strings.HasSuffix(pattern, "/")
	}
	return rule, nil
}

func (p FileToolPolicy) InEffect(rule FileToolRule) bool {
	return !p.ManagedOnly || rule.Source == "policySettings"
}

func (m *Manager) InstallFileToolPolicy(policy FileToolPolicy) {
	m.mu.Lock()
	defer m.mu.Unlock()
	policy.Rules = slices.Clone(policy.Rules)
	policy.Errors = slices.Clone(policy.Errors)
	m.filePolicy = policy
	revision := m.revision
	m.refreshRunToolRulesLocked(true)
	if revision == m.revision {
		m.invalidateSDKAuthorityLocked()
	}
}

func (m *Manager) FileToolPolicySnapshot() FileToolPolicy {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return FileToolPolicy{
		Rules: slices.Clone(m.filePolicy.Rules), ManagedOnly: m.filePolicy.ManagedOnly,
		Errors: slices.Clone(m.filePolicy.Errors),
	}
}

func (m *Manager) AddApprovedFileToolRule(rule FileToolRule) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.filePolicy.ManagedOnly {
		return fmt.Errorf("managed policy prevents adding approval rules")
	}
	if slices.ContainsFunc(m.filePolicy.Rules, func(old FileToolRule) bool {
		return old.Source == rule.Source && old.Behavior == rule.Behavior && old.Raw == rule.Raw
	}) {
		return nil
	}
	m.filePolicy.Rules = append(slices.Clone(m.filePolicy.Rules), rule)
	m.invalidateSDKAuthorityLocked()
	return nil
}

func (m *Manager) RemoveFileToolAllows(source string, rules []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	old := m.filePolicy.Rules
	updated := slices.DeleteFunc(slices.Clone(old), func(rule FileToolRule) bool {
		return rule.Source == source && rule.Behavior == LevelAllow && slices.Contains(rules, rule.Raw)
	})
	if len(updated) != len(old) {
		m.filePolicy.Rules = updated
		m.invalidateSDKAuthorityLocked()
	}
}

func (p FileToolPolicy) matches(ctx context.Context, behavior Level, tool string, args map[string]any, workDir string) bool {
	return p.matchesRules(ctx, behavior, tool, args, workDir, false)
}

func (p FileToolPolicy) matchesRules(ctx context.Context, behavior Level, tool string, args map[string]any, workDir string, scopedPathOnly bool) bool {
	identity := canonicalInvocationTool(ctx, tool)
	var relativeGroups map[[2]string][]FileToolRule
	for _, rule := range p.Rules {
		if rule.Behavior != behavior || !p.InEffect(rule) {
			continue
		}
		name, suffix, scoped := strings.Cut(rule.canonical, "(")
		if scopedPathOnly && (!scoped || !isPathRuleName(name)) {
			continue
		}
		readDenyOnEdit := behavior == LevelDeny && scoped && name == "read" &&
			(editRuleTools[canonicalGrantToolName(tool)] || editRuleTools[canonicalGrantToolName(identity)])
		if !readDenyOnEdit && !toolRuleNameMatches(name, tool) && !toolRuleNameMatches(name, identity) {
			continue
		}
		if !scoped {
			return true
		}
		if rule.exclude && rule.relative == "" {
			continue
		}
		if rule.relative != "" {
			if relativeGroups == nil {
				relativeGroups = make(map[[2]string][]FileToolRule)
			}
			key := [2]string{rule.file, name}
			relativeGroups[key] = append(relativeGroups[key], rule)
			continue
		}
		pattern := strings.TrimSpace(strings.TrimSuffix(suffix, ")"))
		// Saved SDK approvals use the same localSettings rule syntax after a
		// restart, so both SDK destinations retain the edit/write boundary.
		if behavior == LevelAllow && (rule.Source == "session" || rule.Source == "localSettings") &&
			restrictLiteralEditAllow(name, pattern, tool) {
			continue
		}
		patternDir := workDir
		if strings.HasPrefix(pattern, "/") && !strings.HasPrefix(pattern, "//") {
			patternDir = rule.anchor
		}
		deny := behavior != LevelAllow
		if scopedToolRuleMatchesAt(name, pattern, tool, args, workDir, patternDir, deny) ||
			identity != tool && scopedToolRuleMatchesAt(name, pattern, identity, args, workDir, patternDir, deny) {
			return true
		}
	}
	for _, rules := range relativeGroups {
		if relativeFileRulesMatch(rules, tool, args, workDir) ||
			identity != tool && relativeFileRulesMatch(rules, identity, args, workDir) {
			return true
		}
	}
	return false
}

func (p FileToolPolicy) hidesTool(tool, canonical string, withoutApproval bool) bool {
	for _, rule := range p.Rules {
		if p.InEffect(rule) && (rule.Behavior == LevelDeny || withoutApproval && rule.Behavior == LevelAsk) &&
			(ToolDenyRuleMatchesName(rule.canonical, tool) || ToolDenyRuleMatchesName(rule.canonical, canonical)) {
			return true
		}
	}
	return false
}

func (p FileToolPolicy) mayAllowTool(tool, canonical string) bool {
	for _, rule := range p.Rules {
		if rule.Behavior == LevelAllow && p.InEffect(rule) {
			name, _, _ := strings.Cut(rule.canonical, "(")
			if toolRuleNameMatches(name, tool) || toolRuleNameMatches(name, canonical) {
				return true
			}
		}
	}
	return false
}
