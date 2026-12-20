//go:build !windows

package integration

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestReleasePreparationDoesNotPublishTag(t *testing.T) {
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	checkout := filepath.Join(root, "checkout")
	run := func(dir, command string, args ...string) string {
		t.Helper()
		cmd := exec.Command(command, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v: %s", command, args, err, b)
		}
		return strings.TrimSpace(string(b))
	}
	run(root, "git", "init", "--bare", remote)
	run(root, "git", "init", "-b", "main", checkout)
	run(checkout, "git", "config", "user.name", "Fixture")
	run(checkout, "git", "config", "user.email", "fixture@example.test")
	readme := "curl -fsSL https://raw.githubusercontent.com/paulharkink/another-agent-capability-toolkit/main/install.sh | sh -s -- -v 0.8.2\n& $script -Version 0.8.2\n"
	if err := os.WriteFile(filepath.Join(checkout, "README.md"), []byte(readme), 0600); err != nil {
		t.Fatal(err)
	}
	run(checkout, "git", "add", "README.md")
	run(checkout, "git", "commit", "-m", "initial")
	run(checkout, "git", "remote", "add", "origin", remote)
	run(checkout, "git", "push", "origin", "main")
	script, err := filepath.Abs("../../tools/request-release.sh")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", script, "0.8.3", "112")
	cmd.Dir = checkout
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\necho unexpected dispatch >&2\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "AACT_PUBLISHED_VERSION=0.8.2", "GITHUB_REPOSITORY=fixture/repository", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("prepare release: %v: %s", err, b)
	}
	head := run(root, "git", "--git-dir", remote, "rev-parse", "refs/heads/main")
	if got := run(checkout, "git", "rev-parse", "HEAD"); got != head {
		t.Fatalf("prepared source is not main: %s != %s", got, head)
	}
	updated := run(root, "git", "--git-dir", remote, "show", "main:README.md")
	if !strings.Contains(updated, "-v 0.8.3") || !strings.Contains(updated, "-Version 0.8.3") {
		t.Fatalf("wrong README: %s", updated)
	}
	if exec.Command("git", "--git-dir", remote, "rev-parse", "--verify", "refs/tags/v0.8.3").Run() == nil {
		t.Fatal("release tag was published before artifacts")
	}
	requestVersionScript, err := filepath.Abs("../../tools/release-request-version.sh")
	if err != nil {
		t.Fatal(err)
	}
	if got := run(checkout, "bash", requestVersionScript, "112"); got != "v0.8.3" {
		t.Fatalf("release request did not retain its version: %q", got)
	}
	if got := run(checkout, "bash", requestVersionScript, "113"); got != "" {
		t.Fatalf("different request matched existing release: %q", got)
	}
	stateScript, err := filepath.Abs("../../tools/release-request-state.sh")
	if err != nil {
		t.Fatal(err)
	}
	state := func(pr string) string {
		t.Helper()
		stateCmd := exec.Command("bash", stateScript, pr)
		stateCmd.Dir, stateCmd.Env = checkout, cmd.Env
		out, err := stateCmd.CombinedOutput()
		if err != nil {
			t.Fatalf("inspect release request: %v: %s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if got := state("113"); got != "new" {
		t.Fatalf("new request state = %q", got)
	}
	if got := state("112"); got != "pending v0.8.3 "+head {
		t.Fatalf("unpublished request state = %q", got)
	}
	localTagScript, err := filepath.Abs("../../tools/local-release-tag.sh")
	if err != nil {
		t.Fatal(err)
	}
	run(checkout, "bash", localTagScript, "v0.8.3")
	if got := run(checkout, "git", "rev-parse", "refs/tags/v0.8.3^{}"); got != head {
		t.Fatalf("local build tag points to %s, want %s", got, head)
	}
	if exec.Command("git", "--git-dir", remote, "rev-parse", "--verify", "refs/tags/v0.8.3").Run() == nil {
		t.Fatal("local build tag appeared on the remote")
	}
	// An unrelated merge after preparation must not change a retry's source.
	run(checkout, "git", "commit", "--allow-empty", "-m", "later change")
	run(checkout, "git", "push", "origin", "main")
	if got := state("112"); got != "pending v0.8.3 "+head {
		t.Fatalf("retry no longer uses the prepared commit: %q", got)
	}
	duplicate := exec.Command("bash", script, "0.8.4", "112")
	duplicate.Dir, duplicate.Env = checkout, append(cmd.Env, "AACT_PUBLISHED_VERSION=0.8.3")
	if b, err := duplicate.CombinedOutput(); err == nil {
		t.Fatalf("same PR prepared another release: %s", b)
	}
	// Simulate completed publication and verify that replay cannot select a new version.
	run(checkout, "git", "push", "origin", "refs/tags/v0.8.3")
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\necho true\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if got := state("112"); got != "published v0.8.3" {
		t.Fatalf("published request state = %q", got)
	}
}

func TestReleaseBuildTagRejectsDifferentSource(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, b)
		}
		return strings.TrimSpace(string(b))
	}
	run("init", "-b", "main")
	run("config", "user.name", "Fixture")
	run("config", "user.email", "fixture@example.test")
	run("commit", "--allow-empty", "-m", "old")
	old := run("rev-parse", "HEAD")
	run("tag", "v0.8.3")
	run("commit", "--allow-empty", "-m", "new")
	script, err := filepath.Abs("../../tools/local-release-tag.sh")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", script, "v0.8.3")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("wrong source tag accepted: %s", out)
	}
	if got := run("rev-parse", "v0.8.3^{}"); got != old {
		t.Fatalf("existing tag changed: %s", got)
	}
}
