//go:build !windows

package integration

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestReleasePreparationRejectsUnsafeState(t *testing.T) {
	for _, tc := range []struct {
		name                                                                    string
		diverged, duplicate, badReadme, unfinished bool
	}{
		{name: "main advanced", diverged: true},
		{name: "existing tag", duplicate: true},
		{name: "mismatched README versions", badReadme: true},
		{name: "previous release unfinished", unfinished: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			if tc.badReadme {
				readme = strings.Replace(readme, "-Version 0.8.2", "-Version 0.8.1", 1)
			}
			if tc.unfinished {
				readme = strings.ReplaceAll(readme, "0.8.2", "0.8.3")
			}
			if err := os.WriteFile(filepath.Join(checkout, "README.md"), []byte(readme), 0600); err != nil {
				t.Fatal(err)
			}
			run(checkout, "git", "add", "README.md")
			run(checkout, "git", "commit", "-m", "initial")
			run(checkout, "git", "remote", "add", "origin", remote)
			run(checkout, "git", "push", "origin", "main")
			original := run(checkout, "git", "rev-parse", "HEAD")
			if tc.duplicate {
				run(root, "git", "--git-dir", remote, "tag", "v0.8.3", original)
			}
			if tc.diverged {
				other := filepath.Join(root, "other")
				run(root, "git", "clone", "-b", "main", remote, other)
				run(other, "git", "config", "user.name", "Fixture")
				run(other, "git", "config", "user.email", "fixture@example.test")
				if err := os.WriteFile(filepath.Join(other, "other"), []byte("new"), 0600); err != nil {
					t.Fatal(err)
				}
				run(other, "git", "add", "other")
				run(other, "git", "commit", "-m", "advance main")
				run(other, "git", "push", "origin", "main")
			}
			before := run(root, "git", "--git-dir", remote, "rev-parse", "refs/heads/main")
			script, err := filepath.Abs("../../tools/request-release.sh")
			if err != nil {
				t.Fatal(err)
			}
			version := "0.8.3"
			if tc.unfinished {
				version = "0.8.4"
			}
			cmd := exec.Command("bash", script, version, "112")
			cmd.Dir = checkout
			cmd.Env = append(os.Environ(), "AACT_PUBLISHED_VERSION=0.8.2", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
			if out, err := cmd.CombinedOutput(); err == nil {
				t.Fatalf("unsafe preparation succeeded: %s", out)
			}
			if got := run(root, "git", "--git-dir", remote, "rev-parse", "refs/heads/main"); got != before {
				t.Fatalf("main changed after rejected release: %s", got)
			}
			if tc.duplicate {
				if tag := run(root, "git", "--git-dir", remote, "rev-parse", "refs/tags/v0.8.3"); tag != original {
					t.Fatalf("tag changed: %s", tag)
				}
			} else if exec.Command("git", "--git-dir", remote, "rev-parse", "--verify", "refs/tags/v0.8.3").Run() == nil {
				t.Fatal("release tag was created")
			}
		})
	}
}
