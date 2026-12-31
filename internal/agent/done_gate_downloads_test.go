package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gokin/internal/donegate"
	"gokin/internal/testkit"
	"gokin/internal/tools"
)

func TestAgentDownloadArmsDoneGateOnlyInsideWorkspace(t *testing.T) {
	root := testkit.ResolvedTempDir(t)
	for path, content := range map[string]string{"go.mod": "module example\n\ngo 1.23\n", "new.go": "package broken\n\nfunc F() { undefined() }\n"} {
		if err := os.WriteFile(filepath.Join(root, path), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name string
		data map[string]any
		want agentGateOutcome
	}{
		{"downloaded into the workspace", map[string]any{"written_paths": []string{filepath.Join(root, "new.go")}}, agentGateExhausted},
		{"downloaded elsewhere", map[string]any{"written_paths": []string{filepath.Join(testkit.ResolvedTempDir(t), "new.go")}}, agentGateSkipped},
		{"remote command", nil, agentGateSkipped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bash := tools.NewBashTool(root)
			bash.SetSandboxEnabled(false)
			registry := tools.NewRegistry()
			registry.MustRegister(bash)
			a := NewAgent(AgentTypeGeneral, nil, registry, root, 5, "", nil, nil)
			a.SetDoneGatePolicy(donegate.Policy{Enabled: true, Mode: "strict"})
			a.recordToolExecution("ssh", nil, tools.NewSuccessResultWithData("done", tc.data))
			output, fixes, checked := &strings.Builder{}, donegate.RepairState{}, -1
			outcome, err := a.runDoneGateAtBreak(t.Context(), "Do it", output, &fixes, &checked)
			if err != nil || outcome != tc.want {
				t.Fatalf("outcome=%v err=%v output=%s", outcome, err, output.String())
			}
		})
	}
}
