//go:build unix

package ssh

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestOpenSSHSFTPUploadKeepsOwnerOfExistingFile(t *testing.T) {
	remoteDir := t.TempDir()
	remoteFile := filepath.Join(remoteDir, "service.conf")
	if err := os.WriteFile(remoteFile, []byte("original"), 0640); err != nil {
		t.Fatal(err)
	}
	ownership := func() (uint32, uint32, os.FileMode) {
		t.Helper()
		info, err := os.Stat(remoteFile)
		if err != nil {
			t.Fatal(err)
		}
		stat := info.Sys().(*syscall.Stat_t)
		return stat.Uid, stat.Gid, info.Mode().Perm()
	}
	_, initial, _ := ownership()
	uid, candidates := -1, []int{12345}
	if os.Geteuid() == 0 {
		uid = 12345
	} else if groups, err := os.Getgroups(); err == nil {
		candidates = groups
	}
	changed := false
	for _, gid := range candidates {
		if uint32(gid) != initial && os.Chown(remoteFile, uid, gid) == nil {
			changed = true
			break
		}
	}
	if !changed {
		t.Skip("no second group to give the file to")
	}
	wantUID, wantGID, _ := ownership()
	client, _ := newOpenSSHSFTPClient(t, remoteDir)
	notice, err := uploadSFTPFile(t.Context(), client, "service.conf", strings.NewReader("updated"), 7, 0600)
	if err != nil || notice != "" {
		t.Fatalf("notice = %q, error = %v", notice, err)
	}
	gotUID, gotGID, mode := ownership()
	if gotUID != wantUID || gotGID != wantGID || mode != 0600 {
		t.Fatalf("owner after upload = %d:%d %o, want %d:%d 600", gotUID, gotGID, mode, wantUID, wantGID)
	}
	if data, err := os.ReadFile(remoteFile); err != nil || string(data) != "updated" {
		t.Fatalf("content = %q, %v", data, err)
	}
}
