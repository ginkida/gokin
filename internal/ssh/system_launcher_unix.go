//go:build unix

package ssh

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"gokin/internal/fileutil"
)

const systemClientArg = "--gokin-internal-ssh-client-v1"
const systemClientName = "gokin-ssh"

func init() {
	if len(os.Args) >= 3 && os.Args[1] == systemClientArg {
		os.Exit(runSystemLauncher(os.Args[2], os.Args[3:]))
	}
}

func shellWord(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'" }

func systemLauncher(policy, _ string) (string, error) {
	if strings.ContainsRune(filepath.Dir(policy), os.PathListSeparator) {
		return "", fmt.Errorf("SSH runtime directory cannot contain a PATH separator")
	}
	executable, err := os.Executable()
	if err != nil {
		return "", err
	}
	data, err := fileutil.ReadPrivateFile(policy, 256<<10)
	if err != nil {
		return "", err
	}
	var spec systemLaunchSpec
	if json.Unmarshal(data, &spec) != nil || !filepath.IsAbs(spec.Program) {
		return "", fmt.Errorf("invalid private SSH launcher configuration")
	}
	dir := filepath.Dir(policy)
	if spec.Config != "" {
		// OpenSSH puts -F verbatim into its implicit ProxyJump command. A
		// private alias also supports user-supplied filenames containing spaces.
		if strings.ContainsAny(dir, " \t\r\n'\"`$;&|<>()") {
			return "", fmt.Errorf("SSH runtime path must be shell-safe for an explicit -F config; choose a dedicated GOKIN_SSH_RUNTIME_DIR")
		}
		absolute, err := filepath.Abs(spec.Config)
		if err != nil {
			return "", err
		}
		if err := os.Symlink(absolute, filepath.Join(dir, "source")); err != nil {
			return "", err
		}
	}
	path := filepath.Join(dir, systemClientName)
	script := "#!/bin/sh\nexec " + shellWord(executable) + " " + systemClientArg + " " + shellWord(policy) + " \"$@\"\n"
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		return "", err
	}
	return path, nil
}

func runSystemLauncher(policy string, incoming []string) int {
	root, err := systemRuntimeRoot()
	dir := filepath.Dir(policy)
	if err != nil || !filepath.IsAbs(policy) || filepath.Dir(dir) != root || !strings.HasPrefix(filepath.Base(dir), "s-") || filepath.Base(policy) != "config" {
		return 2
	}
	for _, path := range []string{root, dir} {
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
			return 2
		}
	}
	data, err := fileutil.ReadPrivateFile(policy, 256<<10)
	if err != nil {
		return 2
	}
	var spec systemLaunchSpec
	if json.Unmarshal(data, &spec) != nil || !filepath.IsAbs(spec.Program) {
		return 2
	}
	ownedSocket, master := false, false
	for i, arg := range incoming {
		if arg == "--" {
			break
		}
		if arg == "-S" && i+1 < len(incoming) && incoming[i+1] == filepath.Join(dir, "mux") {
			ownedSocket = true
		}
		if arg == "-o" && i+1 < len(incoming) && incoming[i+1] == "ControlMaster=yes" {
			master = true
		}
	}
	// Set argv[0] to a PATH-resolvable private launcher name. OpenSSH uses it
	// for every ProxyJump hop. Each hop therefore gets policy flags without
	// replacing native user/system config parsing or relative Include bases.
	args := []string{systemClientName}
	for _, option := range []string{"StrictHostKeyChecking=yes", "BatchMode=yes", "ClearAllForwardings=yes", "ForwardAgent=no", "ForwardX11=no", "ForwardX11Trusted=no", "PermitLocalCommand=no", "RemoteCommand=none", "RequestTTY=no", "ForkAfterAuthentication=no", "ControlPersist=no", "ServerAliveInterval=15", "ServerAliveCountMax=2"} {
		args = append(args, "-o", option)
	}
	if ownedSocket && master {
		args = append(args, "-o", "ControlMaster=yes")
	} else {
		args = append(args, "-o", "ControlMaster=no")
	}
	if !ownedSocket {
		args = append(args, "-o", "ControlPath=none")
	}
	if spec.Config != "" {
		args = append(args, "-F", filepath.Join(dir, "source"))
	}
	args = append(args, incoming...)
	environment := os.Environ()
	for i, value := range environment {
		if strings.HasPrefix(value, "PATH=") {
			environment[i] = "PATH=" + dir + string(os.PathListSeparator) + strings.TrimPrefix(value, "PATH=")
		}
	}
	if err := syscall.Exec(spec.Program, args, environment); err != nil {
		return 1
	}
	return 0
}
