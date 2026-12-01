package chat

import "gokin/internal/ssh"

func (s *Session) SSHWorkspace() ssh.Workspace {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sshWorkspace
}

func (s *Session) SetSSHWorkspace(workspace ssh.Workspace) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sshWorkspace = workspace
}
