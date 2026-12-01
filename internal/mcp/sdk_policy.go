package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync/atomic"

	"gokin/internal/permission"
)

type SDKPermissionRule struct {
	Behavior string
	Tool     string
}

// SDKPermissionRules reads the registered policy, including cold servers.
// Only the requesting SDK connection's registrations are visible.
func (m *Manager) SDKPermissionRules(ctx context.Context) []SDKPermissionRule {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var rules []SDKPermissionRule
	for _, cfg := range m.servers {
		if cfg.Paused || !cfg.SDKOwnedBy(ctx) {
			continue
		}
		for tool, behavior := range cfg.sdk.copyPolicies() {
			rules = append(rules, SDKPermissionRule{Behavior: behavior, Tool: "mcp__" + cfg.Name + "__" + tool})
		}
	}
	sort.Slice(rules, func(i, j int) bool { return rules[i].Tool < rules[j].Tool })
	return rules
}

// SDK initialize adds restrictions; it cannot remove an earlier ask/deny.
// Policies refer to raw server tool names, not provider aliases.
func (cfg *ServerConfig) SetSDKToolPolicies(raw json.RawMessage) error {
	if cfg == nil || cfg.sdk == nil {
		return fmt.Errorf("SDK policy requires private server provenance")
	}
	var entries []json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &entries) != nil {
		return nil
	}
	if len(entries) > 1024 {
		return fmt.Errorf("SDK tool policy list exceeds 1024 entries")
	}
	policies := map[string]string{}
	for _, rawEntry := range entries {
		var entry map[string]json.RawMessage
		if json.Unmarshal(rawEntry, &entry) != nil {
			continue
		}
		var name, policy string
		if json.Unmarshal(entry["name"], &name) != nil || name == "" {
			continue
		}
		if len(name) > 4096 {
			return fmt.Errorf("SDK tool policy name exceeds 4096 bytes")
		}
		_ = json.Unmarshal(entry["permission_policy"], &policy)
		if cfg.IsSDKExternalServer() {
			var ceiling string
			_ = json.Unmarshal(entry["org_max_permission"], &ceiling)
			switch {
			case ceiling == "blocked":
				policy = "always_deny"
			case ceiling == "ask" && policy != "always_deny":
				policy = "always_ask"
			}
		}
		switch policy {
		case "always_allow":
			continue
		case "always_deny":
			policy = "deny"
		default:
			policy = "ask"
		}
		if policies[name] != "deny" {
			policies[name] = policy
		}
	}
	parsed := &sdkServer{policies: policies}
	if !cfg.sdk.canMergePolicies(parsed) {
		return fmt.Errorf("SDK accumulated policy exceeds 1024 tools")
	}
	cfg.sdk.mergePolicies(parsed)
	return nil
}

func (s *sdkServer) policySnapshot(name string) (string, uint64) {
	s.policyMu.RLock()
	defer s.policyMu.RUnlock()
	return s.policies[name], s.policyRevision
}

func (s *sdkServer) canMergePolicies(candidate *sdkServer) bool {
	policies := candidate.copyPolicies()
	s.policyMu.RLock()
	defer s.policyMu.RUnlock()
	count := len(s.policies)
	for name := range policies {
		if _, exists := s.policies[name]; !exists {
			count++
		}
	}
	return count <= 1024
}

func (s *sdkServer) mergePolicies(candidate *sdkServer) {
	policies := candidate.copyPolicies()
	s.policyMu.Lock()
	defer s.policyMu.Unlock()
	for name, policy := range policies {
		if s.policies[name] == "deny" || s.policies[name] == policy {
			continue
		}
		if s.policies == nil {
			s.policies = map[string]string{}
		}
		s.policies[name] = policy
		s.policyRevision++
	}
}

func (s *sdkServer) copyPolicies() map[string]string {
	s.policyMu.RLock()
	defer s.policyMu.RUnlock()
	result := map[string]string{}
	for k, v := range s.policies {
		result[k] = v
	}
	return result
}

// A set operation replaces the policy even when the new list is absent. The
// transport remains registered, but captured approvals lose validity.
func (s *sdkServer) replacePolicies(candidate *sdkServer) {
	policies := candidate.copyPolicies()
	s.policyMu.Lock()
	defer s.policyMu.Unlock()
	changed := len(s.policies) != len(policies)
	for name, policy := range policies {
		changed = changed || s.policies[name] != policy
	}
	if changed {
		s.policies = policies
		s.policyRevision++
	}
}

type sdkPolicyGrantKey struct{}
type sdkPolicyGrant struct {
	server      *sdkServer
	name, input string
	revision    uint64
	consumed    atomic.Bool
}

func (t *MCPTool) PermissionRequirement(args map[string]any) *permission.ToolRequirement {
	if t.client == nil || t.client.config == nil || t.client.config.sdk == nil {
		return nil
	}
	cfg := t.client.config
	policy, revision := cfg.sdk.policySnapshot(t.toolName)
	input, err := json.Marshal(args)
	return &permission.ToolRequirement{Decision: policy, Current: func() bool {
		_, current := cfg.sdk.policySnapshot(t.toolName)
		return err == nil && current == revision && cfg.CheckReady(context.Background()) == nil
	}, BindApproval: func(ctx context.Context) context.Context {
		return context.WithValue(ctx, sdkPolicyGrantKey{}, &sdkPolicyGrant{server: cfg.sdk, name: t.toolName, input: string(input), revision: revision})
	}}
}

// ServerPermissionDecision classifies every input, unlike argument preflight.
func (t *MCPTool) ServerPermissionDecision() string {
	if t.client == nil || t.client.config == nil || t.client.config.sdk == nil {
		return ""
	}
	policy, _ := t.client.config.sdk.policySnapshot(t.toolName)
	return policy
}

func (cfg *ServerConfig) checkSDKToolPolicy(ctx context.Context, name string, args map[string]any) error {
	if cfg == nil || cfg.sdk == nil {
		return nil
	}
	if err := cfg.CheckReady(ctx); err != nil {
		return err
	}
	policy, revision := cfg.sdk.policySnapshot(name)
	if policy == "deny" {
		return fmt.Errorf("SDK MCP tool %q is always denied", name)
	}
	if policy != "ask" {
		return nil
	}
	grant, _ := ctx.Value(sdkPolicyGrantKey{}).(*sdkPolicyGrant)
	input, err := json.Marshal(args)
	if err != nil || grant == nil || grant.server != cfg.sdk || grant.name != name || grant.revision != revision || grant.input != string(input) || !grant.consumed.CompareAndSwap(false, true) {
		return fmt.Errorf("SDK MCP tool %q requires fresh approval", name)
	}
	return nil
}
