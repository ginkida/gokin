package ui

import (
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

type gitWorkspaceMsg struct {
	request     uint64
	dir, branch string
}

// A branch switch can happen in a tool call or outside Gokin. Probe only
// after a turn, never from View, and ignore late replies from earlier turns.
func (m *Model) refreshGitWorkspace() tea.Cmd {
	read := m.readGitWorkspace
	if read == nil {
		return nil
	}
	m.gitWorkspaceRevision++
	request := m.gitWorkspaceRevision
	return func() tea.Msg {
		dir, branch := read()
		return gitWorkspaceMsg{request: request, dir: dir, branch: branch}
	}
}

func (m Model) displayWorkDir() string {
	if m.gitWorkspaceDir != "" {
		return m.gitWorkspaceDir
	}
	return m.workDir
}

type runtimeStatusProvider interface {
	GetUIRuntimeStatus() RuntimeStatusSnapshot
}

// runtimeStatusCmd returns a tea.Cmd that fetches runtime status in the background.
// This avoids blocking the Bubble Tea event loop on App locks.
func (m *Model) runtimeStatusCmd() tea.Cmd {
	if m.app == nil {
		return nil
	}
	provider, ok := m.app.(runtimeStatusProvider)
	if !ok {
		return nil
	}
	return func() tea.Msg {
		return RuntimeStatusMsg{Status: provider.GetUIRuntimeStatus()}
	}
}

// handleRuntimeStatusMsg applies a background-fetched runtime status snapshot.
func (m *Model) handleRuntimeStatusMsg(msg RuntimeStatusMsg) {
	m.runtimeStatus = msg.Status
	m.mcpHealthy = msg.Status.MCPHealthy
	m.mcpTotal = msg.Status.MCPTotal
	m.lastRuntimeRefresh = time.Now()
}
