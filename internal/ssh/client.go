package ssh

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gokin/internal/logging"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// SSHConfig holds connection configuration.
type SSHConfig struct {
	Host           string
	Port           int
	User           string
	KeyPath        string
	KeyPassphrase  string
	Password       string // Fallback if no key
	Timeout        time.Duration
	KnownHostsPath string
	// SystemSSH delegates config, agent and jump-host support to OpenSSH.
	// Zero-valued Port/User/KeyPath then inherit the user's SSH configuration.
	SystemSSH  bool
	ConfigPath string // optional explicit trusted SSH config; never model-supplied
	system     *systemSettings
}

// DefaultSSHConfig returns a configuration with sensible defaults.
func DefaultSSHConfig() *SSHConfig {
	currentUser, _ := user.Current()
	username := "root"
	homeDir := ""
	if currentUser != nil {
		username = currentUser.Username
		homeDir = currentUser.HomeDir
	}

	return &SSHConfig{
		Port:           22,
		User:           username,
		KeyPath:        filepath.Join(homeDir, ".ssh", "id_rsa"),
		Timeout:        30 * time.Second,
		KnownHostsPath: filepath.Join(homeDir, ".ssh", "known_hosts"),
	}
}

// SSHClient manages SSH connections.
type SSHClient struct {
	config           *SSHConfig
	conn             *ssh.Client
	native           *systemClient
	retired          bool
	mu               sync.Mutex
	lastUseNano      atomic.Int64 // Unix nano, accessed without mu
	latestResolution uint64       // guarded by the owning SessionManager mutex
}

// NewSSHClient creates a new SSH client.
func NewSSHClient(config *SSHConfig) *SSHClient {
	snapshot := *config
	c := &SSHClient{config: &snapshot}
	if snapshot.system != nil {
		c.latestResolution = snapshot.system.resolution
	}
	c.lastUseNano.Store(time.Now().UnixNano())
	return c
}

// Connect establishes SSH connection.
func (c *SSHClient) Connect(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.retired {
		return fmt.Errorf("SSH session was closed or replaced")
	}
	if c.config.SystemSSH {
		if c.native != nil && c.native.alive() {
			return nil
		}
		if c.native != nil {
			c.native.close()
			c.native = nil
		}
		var err error
		c.native, err = connectSystem(ctx, c.config)
		if err == nil {
			c.lastUseNano.Store(time.Now().UnixNano())
		}
		return err
	}

	if c.conn != nil {
		// Check if connection is still alive
		_, _, err := c.conn.SendRequest("keepalive@openssh.com", true, nil)
		if err == nil {
			c.lastUseNano.Store(time.Now().UnixNano())
			return nil // Connection still good
		}
		// Connection dead, close and reconnect
		_ = c.conn.Close()
		c.conn = nil
	}

	// Build SSH client config
	sshConfig, err := c.buildSSHConfig()
	if err != nil {
		return fmt.Errorf("failed to build SSH config: %w", err)
	}

	// ClientConfig.Timeout is only honored by ssh.Dial, not NewClientConn.
	// Bound both the TCP dial and handshake, and close the socket on explicit
	// cancellation so a peer that never sends its SSH banner cannot pin us.
	connectCtx := ctx
	if c.config.Timeout > 0 {
		var cancel context.CancelFunc
		connectCtx, cancel = context.WithTimeout(ctx, c.config.Timeout)
		defer cancel()
	}

	// Dial with timeout
	addr := net.JoinHostPort(c.config.Host, fmt.Sprint(c.config.Port))
	logging.Info("connecting to SSH", "addr", addr, "user", c.config.User)

	// Create connection with context deadline
	var conn net.Conn
	dialer := &net.Dialer{Timeout: c.config.Timeout}

	conn, err = dialer.DialContext(connectCtx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("failed to connect to %s: %w", addr, err)
	}

	watchDone := make(chan struct{})
	stopWatch := context.AfterFunc(connectCtx, func() {
		_ = conn.Close()
		close(watchDone)
	})
	// Perform SSH handshake. Join a fired cancellation callback before publishing
	// the connection, so it cannot close a successfully pooled client later.
	sshConn, chans, reqs, err := ssh.NewClientConn(conn, addr, sshConfig)
	if !stopWatch() {
		<-watchDone
	}
	if connectCtx.Err() != nil {
		_ = conn.Close()
		return fmt.Errorf("SSH handshake failed: %w", connectCtx.Err())
	}
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("SSH handshake failed: %w", err)
	}

	c.conn = ssh.NewClient(sshConn, chans, reqs)
	c.lastUseNano.Store(time.Now().UnixNano())

	logging.Info("SSH connection established", "host", c.config.Host)
	return nil
}

// buildSSHConfig creates the ssh.ClientConfig.
func (c *SSHClient) buildSSHConfig() (*ssh.ClientConfig, error) {
	var authMethods []ssh.AuthMethod

	// Try key-based authentication first
	if c.config.KeyPath != "" {
		keyPath := expandPath(c.config.KeyPath)
		if _, err := os.Stat(keyPath); err == nil {
			key, err := os.ReadFile(keyPath)
			if err != nil {
				logging.Warn("failed to read SSH key", "path", keyPath, "error", err)
			} else {
				var signer ssh.Signer
				if c.config.KeyPassphrase != "" {
					signer, err = ssh.ParsePrivateKeyWithPassphrase(key, []byte(c.config.KeyPassphrase))
				} else {
					signer, err = ssh.ParsePrivateKey(key)
				}
				if err != nil {
					logging.Warn("failed to parse SSH key", "path", keyPath, "error", err)
				} else {
					authMethods = append(authMethods, ssh.PublicKeys(signer))
				}
			}
		}
	}

	// Try other common key files
	if len(authMethods) == 0 {
		for _, keyFile := range []string{"id_ed25519", "id_ecdsa", "id_rsa"} {
			keyPath := expandPath(filepath.Join("~/.ssh", keyFile))
			if key, err := os.ReadFile(keyPath); err == nil {
				if signer, err := ssh.ParsePrivateKey(key); err == nil {
					authMethods = append(authMethods, ssh.PublicKeys(signer))
					break
				}
			}
		}
	}

	// Fallback to password authentication
	if c.config.Password != "" {
		authMethods = append(authMethods, ssh.Password(c.config.Password))
	}

	if len(authMethods) == 0 {
		return nil, fmt.Errorf("no authentication method available")
	}

	// Host key callback - use known_hosts file for host key verification
	hostKeyCallback, err := c.buildHostKeyCallback()
	if err != nil {
		return nil, fmt.Errorf("failed to build host key callback: %w", err)
	}

	return &ssh.ClientConfig{
		User:            c.config.User,
		Auth:            authMethods,
		HostKeyCallback: hostKeyCallback,
		Timeout:         c.config.Timeout,
	}, nil
}

// buildHostKeyCallback requires a readable known_hosts file. An unavailable or
// malformed trust store must never silently disable server authentication.
func (c *SSHClient) buildHostKeyCallback() (ssh.HostKeyCallback, error) {
	if strings.TrimSpace(c.config.KnownHostsPath) == "" {
		return nil, fmt.Errorf("known_hosts path is required for SSH host key verification")
	}
	khPath := expandPath(c.config.KnownHostsPath)
	callback, err := knownhosts.New(khPath)
	if err != nil {
		return nil, fmt.Errorf("cannot load known_hosts %q: %w; verify the server fingerprint and add its key before connecting", khPath, err)
	}
	return callback, nil
}

// maxCapturedOutputBytes bounds how much of a remote command's stdout/stderr
// is buffered in-process. A remote command — attacker-influenced, misconfigured,
// or simply noisier than expected (a big log tail, a runaway process, a
// hostile/compromised SSH server deliberately streaming gigabytes) — could
// otherwise grow the capture buffer without bound: tools/ssh.go's 30000-rune
// display truncation only runs AFTER Execute returns the fully-materialized
// string, so it never bounded the in-flight buffering. Set well above that
// 30000-char display cap so ordinary command output is never affected.
const maxCapturedOutputBytes = 8 << 20 // 8MB

// cappedWriter caps the total bytes accumulated into buf. Writes past the
// limit are silently discarded — reporting the FULL length as written (never
// an error) so a capped stdout/stderr can't make the SSH session treat the
// write as failed and abort the remote command early; only the local capture
// stops growing.
type cappedWriter struct {
	buf   strings.Builder
	limit int
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	remaining := w.limit - w.buf.Len()
	if remaining <= 0 {
		return len(p), nil
	}
	if len(p) > remaining {
		w.buf.WriteString(string(p[:remaining]))
		return len(p), nil
	}
	return w.buf.Write(p)
}

func (w *cappedWriter) String() string { return w.buf.String() }
func (w *cappedWriter) Len() int       { return w.buf.Len() }

// Execute runs a command on the remote host.
func (c *SSHClient) Execute(ctx context.Context, command string) (string, int, error) {
	if err := c.Connect(ctx); err != nil {
		return "", -1, err
	}

	c.mu.Lock()
	conn := c.conn
	native := c.native
	c.mu.Unlock()
	if native != nil {
		output, code, err := native.execute(ctx, command)
		c.lastUseNano.Store(time.Now().UnixNano())
		return output, code, err
	}
	if conn == nil {
		return "", -1, fmt.Errorf("SSH connection is closed")
	}

	session, err := conn.NewSession()
	if err != nil {
		return "", -1, fmt.Errorf("failed to create session: %w", err)
	}
	defer session.Close()

	// Set up output capture, bounded so a remote command that streams far
	// more output than expected can't grow this process's memory unbounded.
	stdout := &cappedWriter{limit: maxCapturedOutputBytes}
	stderr := &cappedWriter{limit: maxCapturedOutputBytes}
	session.Stdout = stdout
	session.Stderr = stderr

	// Run command with context cancellation support
	done := make(chan error, 1)
	go func() {
		done <- session.Run(command)
	}()

	select {
	case <-ctx.Done():
		session.Signal(ssh.SIGKILL)
		return "", -1, ctx.Err()
	case err := <-done:
		c.lastUseNano.Store(time.Now().UnixNano())
		output := stdout.String()
		if stderr.Len() > 0 {
			if output != "" {
				output += "\nSTDERR:\n"
			}
			output += stderr.String()
		}

		exitCode := 0
		if err != nil {
			if exitErr, ok := err.(*ssh.ExitError); ok {
				exitCode = exitErr.ExitStatus()
			} else {
				return output, -1, fmt.Errorf("command failed: %w", err)
			}
		}

		return output, exitCode, nil
	}
}

func (c *SSHClient) newSFTP(ctx context.Context) (*sftp.Client, func(), error) {
	c.mu.Lock()
	conn, native := c.conn, c.native
	c.mu.Unlock()
	if native != nil {
		return native.sftp(ctx)
	}
	if conn == nil {
		return nil, nil, fmt.Errorf("SSH connection is closed")
	}
	// Closing the Go session also bounds subsystem negotiation and transfers,
	// which sftp.NewClient by itself cannot cancel.
	session, err := conn.NewSession()
	if err != nil {
		return nil, nil, err
	}
	stop := context.AfterFunc(ctx, func() { session.Close() })
	cleanup := func() { stop(); session.Close() }
	input, err := session.StdinPipe()
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	output, err := session.StdoutPipe()
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	if err := session.RequestSubsystem("sftp"); err != nil {
		cleanup()
		return nil, nil, err
	}
	client, err := sftp.NewClientPipe(output, input)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	return client, func() { cleanup(); client.Close() }, nil
}

// Upload copies a local file to remote host via SFTP.
func (c *SSHClient) Upload(ctx context.Context, localPath, remotePath string) error {
	if err := c.Connect(ctx); err != nil {
		return err
	}

	// Create SFTP client
	sftpClient, cleanup, err := c.newSFTP(ctx)
	if err != nil {
		return fmt.Errorf("failed to create SFTP client: %w", err)
	}
	defer cleanup()

	// Open local file
	localFile, err := os.Open(expandPath(localPath))
	if err != nil {
		return fmt.Errorf("failed to open local file: %w", err)
	}
	defer localFile.Close()

	// Get local file info for permissions
	localInfo, err := localFile.Stat()
	if err != nil {
		return fmt.Errorf("failed to stat local file: %w", err)
	}

	// Create remote file
	remoteFile, err := sftpClient.Create(remotePath)
	if err != nil {
		return fmt.Errorf("failed to create remote file: %w", err)
	}
	defer remoteFile.Close()

	// Copy content
	_, err = io.Copy(remoteFile, localFile)
	if err != nil {
		return fmt.Errorf("failed to copy file: %w", err)
	}

	// Set permissions
	if err := sftpClient.Chmod(remotePath, localInfo.Mode()); err != nil {
		logging.Warn("failed to set remote file permissions", "error", err)
	}

	c.lastUseNano.Store(time.Now().UnixNano())
	logging.Info("file uploaded", "local", localPath, "remote", remotePath)
	return nil
}

// Download copies a remote file to local host via SFTP.
func (c *SSHClient) Download(ctx context.Context, remotePath, localPath string) error {
	if err := c.Connect(ctx); err != nil {
		return err
	}

	// Create SFTP client
	sftpClient, cleanup, err := c.newSFTP(ctx)
	if err != nil {
		return fmt.Errorf("failed to create SFTP client: %w", err)
	}
	defer cleanup()

	// Open remote file
	remoteFile, err := sftpClient.Open(remotePath)
	if err != nil {
		return fmt.Errorf("failed to open remote file: %w", err)
	}
	defer remoteFile.Close()

	// Get remote file info
	remoteInfo, err := remoteFile.Stat()
	if err != nil {
		return fmt.Errorf("failed to stat remote file: %w", err)
	}

	// Create local file
	localFile, err := os.Create(expandPath(localPath))
	if err != nil {
		return fmt.Errorf("failed to create local file: %w", err)
	}
	defer localFile.Close()

	// Copy content
	_, err = io.Copy(localFile, remoteFile)
	if err != nil {
		return fmt.Errorf("failed to copy file: %w", err)
	}

	// Set permissions
	if err := os.Chmod(localPath, remoteInfo.Mode()); err != nil {
		logging.Warn("failed to set local file permissions", "error", err)
	}

	c.lastUseNano.Store(time.Now().UnixNano())
	logging.Info("file downloaded", "remote", remotePath, "local", localPath)
	return nil
}

// Close closes the SSH connection.
func (c *SSHClient) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closeLocked()
}

// retire closes a pooled client permanently. Another operation may still
// have a pointer to it after the pool switches to a new configuration.
func (c *SSHClient) retire() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.retired = true
	return c.closeLocked()
}

func (c *SSHClient) closeLocked() error {
	if c.native != nil {
		err := c.native.close()
		c.native = nil
		return err
	}

	if c.conn != nil {
		err := c.conn.Close()
		c.conn = nil
		return err
	}
	return nil
}

// IsConnected checks if connection is alive.
func (c *SSHClient) IsConnected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.native != nil {
		return c.native.done != nil && c.native.alive()
	}

	if c.conn == nil {
		return false
	}

	// Send keepalive request to check connection
	_, _, err := c.conn.SendRequest("keepalive@openssh.com", true, nil)
	return err == nil
}

// LastUse returns the time of last activity.
func (c *SSHClient) LastUse() time.Time {
	return time.Unix(0, c.lastUseNano.Load())
}

// SessionKey returns a unique key for this session.
func (c *SSHClient) SessionKey() string {
	_, user, port := c.config.Destination()
	return fmt.Sprintf("%s@%s:%d", user, c.config.Host, port)
}

// CommandInDirectory starts a POSIX command in dir. A failed cd stops the
// whole command, including any later shell statements.
func CommandInDirectory(dir, command string) string {
	if dir == "" {
		return command
	}
	quoted := "'" + strings.ReplaceAll(dir, "'", "'\\''") + "'"
	return "cd " + quoted + " || exit $?\n" + command
}

// expandPath expands ~ to home directory.
func expandPath(path string) string {
	if strings.HasPrefix(path, "~/") {
		if usr, err := user.Current(); err == nil {
			return filepath.Join(usr.HomeDir, path[2:])
		}
	}
	return path
}
