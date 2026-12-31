package ssh

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/user"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gokin/internal/fileutil"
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
	_, err := c.UploadWithNotice(ctx, localPath, remotePath)
	return err
}

// UploadWithNotice is Upload that also reports what the server did not allow
// for a delivered file (atomic replacement, permissions). Empty when nothing.
func (c *SSHClient) UploadWithNotice(ctx context.Context, localPath, remotePath string) (string, error) {
	if err := c.Connect(ctx); err != nil {
		return "", err
	}

	// Create SFTP client
	sftpClient, cleanup, err := c.newSFTP(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to create SFTP client: %w", err)
	}
	defer cleanup()

	// Open local file
	localFile, err := os.Open(expandPath(localPath))
	if err != nil {
		return "", fmt.Errorf("failed to open local file: %w", err)
	}
	defer localFile.Close()

	localInfo, err := localFile.Stat()
	if err != nil {
		return "", fmt.Errorf("failed to stat local file: %w", err)
	}
	if !localInfo.Mode().IsRegular() {
		return "", fmt.Errorf("local upload source must be a regular file")
	}
	notice, err := uploadSFTPFile(ctx, sftpClient, remotePath, localFile, localInfo.Size(), localInfo.Mode().Perm())
	if err != nil {
		return "", err
	}
	c.lastUseNano.Store(time.Now().UnixNano())
	logging.Info("file uploaded", "local", localPath, "remote", remotePath)
	if notice != "" {
		logging.Warn("remote upload was limited by the server", "remote", remotePath, "notice", notice)
	}
	return notice, nil
}

const sftpPosixRename = "posix-rename@openssh.com"

const (
	uploadModeNotice    = "The server did not apply the local file permissions; check the remote file's mode."
	uploadInPlaceNotice = "The existing remote file was rewritten in place, not replaced atomically, because the server does not allow its owner or permissions to be carried over to a new file."
)

// errReplaceLosesMetadata means that replacing the existing file would change
// its owner or mode. It is returned before any source byte is read.
var errReplaceLosesMetadata = errors.New("server cannot carry over the remote file's owner or permissions")

// uploadSFTPFile publishes size bytes of source at remotePath. The notice
// reports what the server did not allow for a delivered file.
func uploadSFTPFile(
	ctx context.Context, client *sftp.Client, remotePath string, source io.Reader, size int64, perm os.FileMode,
) (notice string, err error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	remotePath, existing, err := regularUploadTarget(client, remotePath)
	if err != nil {
		return "", fmt.Errorf("inspect remote upload target: %w", err)
	}
	// A source that is still growing is sent as a snapshot of its initial size.
	source = io.LimitReader(source, size)
	notice, err = replaceSFTPFile(ctx, client, remotePath, existing, source, size, perm)
	// Compared exactly: joined with a cleanup failure it stays a hard error.
	if err == errReplaceLosesMetadata {
		return overwriteSFTPFile(ctx, client, remotePath, source, size, perm)
	}
	return notice, err
}

// overwriteSFTPFile rewrites an existing file through its own inode, keeping
// its owner, group and hard links.
func overwriteSFTPFile(
	ctx context.Context, client *sftp.Client, remotePath string, source io.Reader, size int64, perm os.FileMode,
) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	file, err := client.OpenFile(remotePath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return "", fmt.Errorf("open existing remote file: %w", err)
	}
	notice := uploadInPlaceNotice
	// Only the owner may change the mode; the content is still deliverable.
	if err := file.Chmod(perm.Perm()); err != nil {
		notice += " " + uploadModeNotice
	}
	err = copyUpload(file, source, size)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", fmt.Errorf("rewrite existing remote file in place (its content may be incomplete): %w", err)
	}
	return notice, nil
}

func copyUpload(file *sftp.File, source io.Reader, size int64) error {
	// File.ReadFrom treats an unexpected EOF from the source as a normal
	// end of stream. Copy through Write so that source failures abort upload.
	written, err := io.Copy(struct{ io.Writer }{file}, source)
	if err != nil {
		return err
	}
	if written != size {
		return fmt.Errorf("local file size changed during upload: expected %d bytes, sent %d", size, written)
	}
	return nil
}

func isSFTPUnsupported(err error) bool {
	var status *sftp.StatusError
	return errors.As(err, &status) && status.FxCode() == sftp.ErrSSHFxOpUnsupported
}

// keepUploadOwner gives the staged file the owner and group of the file it
// is going to replace.
func keepUploadOwner(client *sftp.Client, file *sftp.File, staged string, existing os.FileInfo) error {
	info, err := client.Lstat(staged)
	if err != nil {
		return fmt.Errorf("inspect temporary remote file: %w", err)
	}
	want, wantOK := existing.Sys().(*sftp.FileStat)
	got, gotOK := info.Sys().(*sftp.FileStat)
	if !wantOK || !gotOK || (want.UID == got.UID && want.GID == got.GID) {
		return nil
	}
	err = file.Chown(int(want.UID), int(want.GID))
	if errors.Is(err, os.ErrPermission) || isSFTPUnsupported(err) {
		return errReplaceLosesMetadata
	}
	if err != nil {
		return fmt.Errorf("keep owner of the existing remote file: %w", err)
	}
	return nil
}

func replaceSFTPFile(
	ctx context.Context, client *sftp.Client, remotePath string, existing os.FileInfo,
	source io.Reader, size int64, perm os.FileMode,
) (notice string, err error) {
	version, _ := client.HasExtension(sftpPosixRename)
	if existing != nil && version != "1" {
		return "", fmt.Errorf("server does not support atomically replacing the existing remote file (%s version 1 required)", sftpPosixRename)
	}
	dir, name := path.Split(remotePath)
	if name == "" {
		return "", fmt.Errorf("remote upload needs a filename")
	}
	staged := dir + ".gokin-upload-" + rand.Text()
	file, err := client.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return "", fmt.Errorf("create temporary remote file: %w", err)
	}
	closed, published := false, false
	defer func() {
		if !closed {
			_ = file.Close()
		}
		if !published {
			if removeErr := client.Remove(staged); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				err = errors.Join(err, fmt.Errorf("could not confirm cleanup of temporary remote file %q: %w", staged, removeErr))
			}
		}
	}()
	if err := file.Chmod(0600); err != nil {
		if !isSFTPUnsupported(err) {
			return "", fmt.Errorf("set private permissions on temporary remote file: %w", err)
		}
		if existing != nil {
			return "", errReplaceLosesMetadata
		}
		notice = uploadModeNotice
	}
	if existing != nil {
		if err := keepUploadOwner(client, file, staged, existing); err != nil {
			return "", err
		}
	}
	if err := copyUpload(file, source, size); err != nil {
		return "", fmt.Errorf("write temporary remote file: %w", err)
	}
	// After the owner: chown may clear mode bits.
	if notice == "" {
		if err := file.Chmod(perm.Perm()); err != nil {
			return "", fmt.Errorf("set remote file permissions: %w", err)
		}
	}
	if version, _ := client.HasExtension("fsync@openssh.com"); version == "1" {
		if err := file.Sync(); err != nil {
			return "", fmt.Errorf("sync temporary remote file: %w", err)
		}
	}
	err = file.Close()
	closed = true
	if err != nil {
		return "", fmt.Errorf("close temporary remote file: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	rename := client.Rename
	if version == "1" {
		rename = client.PosixRename
	}
	if err := rename(staged, remotePath); err != nil {
		var status *sftp.StatusError
		if errors.As(err, &status) || errors.Is(err, os.ErrPermission) ||
			errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrExist) {
			return "", fmt.Errorf("publish remote upload: %w", err)
		}
		return "", fmt.Errorf("remote upload replacement was not confirmed; inspect the destination before retrying: %w", err)
	}
	published = true
	return notice, nil
}

// regularUploadTarget resolves the destination; the info is nil when it does not exist.
func regularUploadTarget(client *sftp.Client, remotePath string) (string, os.FileInfo, error) {
	info, err := client.Lstat(remotePath)
	if errors.Is(err, os.ErrNotExist) {
		return remotePath, nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		remotePath, err = client.RealPath(remotePath)
		if err != nil {
			return "", nil, err
		}
		info, err = client.Lstat(remotePath)
		if err != nil {
			return "", nil, err
		}
	}
	if !info.Mode().IsRegular() {
		return "", nil, fmt.Errorf("destination must be a regular file")
	}
	return remotePath, info, nil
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

	localPath = expandPath(localPath)
	err = downloadSFTPFile(ctx, sftpClient, remotePath, localPath)
	if err == nil || errors.Is(err, fileutil.ErrAtomicWriteCommitUncertain) {
		c.lastUseNano.Store(time.Now().UnixNano())
		logging.Info("file downloaded", "remote", remotePath, "local", localPath)
	}
	return err
}

func downloadSFTPFile(ctx context.Context, sftpClient *sftp.Client, remotePath, localPath string) error {
	localPath, err := regularDownloadTarget(localPath)
	if err != nil {
		return fmt.Errorf("inspect local download target: %w", err)
	}
	remoteFile, err := sftpClient.Open(remotePath)
	if err != nil {
		return fmt.Errorf("failed to open remote file: %w", err)
	}
	defer remoteFile.Close()

	remoteInfo, err := remoteFile.Stat()
	if err != nil {
		return fmt.Errorf("failed to stat remote file: %w", err)
	}

	return fileutil.AtomicWriteStream(ctx, localPath, remoteInfo.Mode().Perm(), func(target io.Writer) error {
		size, err := io.Copy(target, remoteFile)
		if err != nil {
			return err
		}
		// More bytes than the initial size are fine: active logs grow while
		// they are read, and /proc files report size 0.
		if size < remoteInfo.Size() {
			return fmt.Errorf("remote file size changed during download: expected %d bytes, received %d", remoteInfo.Size(), size)
		}
		return nil
	})
}

func regularDownloadTarget(path string) (string, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return path, nil
	}
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		path, err = filepath.EvalSymlinks(path)
		if err != nil {
			return "", err
		}
		info, err = os.Stat(path)
		if err != nil {
			return "", err
		}
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("destination must be a regular file")
	}
	return path, nil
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
