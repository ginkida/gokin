package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"gokin/internal/testkit"
)

func TestFreshWorktreeFetchesStaleOriginAndKeepsFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses Unix Git")
	}
	if _, err := os.Stat("/usr/bin/git"); err != nil {
		t.Skip("system Git is unavailable")
	}
	root := testkit.ResolvedTempDir(t)
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("/usr/bin/git", args...)
		cmd.Dir = dir
		cmd.Env = []string{"PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull}
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	seed := filepath.Join(root, "seed")
	if err := os.Mkdir(seed, 0700); err != nil {
		t.Fatal(err)
	}
	commit := func(dir, subject string) string {
		t.Helper()
		git(dir, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", subject)
		return git(dir, "rev-parse", "HEAD")
	}
	git(seed, "init", "-qb", "main")
	original := commit(seed, "initial")
	remote, clone := filepath.Join(root, "origin.git"), filepath.Join(root, "source")
	git(root, "clone", "--bare", seed, remote)
	git(root, "clone", remote, clone)
	local := commit(clone, "local only")
	git(clone, "fetch", "origin")
	fetchHead := filepath.Join(clone, ".git", "FETCH_HEAD")
	contents, err := os.ReadFile(fetchHead)
	if err != nil {
		t.Fatal(err)
	}
	updated := commit(seed, "remote only")
	git(seed, "push", remote, "HEAD:refs/heads/main")
	check := func(name, want string) {
		t.Helper()
		path, err := launchWorktree(t.Context(), clone, name, "fresh", false)
		if err != nil {
			t.Fatal(err)
		}
		if got := git(path, "rev-parse", "HEAD"); got != want {
			t.Fatalf("%s base = %q, want %q", name, got, want)
		}
	}
	check("recent-fetch", original)
	stale := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(fetchHead, stale, stale); err != nil {
		t.Fatal(err)
	}
	check("stale-fetch", updated)
	if got := git(clone, "rev-parse", "origin/main"); got != updated {
		t.Fatalf("tracking ref = %q, want %q", got, updated)
	}
	if data, err := os.ReadFile(fetchHead); err != nil || string(data) != string(contents) {
		t.Fatalf("manual FETCH_HEAD changed: %q, %v", data, err)
	}
	if got := git(clone, "rev-parse", "HEAD"); got != local {
		t.Fatalf("source branch moved to %s", got)
	}
	newDefault := commit(seed, "new default")
	git(seed, "push", remote, "HEAD:refs/heads/trunk")
	git(remote, "symbolic-ref", "HEAD", "refs/heads/trunk")
	check("gokin-cache", updated)
	git(clone, "symbolic-ref", "--delete", "refs/remotes/origin/HEAD")
	check("discover-default", newDefault)
	if got := git(clone, "symbolic-ref", "refs/remotes/origin/HEAD"); got != "refs/remotes/origin/trunk" {
		t.Fatalf("default tracking ref = %s", got)
	}
	git(clone, "remote", "set-url", "origin", filepath.Join(root, "missing.git"))
	check("offline", newDefault)
	git(clone, "symbolic-ref", "--delete", "refs/remotes/origin/HEAD")
	check("no-cache", local)

	started := make(chan struct{}, 1)
	stall := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-request.Context().Done()
	}))
	defer stall.Close()
	git(clone, "remote", "set-url", "origin", stall.URL)
	begin := time.Now()
	check("stalled-origin", local)
	if elapsed := time.Since(begin); elapsed > 8*time.Second {
		t.Fatalf("stalled origin took %s", elapsed)
	}
	select {
	case <-started:
	default:
		t.Fatal("the stalled origin was never contacted")
	}
}
