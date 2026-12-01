//go:build unix

package ssh

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestSystemSSHOwnerParentHelper(t *testing.T) {
	config := os.Getenv("GOKIN_TEST_OWNER_CONFIG")
	if config == "" {
		t.Skip("owner subprocess helper")
	}
	client := NewSSHClient(prepareFixture(t, config))
	if err := client.Connect(t.Context()); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(map[string]string{"directory": filepath.Dir(client.native.policy), "root": os.Getenv("GOKIN_SSH_RUNTIME_DIR")})
	if err := os.WriteFile(os.Getenv("GOKIN_TEST_OWNER_READY"), data, 0600); err != nil {
		t.Fatal(err)
	}
	// Deliberately no Close/defer: the parent test terminates this process.
	select {}
}

func TestSystemSSHOwnerCleansAfterParentSIGKILL(t *testing.T) {
	jump := newTestSSHServer(t, func(server *testSSHServer) { server.allowForward = true })
	server := newTestSSHServer(t)
	config := writeSSHConfig(t, targetConfig(server)+" ProxyJump jump\nHost jump\n HostName 127.0.0.1\n Port "+fmt.Sprint(jump.port())+"\n User fixture\n UserKnownHostsFile "+jump.knownHostsPath+"\n")
	ready := filepath.Join(t.TempDir(), "ready")
	parent := exec.Command(os.Args[0], "-test.run=^TestSystemSSHOwnerParentHelper$", "-test.timeout=30s")
	parent.Env = append(os.Environ(), "GOKIN_TEST_OWNER_CONFIG="+config, "GOKIN_TEST_OWNER_READY="+ready)
	if err := parent.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if parent.ProcessState == nil {
			parent.Process.Kill()
			parent.Wait()
		}
	}()
	var paths map[string]string
	deadline := time.After(8 * time.Second)
	for {
		if data, err := os.ReadFile(ready); err == nil && json.Unmarshal(data, &paths) == nil {
			break
		}
		select {
		case <-deadline:
			t.Fatal("owner helper did not establish SSH")
		case <-time.After(10 * time.Millisecond):
		}
	}
	t.Cleanup(func() { os.RemoveAll(paths["root"]) })
	if server.active.Load() != 1 || jump.active.Load() != 1 {
		t.Fatal("jump and target were not connected before parent death")
	}
	if err := parent.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	parent.Wait()
	deadline = time.After(5 * time.Second)
	for {
		_, err := os.Stat(paths["directory"])
		if os.IsNotExist(err) && server.active.Load() == 0 && jump.active.Load() == 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("parent death leaked SSH resources: target=%d jump=%d dir=%v", server.active.Load(), jump.active.Load(), err)
		case <-time.After(10 * time.Millisecond):
		}
	}
}
