package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gokin/internal/fileutil"
	"gokin/internal/logging"
	"gokin/internal/security"
	"gokin/internal/ssh"
	"gokin/internal/tasks"

	"google.golang.org/genai"
)

// SSHTool executes commands on remote servers via SSH.
type SSHTool struct {
	sessionManager  *ssh.SessionManager
	taskManager     *tasks.Manager
	validator       *security.SSHValidator
	defaultTimeout  time.Duration
	sshConfigPath   string
	configForCall   func(context.Context, map[string]any) (*ssh.SSHConfig, error)
	workspaceSource func() ssh.Workspace
}

type sshWorkDirKey struct{}

// maxSSHTimeoutSeconds bounds a model-supplied SSH timeout. Without a cap a huge
// value overflows time.Duration (int64 ns) to a NEGATIVE duration — making the
// connection fail instantly instead of waiting — or hangs the op for days. Every
// sibling tool (task_output, memory TTL) clamps its model-supplied duration;
// SSH was the outlier. 1h is generous for large file transfers.
const maxSSHTimeoutSeconds = 3600

// clampSSHTimeoutSeconds bounds a model-supplied SSH timeout to [1, max].
func clampSSHTimeoutSeconds(seconds int) int {
	if seconds < 1 {
		return 1
	}
	if seconds > maxSSHTimeoutSeconds {
		return maxSSHTimeoutSeconds
	}
	return seconds
}

func sshExecutionTimeout(args map[string]any) time.Duration {
	if GetBoolDefault(args, "run_in_background", false) {
		return 0
	}
	seconds, ok := GetInt(args, "timeout")
	if !ok {
		return 0
	}
	return time.Duration(clampSSHTimeoutSeconds(seconds)) * time.Second
}

// NewSSHTool creates a new SSH tool.
func NewSSHTool() *SSHTool {
	return &SSHTool{
		sessionManager: ssh.NewSessionManager(),
		validator:      security.NewSSHValidator(),
		defaultTimeout: 30 * time.Second,
	}
}

// SetTaskManager sets the task manager for background execution.
func (t *SSHTool) SetTaskManager(manager *tasks.Manager) {
	t.taskManager = manager
}

// SetValidator sets a custom SSH validator.
func (t *SSHTool) SetValidator(validator *security.SSHValidator) {
	t.validator = validator
}

// GetSessionManager returns the session manager for cleanup.
func (t *SSHTool) GetSessionManager() *ssh.SessionManager {
	return t.sessionManager
}

func (t *SSHTool) Name() string {
	return "ssh"
}

func (t *SSHTool) Description() string {
	return `Execute commands on remote servers via SSH.

Features:
- Persistent sessions (reuses connections)
- OpenSSH config aliases, agents, certificates and ProxyJump
- File transfer (upload/download)
- Background execution for long commands
- Server host keys must already be trusted in known_hosts (verify the fingerprint with your SSH client first)

PARAMETERS:
- host (required): SSH server hostname or IP address
- port (optional): SSH port override (otherwise uses SSH config, then 22)
- user (optional): SSH username override (otherwise uses SSH config)
- command (optional): Command to execute on remote host
- remote_workdir (optional): Absolute POSIX working directory for this call. Commands fail if it cannot be entered. Relative remote transfer paths are resolved against it.
- action (optional): Action type - 'execute' (default), 'upload', 'download', 'list_sessions', 'close_session', 'workspace'
- workspace_id (required when using the saved alias): Call action="workspace", then pass its workspace_id, host and remote_workdir to execute or transfer. This verifies the saved destination even after resume.
- local_path (optional): Local file path for upload/download. Relative paths use the active local workspace.
- remote_path (optional): Remote file path for upload/download
- key_path (optional): Explicit SSH identity (otherwise uses OpenSSH configuration/agent)
- run_in_background (optional): Run command in background, returns task_id
- timeout (optional): Command timeout in seconds (default: 30)

EXAMPLES:
- Execute command: ssh(host="server.com", command="ls -la")
- With specific user: ssh(host="server.com", user="admin", command="df -h")
- Upload file: ssh(host="server.com", action="upload", local_path="/tmp/file", remote_path="/home/user/file")
- Download file: ssh(host="server.com", action="download", remote_path="/var/log/app.log", local_path="/tmp/app.log")
- List sessions: ssh(action="list_sessions")
- Close session: ssh(host="server.com", action="close_session")
- Background: ssh(host="server.com", command="./deploy.sh", run_in_background=true)

SECURITY:
- Blocked: fork bombs, rm -rf /, disk writes
- Blocked hosts: localhost, 127.0.0.1
- Uses key-based authentication by default`
}

func (t *SSHTool) Declaration() *genai.FunctionDeclaration {
	return &genai.FunctionDeclaration{
		Name:        t.Name(),
		Description: t.Description(),
		Parameters: &genai.Schema{
			Type: genai.TypeObject,
			Properties: map[string]*genai.Schema{
				"host": {
					Type:        genai.TypeString,
					Description: "SSH server hostname or IP address",
				},
				"port": {
					Type:        genai.TypeInteger,
					Description: "SSH port override (otherwise uses SSH config, then 22)",
				},
				"user": {
					Type:        genai.TypeString,
					Description: "SSH username override (otherwise uses SSH config)",
				},
				"command": {
					Type:        genai.TypeString,
					Description: "Command to execute on remote host",
				},
				"remote_workdir": {
					Type:        genai.TypeString,
					Description: "Absolute POSIX working directory for this call. Applies to commands and relative remote transfer paths.",
				},
				"workspace_id": {
					Type:        genai.TypeString,
					Description: "Saved SSH workspace ID returned by action=workspace. Use with the returned host and remote_workdir.",
				},
				"action": {
					Type:        genai.TypeString,
					Description: "Execute, transfer files, manage connections or show the saved workspace",
					Enum:        []string{"execute", "upload", "download", "list_sessions", "close_session", "workspace"},
				},
				"local_path": {
					Type:        genai.TypeString,
					Description: "Local file path for upload/download, relative to the active local workspace",
				},
				"remote_path": {
					Type:        genai.TypeString,
					Description: "Remote file path for upload/download",
				},
				"key_path": {
					Type:        genai.TypeString,
					Description: "Explicit SSH identity (otherwise uses SSH config and agent)",
				},
				"run_in_background": {
					Type:        genai.TypeBoolean,
					Description: "Run command in background, returns task_id",
				},
				"timeout": {
					Type:        genai.TypeInteger,
					Description: "Command timeout in seconds (default: 30)",
				},
			},
			Required: []string{}, // Host is required for command, transfer and close actions.
		},
	}
}

func (t *SSHTool) Validate(args map[string]any) error {
	action := GetStringDefault(args, "action", "execute")
	if err := validateSSHWorkspaceArgs(args, action); err != nil {
		return err
	}
	if _, supplied := args["remote_workdir"]; supplied {
		dir, ok := GetString(args, "remote_workdir")
		if !ok || !ssh.ValidWorkDir(dir) {
			return NewValidationError("remote_workdir", "must be an absolute POSIX path without line breaks")
		}
		if action == "list_sessions" || action == "close_session" || action == "workspace" {
			return NewValidationError("remote_workdir", "applies to commands and file transfers")
		}
	}

	if action == "list_sessions" || action == "workspace" {
		return nil
	}

	// All other actions require host
	host, ok := GetString(args, "host")
	if !ok || host == "" {
		return NewValidationError("host", "host is required")
	}

	if err := t.validateAlias(host); err != nil {
		return err
	}
	if port, ok := GetInt(args, "port"); ok && (port < 1 || port > 65535) {
		return NewValidationError("port", "must be between 1 and 65535")
	}

	// Validate user if present
	if user, ok := GetString(args, "user"); ok && user != "" {
		if result := t.validator.ValidateUser(user); !result.Valid {
			return NewValidationError("user", result.Reason)
		}
	}

	// Validate command if present
	if command, ok := GetString(args, "command"); ok && command != "" {
		if result := t.validator.ValidateCommand(command); !result.Valid {
			return NewValidationError("command", result.Reason)
		}
	}

	// Validate action-specific requirements
	switch action {
	case "execute":
		if command, ok := GetString(args, "command"); !ok || strings.TrimSpace(command) == "" {
			return NewValidationError("command", "command is required for execute action")
		}
	case "upload":
		if _, ok := GetString(args, "local_path"); !ok {
			return NewValidationError("local_path", "local_path is required for upload action")
		}
		if _, ok := GetString(args, "remote_path"); !ok {
			return NewValidationError("remote_path", "remote_path is required for upload action")
		}
	case "download":
		if _, ok := GetString(args, "remote_path"); !ok {
			return NewValidationError("remote_path", "remote_path is required for download action")
		}
		if _, ok := GetString(args, "local_path"); !ok {
			return NewValidationError("local_path", "local_path is required for download action")
		}
	}

	return nil
}

func (t *SSHTool) Execute(ctx context.Context, args map[string]any) (ToolResult, error) {
	if err := t.Validate(args); err != nil {
		return NewErrorResult(err.Error()), nil
	}
	action := GetStringDefault(args, "action", "execute")

	switch action {
	case "execute":
		return t.executeCommand(ctx, args)
	case "upload":
		return t.uploadFile(ctx, args)
	case "download":
		return t.downloadFile(ctx, args)
	case "list_sessions":
		return t.listSessions()
	case "workspace":
		return t.showWorkspace(), nil
	case "close_session":
		return t.closeSession(args)
	default:
		return NewErrorResult("unknown action: " + action), nil
	}
}

// buildConfig creates SSHConfig from args.
func (t *SSHTool) buildConfig(args map[string]any) *ssh.SSHConfig {
	config := &ssh.SSHConfig{SystemSSH: true, ConfigPath: t.sshConfigPath}

	if host, ok := GetString(args, "host"); ok {
		config.Host = host
	}
	if port, ok := GetInt(args, "port"); ok && port > 0 {
		config.Port = port
	}
	if user, ok := GetString(args, "user"); ok && user != "" {
		config.User = user
	}
	if keyPath, ok := GetString(args, "key_path"); ok && keyPath != "" {
		config.KeyPath = keyPath
	}
	if timeout, ok := GetInt(args, "timeout"); ok && timeout > 0 {
		config.Timeout = time.Duration(clampSSHTimeoutSeconds(timeout)) * time.Second
	} else {
		config.Timeout = t.defaultTimeout
	}

	return config
}

func (t *SSHTool) resolveConfig(ctx context.Context, args map[string]any) (*ssh.SSHConfig, error) {
	id, _ := GetString(args, "workspace_id")
	workspace := t.workspace()
	host, _ := GetString(args, "host")
	if id == "" {
		if workspace.Alias != "" && strings.EqualFold(host, workspace.Alias) {
			return nil, fmt.Errorf("SSH alias %q is bound to the saved workspace; call ssh with action=workspace and use its workspace_id, host and remote_workdir", workspace.Alias)
		}
		return t.resolveDestination(ctx, args)
	}
	dir, _ := GetString(args, "remote_workdir")
	if workspace.Alias == "" || host != workspace.Alias || dir != workspace.Dir || id != workspace.ID() {
		return nil, fmt.Errorf("SSH workspace changed or is unavailable; call ssh with action=workspace to inspect the current selection")
	}
	config, err := t.resolveDestination(ctx, args)
	if err != nil {
		return nil, err
	}
	host, user, port := config.Destination()
	if host != workspace.Host || user != workspace.User || port != workspace.Port {
		return nil, fmt.Errorf("SSH alias %q resolves to a different destination; review it and select the workspace again with /ssh-workspace", workspace.Alias)
	}
	if t.workspace() != workspace {
		return nil, fmt.Errorf("SSH workspace changed while resolving the destination; inspect the current selection and retry")
	}
	return config, nil
}

func (t *SSHTool) resolveDestination(ctx context.Context, args map[string]any) (*ssh.SSHConfig, error) {
	if t.configForCall != nil {
		return t.configForCall(ctx, args)
	}
	config, err := ssh.PrepareSystemConfig(ctx, t.buildConfig(args))
	if err != nil {
		return nil, err
	}
	host, user, _ := config.Destination()
	if result := t.validator.ValidateHost(host); !result.Valid {
		return nil, fmt.Errorf("resolved SSH destination: %s", result.Reason)
	}
	if result := t.validator.ValidateUser(user); !result.Valid {
		return nil, fmt.Errorf("resolved SSH username: %s", result.Reason)
	}
	return config, nil
}

func (t *SSHTool) executeCommand(ctx context.Context, args map[string]any) (ToolResult, error) {
	command, _ := GetString(args, "command")
	runInBackground := GetBoolDefault(args, "run_in_background", false)

	if runInBackground {
		return t.executeBackground(ctx, args, command)
	}

	config, err := t.resolveConfig(ctx, args)
	if err != nil {
		return NewErrorResult(err.Error()), nil
	}

	// Get or create session
	client, err := t.sessionManager.GetOrCreate(ctx, config)
	if err != nil {
		return NewErrorResult(fmt.Sprintf("could not connect to %s: %s (check host, credentials, and network)", config.Host, err)), nil
	}

	// Execute command
	logging.Info("executing SSH command", "host", config.Host, "command", command)
	output, exitCode, err := client.Execute(ctx, sshRemoteCommand(args, command))
	if err != nil {
		return NewErrorResult(fmt.Sprintf("SSH command failed on %s: %s", config.Host, err)), nil
	}

	// Truncate long output
	const maxLen = 30000
	if len(output) > maxLen {
		runes := []rune(output)
		totalLen := len(runes)
		if totalLen > maxLen {
			output = string(runes[:maxLen]) + fmt.Sprintf("\n... (output truncated: showing %d of %d characters)", maxLen, totalLen)
		}
	}

	if output == "" {
		output = "(no output)"
	}

	if exitCode != 0 {
		return ToolResult{
			Content: output,
			Error:   fmt.Sprintf("command exited with code %d", exitCode),
			Success: false,
		}, nil
	}

	return NewSuccessResultWithData(output, map[string]any{
		"host":      config.Host,
		"exit_code": exitCode,
	}), nil
}

func (t *SSHTool) executeBackground(ctx context.Context, args map[string]any, command string) (ToolResult, error) {
	if t.taskManager == nil {
		return NewErrorResult("background tasks not configured"), nil
	}

	config, err := t.resolveConfig(ctx, args)
	if err != nil {
		return NewErrorResult(err.Error()), nil
	}
	program, sshArgs, cleanup, err := ssh.SystemCommand(config, sshRemoteCommand(args, command))
	if err != nil {
		return NewErrorResult(err.Error()), nil
	}

	// Detach from the caller's context so the task survives the tool call —
	// the executor cancels the per-tool ctx the moment this result returns,
	// which killed the just-started ssh seconds after "Started background SSH
	// task" (the long-deferred ssh-background ctx bug; bash's Start path has
	// carried the same WithoutCancel detach since it was written).
	// task_stop / /tasks stop still work: the task owns its own cancelFunc.
	bgCtx := context.WithoutCancel(ctx)
	taskID, err := t.taskManager.StartWithArgsEnvironment(bgCtx, program, sshArgs, config.SystemEnvironment())
	if err != nil {
		cleanup()
		return NewErrorResult(fmt.Sprintf("failed to start background task: %s", err)), nil
	}
	if task, ok := t.taskManager.Get(taskID); ok {
		go func() { <-task.Done(); cleanup() }()
	} else {
		cleanup()
	}

	return NewSuccessResultWithData(
		fmt.Sprintf("Started background SSH task: %s\nHost: %s\nCommand: %s\nUse task_output tool with task_id=\"%s\" to check status.",
			taskID, config.Host, command, taskID),
		map[string]any{
			"task_id":    taskID,
			"background": true,
			"host":       config.Host,
		},
	), nil
}

func (t *SSHTool) uploadFile(ctx context.Context, args map[string]any) (ToolResult, error) {
	localPath, _ := GetString(args, "local_path")
	localPath, err := resolveSSHLocalPath(ctx, localPath)
	if err != nil {
		return NewErrorResult(err.Error()), nil
	}
	remotePath := sshRemotePath(args)
	config, err := t.resolveConfig(ctx, args)
	if err != nil {
		return NewErrorResult(err.Error()), nil
	}

	// Get or create session
	client, err := t.sessionManager.GetOrCreate(ctx, config)
	if err != nil {
		return NewErrorResult(fmt.Sprintf("could not connect to %s: %s (check host, credentials, and network)", config.Host, err)), nil
	}

	// Upload file
	logging.Info("uploading file via SSH", "local", localPath, "remote", remotePath, "host", config.Host)
	notice, err := client.UploadWithNotice(ctx, localPath, remotePath)
	if err != nil {
		return NewErrorResult(fmt.Sprintf("upload to %s failed: %s (check remote path permissions)", config.Host, err)), nil
	}

	message := fmt.Sprintf("File uploaded successfully: %s -> %s@%s:%s",
		localPath, sshDisplayUser(config), config.Host, remotePath)
	if notice != "" {
		message += "\n" + notice
	}
	return NewSuccessResult(message), nil
}

func (t *SSHTool) downloadFile(ctx context.Context, args map[string]any) (ToolResult, error) {
	remotePath := sshRemotePath(args)
	localPath, _ := GetString(args, "local_path")
	localPath, err := resolveSSHLocalPath(ctx, localPath)
	if err != nil {
		return NewErrorResult(err.Error()), nil
	}
	if err := security.IsBlockedWritePath(localPath); err != nil {
		return NewErrorResult(err.Error()), nil
	}
	config, err := t.resolveConfig(ctx, args)
	if err != nil {
		return NewErrorResult(err.Error()), nil
	}

	// Get or create session
	client, err := t.sessionManager.GetOrCreate(ctx, config)
	if err != nil {
		return NewErrorResult(fmt.Sprintf("could not connect to %s: %s (check host, credentials, and network)", config.Host, err)), nil
	}

	// Download file
	logging.Info("downloading file via SSH", "remote", remotePath, "local", localPath, "host", config.Host)
	err = client.Download(ctx, remotePath, localPath)
	committed := errors.Is(err, fileutil.ErrAtomicWriteCommitUncertain)
	if err != nil && !committed {
		return NewErrorResult(fmt.Sprintf("download from %s failed: %s (check remote path exists)", config.Host, err)), nil
	}

	content := fmt.Sprintf("File downloaded successfully: %s@%s:%s -> %s", sshDisplayUser(config), config.Host, remotePath, localPath)
	if committed {
		content += "\nThe local file was replaced, but the filesystem could not confirm directory durability."
	}
	return NewSuccessResultWithData(content, map[string]any{"written_paths": []string{localPath}}), nil
}

func sshDisplayUser(cfg *ssh.SSHConfig) string { _, user, _ := cfg.Destination(); return user }

func sshRemoteCommand(args map[string]any, command string) string {
	dir, _ := GetString(args, "remote_workdir")
	return ssh.CommandInDirectory(dir, command)
}

func sshRemotePath(args map[string]any) string {
	remote, _ := GetString(args, "remote_path")
	dir, _ := GetString(args, "remote_workdir")
	if remote == "" || dir == "" || strings.HasPrefix(remote, "/") {
		return remote
	}
	if strings.HasSuffix(dir, "/") {
		return dir + remote
	}
	return dir + "/" + remote
}

func (t *SSHTool) listSessions() (ToolResult, error) {
	sessions := t.sessionManager.List()

	if len(sessions) == 0 {
		return NewSuccessResult("No active SSH sessions."), nil
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Active SSH sessions (%d):\n\n", len(sessions))

	for _, s := range sessions {
		status := "connected"
		if !s.Connected {
			status = "disconnected"
		}
		fmt.Fprintf(&sb, "  - %s [%s] (idle: %s)\n", s.Key, status, s.IdleTime.Round(time.Second))
	}

	return NewSuccessResult(sb.String()), nil
}

func (t *SSHTool) closeSession(args map[string]any) (ToolResult, error) {
	host, _ := GetString(args, "host")
	port := GetIntDefault(args, "port", 0)
	user := GetStringDefault(args, "user", "")
	for _, session := range t.sessionManager.List() {
		if session.Host == host && (port == 0 || session.Port == port) && (user == "" || session.User == user) {
			if err := t.sessionManager.Close(session.Key); err != nil {
				return NewErrorResult(err.Error()), nil
			}
			return NewSuccessResult(fmt.Sprintf("Session closed: %s", session.Key)), nil
		}
	}
	return NewErrorResult("no matching SSH session"), nil
}

// Cleanup closes all SSH sessions. Should be called on application shutdown.
func (t *SSHTool) Cleanup() {
	if t.sessionManager != nil {
		t.sessionManager.Stop()
	}
}

// resolveSSHLocalPath validates the same absolute path passed to SFTP.
func resolveSSHLocalPath(ctx context.Context, localPath string) (string, error) {
	if localPath == "" {
		return "", fmt.Errorf("local_path is empty")
	}
	if strings.HasPrefix(localPath, "~/") {
		// Same source as security.SecretPaths, so ~/.ssh is always denied.
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve SSH local home directory: %w", err)
		}
		localPath = filepath.Join(home, localPath[2:])
	} else if workDir, _ := ctx.Value(sshWorkDirKey{}).(string); workDir != "" && !filepath.IsAbs(localPath) {
		if filepath.VolumeName(localPath) != "" {
			return "", fmt.Errorf("a drive-relative SSH local path has no workspace base")
		}
		localPath = filepath.Join(workDir, localPath)
	}
	abs, err := filepath.Abs(localPath)
	if err != nil {
		return "", fmt.Errorf("invalid local path: %w", err)
	}
	blocked := []string{"/etc/", "/var/", "/usr/", "/sys/", "/proc/"}
	for _, prefix := range blocked {
		if strings.HasPrefix(abs, prefix) {
			return "", fmt.Errorf("local path %s is in a restricted system directory", abs)
		}
	}
	if security.IsSecretPath(abs) {
		return "", fmt.Errorf("local path is a credential location; copy the file into the workspace")
	}
	resolved, err := security.NewPathValidator(nil, true).Validate(abs)
	if err != nil {
		return "", err
	}
	// A symlink must not reach what the literal path cannot. /var is left out:
	// macOS temp directories and some Linux homes resolve below it.
	for _, prefix := range []string{"/etc/", "/private/etc/", "/usr/", "/sys/", "/proc/"} {
		if strings.HasPrefix(resolved, prefix) {
			return "", fmt.Errorf("local path %s is in a restricted system directory", resolved)
		}
	}
	return resolved, nil
}
