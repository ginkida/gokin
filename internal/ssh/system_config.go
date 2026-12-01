package ssh

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"gokin/internal/fileutil"
	"gokin/internal/gitexec"
)

type systemSettings struct {
	program, policy, fingerprint string
	host, user                   string
	port                         int
	environment                  []string
	resolution                   uint64
}

var sshConfigResolution atomic.Uint64

// ValidHost accepts aliases, DNS names and literal IPv4/IPv6 addresses. It
// excludes shell syntax because OpenSSH config may substitute %h/%n in a
// user-authored ProxyCommand or Match exec, even when ssh itself uses argv.
func ValidHost(host string) bool {
	if len(host) == 0 || len(host) > 255 || host[0] == '-' {
		return false
	}
	if net.ParseIP(host) != nil {
		return true
	}
	for _, r := range host {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

func newSystemCommand(ctx context.Context, program string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, program, args...)
	gitexec.KillProcessGroupOnCancel(cmd)
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

// Unix launch metadata retains native configuration parsing. The private
// launcher supplies mandatory CLI flags to the target and every ProxyJump.
// Windows currently retains its configuration-file policy implementation.
func systemPolicy(cfg *SSHConfig, program string) (string, error) {
	if runtime.GOOS != "windows" {
		if cfg.ConfigPath != "" {
			info, err := os.Stat(cfg.ConfigPath)
			if err != nil || !info.Mode().IsRegular() {
				return "", fmt.Errorf("explicit SSH config file is unavailable")
			}
		}
		data, err := json.Marshal(systemLaunchSpec{Program: program, Config: cfg.ConfigPath})
		return string(data), err
	}
	policy := "Host *\n  StrictHostKeyChecking yes\n  BatchMode yes\n  ClearAllForwardings yes\n  ForwardAgent no\n  ForwardX11 no\n  ForwardX11Trusted no\n  PermitLocalCommand no\n  RemoteCommand none\n  RequestTTY no\n  ForkAfterAuthentication no\n  ControlMaster no\n  ControlPath none\n  ControlPersist no\n  ServerAliveInterval 15\n  ServerAliveCountMax 2\n"
	var sources []string
	if cfg.ConfigPath != "" {
		sources = []string{cfg.ConfigPath}
	} else {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("cannot resolve SSH home directory")
		}
		sources = []string{filepath.Join(home, ".ssh", "config")}
		if runtime.GOOS == "windows" {
			if data := os.Getenv("PROGRAMDATA"); data != "" {
				sources = append(sources, filepath.Join(data, "ssh", "ssh_config"))
			}
		} else {
			sources = append(sources, "/etc/ssh/ssh_config")
		}
	}
	for _, source := range sources {
		if strings.ContainsAny(source, "\r\n\x00") {
			return "", fmt.Errorf("invalid SSH config path")
		}
		absolute, err := filepath.Abs(source)
		if err != nil {
			return "", fmt.Errorf("invalid SSH config path")
		}
		// Include is optional by OpenSSH convention, except an explicitly named
		// file: a typo there must not silently select other authentication.
		if cfg.ConfigPath != "" {
			if info, err := os.Stat(absolute); err != nil || !info.Mode().IsRegular() {
				return "", fmt.Errorf("explicit SSH config file is unavailable")
			}
		}
		quoted := strings.NewReplacer("\\", "\\\\", "\"", "\\\"").Replace(absolute)
		policy += "Host *\n  Include \"" + quoted + "\"\n"
	}
	return policy, nil
}

func systemRuntimeRoot() (string, error) {
	root := os.Getenv("GOKIN_SSH_RUNTIME_DIR")
	if root == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("cannot resolve private SSH runtime directory")
		}
		root = filepath.Join(home, ".ssh", "gokin")
	}
	return filepath.Abs(root)
}

func writeSystemPolicy(policy string) (string, func(), error) {
	root, err := systemRuntimeRoot()
	if err != nil {
		return "", nil, err
	}
	// A control socket grants remote execution. Keep it inside credential
	// locations masked by tool path validation and the shell sandbox.
	if err := fileutil.EnsurePrivateDir(root); err != nil {
		return "", nil, fmt.Errorf("SSH runtime directory must be private and must not be a symlink")
	}
	dir, err := os.MkdirTemp(root, "s-")
	if err != nil {
		return "", nil, fmt.Errorf("cannot create private SSH configuration")
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	path := filepath.Join(dir, "config")
	if err := os.WriteFile(path, []byte(policy), 0600); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("cannot write private SSH configuration")
	}
	return path, cleanup, nil
}

func (c *SSHConfig) systemArgs(policy string) []string {
	args := []string{"-T"}
	if runtime.GOOS == "windows" {
		args = append([]string{"-F", policy}, args...)
	}
	if c.system != nil {
		// Keep the validated destination fixed even if a dynamic Match or an
		// edited Include would resolve the alias differently on the next read.
		args = append(args, "-o", "Hostname="+c.system.host, "-p", strconv.Itoa(c.system.port), "-l", c.system.user)
	} else if c.Port > 0 {
		args = append(args, "-p", strconv.Itoa(c.Port))
	}
	if c.User != "" && c.system == nil {
		args = append(args, "-l", c.User)
	}
	if c.KeyPath != "" {
		args = append(args, "-i", expandSystemPath(c.KeyPath))
	}
	if c.KnownHostsPath != "" {
		args = append(args, "-o", "UserKnownHostsFile="+expandSystemPath(c.KnownHostsPath))
	}
	if c.Timeout > 0 {
		seconds := max(1, int((c.Timeout+time.Second-1)/time.Second))
		args = append(args, "-o", "ConnectTimeout="+strconv.Itoa(seconds))
	}
	return args
}

func expandSystemPath(path string) string {
	if strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, path[2:])
		}
	}
	return path
}

// PrepareSystemConfig resolves the actual destination before the tool's host
// policy is evaluated. It never connects to a remote SSH server.
func PrepareSystemConfig(ctx context.Context, cfg *SSHConfig) (*SSHConfig, error) {
	if cfg == nil || !ValidHost(cfg.Host) {
		return nil, fmt.Errorf("invalid SSH hostname or alias")
	}
	if cfg.Port < 0 || cfg.Port > 65535 {
		return nil, fmt.Errorf("invalid SSH port")
	}
	resolution := sshConfigResolution.Add(1)
	if cfg.Password != "" || cfg.KeyPassphrase != "" {
		return nil, fmt.Errorf("OpenSSH batch authentication requires an agent or identity file; use the Go transport for an explicit password")
	}
	if strings.ContainsAny(cfg.User, "\r\n\x00%\"'`$;&|<>() \\/") || strings.ContainsAny(cfg.KeyPath+cfg.KnownHostsPath, "\r\n\x00") {
		return nil, fmt.Errorf("invalid SSH connection options")
	}
	program, err := exec.LookPath("ssh")
	if err != nil {
		return nil, fmt.Errorf("OpenSSH client is required; install ssh to use SSH config, agents and jump hosts")
	}
	policy, err := systemPolicy(cfg, program)
	if err != nil {
		return nil, err
	}
	path, cleanup, err := writeSystemPolicy(policy)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	launcher, err := systemLauncher(path, program)
	if err != nil {
		return nil, err
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	resolveCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	args := append(cfg.systemArgs(path), "-G", "--", cfg.Host)
	command := newSystemCommand(resolveCtx, launcher, args...)
	environment := os.Environ()
	command.Env = environment
	output := &cappedWriter{limit: (256 << 10) + 1}
	command.Stdout, command.Stderr = output, io.Discard
	if err := command.Run(); err != nil {
		if resolveCtx.Err() != nil {
			return nil, resolveCtx.Err()
		}
		return nil, fmt.Errorf("OpenSSH config resolution failed; check the host alias and SSH configuration")
	}
	if output.Len() > 256<<10 {
		return nil, fmt.Errorf("resolved SSH configuration exceeds size limit")
	}
	settings := &systemSettings{program: program, policy: policy, environment: environment, resolution: resolution}
	for _, line := range strings.Split(output.String(), "\n") {
		key, value, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		switch key {
		case "hostname":
			settings.host = strings.TrimSpace(value)
		case "user":
			settings.user = strings.TrimSpace(value)
		case "port":
			settings.port, _ = strconv.Atoi(strings.TrimSpace(value))
		}
	}
	if !ValidHost(settings.host) || settings.user == "" || settings.port <= 0 || settings.port > 65535 {
		return nil, fmt.Errorf("OpenSSH returned an invalid destination")
	}
	normalized := strings.ReplaceAll(output.String(), filepath.Dir(path), "<gokin-ssh-session>")
	sum := sha256.Sum256([]byte(program + "\x00" + policy + "\x00" + normalized + "\x00" + strings.Join(environment, "\x00")))
	settings.fingerprint = hex.EncodeToString(sum[:])
	copy := *cfg
	copy.SystemSSH, copy.system = true, settings
	return &copy, nil
}

// SystemEnvironment preserves the environment used during native config
// resolution (including custom IdentityAgent/Kerberos/proxy helper variables).
// It stays inside the protocol client's process, never in tool output/config.
func (c *SSHConfig) SystemEnvironment() []string {
	if c.system == nil {
		return nil
	}
	return append([]string{}, c.system.environment...)
}

func (c *SSHConfig) Destination() (host, user string, port int) {
	if c.system != nil {
		return c.system.host, c.system.user, c.system.port
	}
	return c.Host, c.User, c.Port
}

func (c *SSHConfig) connectionFingerprint() string {
	if c.system != nil {
		return c.system.fingerprint
	}
	data, _ := json.Marshal(c)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// SystemCommand prepares a standalone background command. The caller owns
// cleanup until the task exits, independently of the foreground SSH pool.
func SystemCommand(cfg *SSHConfig, command string) (string, []string, func(), error) {
	if cfg == nil || cfg.system == nil {
		return "", nil, nil, fmt.Errorf("SSH configuration has not been resolved")
	}
	path, cleanup, err := writeSystemPolicy(cfg.system.policy)
	if err != nil {
		return "", nil, nil, err
	}
	launcher, err := systemLauncher(path, cfg.system.program)
	if err != nil {
		cleanup()
		return "", nil, nil, err
	}
	args := append(cfg.systemArgs(path), "--", cfg.Host, command)
	return launcher, args, cleanup, nil
}
