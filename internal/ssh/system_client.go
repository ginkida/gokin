package ssh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/sftp"
)

// systemClient owns its OpenSSH master in the foreground (no -f and no
// ControlPersist). Only Gokin's private socket can reuse that connection.
type systemClient struct {
	cfg            *SSHConfig
	policy, socket string
	launcher       string
	ctx            context.Context
	cancel         context.CancelFunc
	done           chan struct{}
	cleanup        func()
	lease          *os.File
	once           sync.Once
	closed         atomic.Bool
}

func connectSystem(ctx context.Context, cfg *SSHConfig) (*systemClient, error) {
	if cfg.system == nil {
		var err error
		cfg, err = PrepareSystemConfig(ctx, cfg)
		if err != nil {
			return nil, err
		}
	}
	path, cleanup, err := writeSystemPolicy(cfg.system.policy)
	if err != nil {
		return nil, err
	}
	launcher, err := systemLauncher(path, cfg.system.program)
	if err != nil {
		cleanup()
		return nil, err
	}
	lifetime, cancel := context.WithCancel(context.Background())
	client := &systemClient{cfg: cfg, policy: path, launcher: launcher, socket: filepath.Join(filepath.Dir(path), "mux"), ctx: lifetime, cancel: cancel, cleanup: cleanup}
	// Windows OpenSSH has no Unix control-socket multiplexing. It still uses
	// exactly the same resolved config and authentication for every operation.
	if runtime.GOOS == "windows" {
		return client, nil
	}
	if len(client.socket) > 100 {
		client.close()
		return nil, fmt.Errorf("SSH temporary directory path is too long for a control socket")
	}
	args := append(cfg.systemArgs(path), "-S", client.socket, "-o", "ControlMaster=yes", "-o", "ControlPersist=no", "-N", "--", cfg.Host)
	command, lease, err := startOwnedSystemMaster(launcher, args, cfg.SystemEnvironment(), path)
	if err != nil {
		client.close()
		return nil, fmt.Errorf("could not start OpenSSH client")
	}
	client.lease = lease
	client.done = make(chan struct{})
	go func() { _ = command.Wait(); close(client.done) }()
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	connectCtx, stop := context.WithTimeout(ctx, timeout)
	defer stop()
	for {
		if client.controlReady(connectCtx) {
			if err := connectCtx.Err(); err != nil {
				client.close()
				return nil, err
			}
			return client, nil
		}
		select {
		case <-connectCtx.Done():
			client.close()
			return nil, connectCtx.Err()
		case <-client.done:
			client.close()
			return nil, fmt.Errorf("OpenSSH connection failed; check authentication, routing and trusted host keys with your SSH client")
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func (c *systemClient) controlReady(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	args := append(c.cfg.systemArgs(c.policy), "-S", c.socket, "-O", "check", "--", c.cfg.Host)
	command := newSystemCommand(ctx, c.launcher, args...)
	command.Env = c.cfg.SystemEnvironment()
	command.Stdout, command.Stderr = io.Discard, io.Discard
	return command.Run() == nil
}

func (c *systemClient) alive() bool {
	if c.closed.Load() {
		return false
	}
	if c.done != nil {
		select {
		case <-c.done:
			return false
		default:
		}
	}
	return true
}

func (c *systemClient) close() error {
	c.once.Do(func() {
		c.closed.Store(true)
		c.cancel()
		if c.lease != nil {
			c.lease.Close()
		}
		if c.done != nil {
			<-c.done
		}
		c.cleanup()
	})
	return nil
}

func (c *systemClient) command(ctx context.Context, subsystem bool, remote string) (*exec.Cmd, context.CancelFunc, error) {
	if !c.alive() {
		return nil, nil, fmt.Errorf("SSH connection is closed")
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(c.ctx, cancel)
	release := func() { stop(); cancel() }
	args := c.cfg.systemArgs(c.policy)
	if c.done != nil {
		// OpenSSH otherwise falls back to a new independent connection when
		// it cannot reach the master. Only this master owns the approved route.
		args = append(args, "-S", c.socket, "-o", "ControlMaster=no", "-o", "ProxyCommand=/usr/bin/false")
	}
	if subsystem {
		args = append(args, "-s")
	}
	args = append(args, "--", c.cfg.Host, remote)
	command := newSystemCommand(ctx, c.launcher, args...)
	command.Env = c.cfg.SystemEnvironment()
	return command, release, nil
}

func (c *systemClient) execute(ctx context.Context, remote string) (string, int, error) {
	command, release, err := c.command(ctx, false, remote)
	if err != nil {
		return "", -1, err
	}
	defer release()
	stdout, stderr := &cappedWriter{limit: maxCapturedOutputBytes}, &cappedWriter{limit: maxCapturedOutputBytes}
	command.Stdout, command.Stderr = stdout, stderr
	err = command.Run()
	if ctx.Err() != nil {
		return "", -1, ctx.Err()
	}
	if c.ctx.Err() != nil {
		return "", -1, fmt.Errorf("SSH connection was closed")
	}
	output := stdout.String()
	if stderr.Len() > 0 {
		if output != "" {
			output += "\nSTDERR:\n"
		}
		output += stderr.String()
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			if exit.ExitCode() == 255 && c.retireDisconnectedMaster(ctx) {
				return output, -1, fmt.Errorf("SSH control connection was lost; the command was not retried")
			}
			return output, exit.ExitCode(), nil
		}
		return output, -1, fmt.Errorf("could not execute OpenSSH command")
	}
	return output, 0, nil
}

func (c *systemClient) retireDisconnectedMaster(ctx context.Context) bool {
	if c.done == nil || ctx.Err() != nil || c.controlReady(ctx) || ctx.Err() != nil {
		return false
	}
	_ = c.close()
	return true
}

func (c *systemClient) sftp(ctx context.Context) (*sftp.Client, func(), error) {
	command, release, err := c.command(ctx, true, "sftp")
	if err != nil {
		return nil, nil, err
	}
	// A mux master inherits session stderr descriptors. A Go copy pipe here
	// would keep Cmd.Wait alive until WaitDelay after a canceled SFTP startup.
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		release()
		return nil, nil, err
	}
	command.Stderr = devNull
	input, err := command.StdinPipe()
	if err != nil {
		devNull.Close()
		release()
		return nil, nil, err
	}
	output, err := command.StdoutPipe()
	if err != nil {
		devNull.Close()
		input.Close()
		release()
		return nil, nil, err
	}
	if err := command.Start(); err != nil {
		devNull.Close()
		input.Close()
		output.Close()
		release()
		return nil, nil, fmt.Errorf("could not start OpenSSH SFTP subsystem")
	}
	devNull.Close()
	done := make(chan struct{})
	go func() { _ = command.Wait(); close(done) }()
	cleanup := func() { release(); input.Close(); output.Close(); <-done }
	client, err := sftp.NewClientPipe(output, input)
	if err != nil {
		cleanup()
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		if c.retireDisconnectedMaster(ctx) {
			return nil, nil, fmt.Errorf("SSH control connection was lost during SFTP startup")
		}
		return nil, nil, fmt.Errorf("could not initialize remote SFTP subsystem")
	}
	return client, func() { cleanup(); client.Close() }, nil
}
