package tools

import (
	"sort"
	"testing"

	"gokin/internal/client"
)

// A tool name written into a policy set must name a tool that exists. A
// misspelled or obsolete entry is invisible: it can never match, so nothing
// fails, and the list keeps reading as if it covered something it does not.
// `atomicwrite` sat in six of these sets — including the discuss-mode gate and
// the permission table — for a tool that has never been registered, which is
// exactly what the failure mode looks like when a real tool is entered under
// the wrong name and silently escapes its gate.
func TestPolicyToolSetsNameOnlyRegisteredTools(t *testing.T) {
	known := map[string]bool{}
	for _, tool := range DefaultRegistry(t.TempDir()).List() {
		known[tool.Name()] = true
	}
	// Union with the lazy registry: it is the model-facing set, and a tool
	// present in only one of the two must not read as a phantom.
	for _, name := range DefaultLazyRegistry(t.TempDir()).Names() {
		known[name] = true
	}
	if len(known) == 0 {
		t.Fatal("registry produced no tool names")
	}

	sets := map[string]map[string]bool{
		"implementationTools":     implementationTools,
		"deltaCheckToolSet":       deltaCheckToolSet,
		"fileModifyingTools":      fileModifyingTools,
		"parallelSafeTools":       parallelSafeTools,
		"sequentialReadOnlyTools": sequentialReadOnlyTools,
		"planModeReadOnlyTools":   planModeReadOnlyTools,
		"idempotentStateTools":    idempotentStateTools,
		"client.compactArgumentTools": func() map[string]bool {
			set := map[string]bool{}
			for _, name := range client.CompactArgumentToolNames() {
				set[name] = true
			}
			return set
		}(),
	}
	for preset, members := range toolPresets {
		expanded, err := ExpandToolPresets(members)
		if err != nil {
			t.Fatal(err)
		}
		set := make(map[string]bool, len(expanded))
		for _, name := range expanded {
			set[name] = true
		}
		sets[preset] = set
	}

	var phantom []string
	for setName, set := range sets {
		for tool := range set {
			if !known[tool] {
				phantom = append(phantom, setName+": "+tool)
			}
		}
	}
	sort.Strings(phantom)
	if len(phantom) > 0 {
		t.Fatalf("policy sets name tools that are not registered: %v", phantom)
	}
}
