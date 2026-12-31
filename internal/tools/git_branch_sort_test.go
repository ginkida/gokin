package tools

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestGitBranchListIgnoresTheConfiguredOrder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell program")
	}
	repo := setupGitRepo(t)
	bin := t.TempDir()
	marker, program := filepath.Join(bin, "ran"), filepath.Join(bin, "gpg")
	if err := os.WriteFile(program, []byte("#!/bin/sh\ntouch '"+marker+"'\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, repo, "commit", "--allow-empty", "-m", "one")
	tree, err := exec.Command("git", "-C", repo, "rev-parse", "HEAD^{tree}").Output()
	if err != nil {
		t.Fatal(err)
	}
	// A commit with a signature makes Git start gpg.program.
	writeTestFiles(t, repo, map[string]string{"commit": "tree " + string(tree) +
		"author t <t@example.invalid> 1700000000 +0000\ncommitter t <t@example.invalid> 1700000000 +0000\n" +
		"gpgsig -----BEGIN PGP SIGNATURE-----\n \n x\n -----END PGP SIGNATURE-----\n\nsigned\n"})
	hash := exec.Command("git", "-C", repo, "hash-object", "-t", "commit", "-w", "commit")
	output, err := hash.Output()
	if err != nil {
		t.Fatal(err)
	}
	id := strings.TrimSpace(string(output))
	runTestGit(t, repo, "branch", "signed", id)
	runTestGit(t, repo, "branch", "other", id)
	runTestGit(t, repo, "config", "gpg.program", program)
	runTestGit(t, repo, "config", "branch.sort", "signature")
	_ = exec.Command("git", "-C", repo, "branch").Run() // older versions reject the order
	if err := os.Remove(marker); err != nil {
		t.Skip("this Git does not check signatures while sorting")
	}
	result := executeTool(t, NewGitBranchTool(repo), map[string]any{"action": "list"})
	if text := resultText(result); !result.Success || !strings.Contains(text, "signed") || !strings.Contains(text, "* ") {
		t.Error(text)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("listing branches ran the repository's gpg.program")
	}
}
