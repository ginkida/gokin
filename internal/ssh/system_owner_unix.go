//go:build unix

package ssh

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"gokin/internal/fileutil"
)

const systemOwnerArg = "--gokin-internal-ssh-owner-v1"

type systemOwnerSpec struct {
	Program string   `json:"program"`
	Args    []string `json:"args"`
}

// This private re-exec mode also works in the package test executable. Its
// lease descriptor is never inherited by OpenSSH helpers. Parent death closes
// the only write end, so the owner can stop SSH and remove its private files
// even when Gokin is terminated by SIGKILL and cannot run deferred cleanup.
func init() {
	if len(os.Args) == 3 && os.Args[1] == systemOwnerArg {
		os.Exit(runSystemOwner(os.Args[2]))
	}
}

func startOwnedSystemMaster(program string, args, environment []string, policy string) (*exec.Cmd, *os.File, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, nil, fmt.Errorf("cannot locate SSH connection owner executable")
	}
	manifest := filepath.Join(filepath.Dir(policy), "owner.json")
	data, err := json.Marshal(systemOwnerSpec{Program: program, Args: args})
	if err != nil || len(data) > 256<<10 {
		return nil, nil, fmt.Errorf("SSH connection owner metadata exceeds limits")
	}
	if err := os.WriteFile(manifest, data, 0600); err != nil {
		return nil, nil, fmt.Errorf("cannot save SSH connection owner metadata")
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, nil, fmt.Errorf("cannot create SSH owner lease")
	}
	command := exec.Command(executable, systemOwnerArg, manifest)
	command.Env = environment
	command.ExtraFiles = []*os.File{reader}
	command.Stdout, command.Stderr = io.Discard, io.Discard
	if err := command.Start(); err != nil {
		reader.Close()
		writer.Close()
		return nil, nil, fmt.Errorf("cannot start SSH connection owner")
	}
	reader.Close()
	return command, writer, nil
}

func runSystemOwner(manifest string) int {
	// Re-register the inherited pipe with Go's poller so Close can interrupt
	// its read when SSH exits before the parent closes the lease.
	if syscall.SetNonblock(3, true) != nil {
		return 2
	}
	lease := os.NewFile(3, "gokin-ssh-owner-lease")
	if lease == nil {
		return 2
	}
	defer lease.Close()
	info, err := lease.Stat()
	if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		return 2
	}
	syscall.CloseOnExec(3)
	root, err := systemRuntimeRoot()
	dir := filepath.Dir(manifest)
	if err != nil || !filepath.IsAbs(manifest) || filepath.Dir(dir) != root || !strings.HasPrefix(filepath.Base(dir), "s-") || filepath.Base(manifest) != "owner.json" {
		return 2
	}
	for _, path := range []string{root, dir} {
		entry, err := os.Lstat(path)
		if err != nil || !entry.IsDir() || entry.Mode()&os.ModeSymlink != 0 || entry.Mode().Perm()&0077 != 0 {
			return 2
		}
	}
	data, err := fileutil.ReadPrivateFile(manifest, 256<<10)
	if err != nil {
		return 2
	}
	var spec systemOwnerSpec
	if json.Unmarshal(data, &spec) != nil || !filepath.IsAbs(spec.Program) || len(spec.Args) == 0 {
		return 2
	}
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	watchDone := make(chan struct{})
	go func() { defer close(watchDone); var b [1]byte; _, _ = lease.Read(b[:]); cancel() }()
	defer func() { lease.Close(); <-watchDone }()
	if err := ctx.Err(); err != nil {
		return 0
	}
	command := newSystemCommand(ctx, spec.Program, spec.Args...)
	// Real null fds avoid output-copy pipes retained by a ProxyCommand child.
	input, err := os.Open(os.DevNull)
	if err != nil {
		return 2
	}
	defer input.Close()
	output, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return 2
	}
	defer output.Close()
	command.Stdin, command.Stdout, command.Stderr = input, output, output
	if err := command.Start(); err != nil {
		return 1
	}
	err = command.Wait()
	// A proxy can outlive a normally exiting SSH leader. The owned process
	// group must be stopped on normal failure too, before removing the socket.
	_ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
	if ctx.Err() != nil {
		return 0
	}
	if err != nil {
		return 1
	}
	return 0
}
