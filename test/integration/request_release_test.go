//go:build !windows

package integration

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestReleaseRequestCommitsTagsAndStartsPublication(t *testing.T) {
	for _, tc := range []struct {
		name                                          string
		diverged, duplicate, badReadme, dispatchFails bool
	}{
		{name: "release"}, {name: "main advanced", diverged: true}, {name: "existing tag", duplicate: true}, {name: "mismatched README versions", badReadme: true}, {name: "dispatch failure", dispatchFails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			remote := filepath.Join(root, "remote.git")
			checkout := filepath.Join(root, "checkout")
			run := func(dir, program string, args ...string) string {
				t.Helper()
				cmd := exec.Command(program, args...)
				cmd.Dir = dir
				cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
				b, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("%s %v: %v: %s", program, args, err, b)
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
			bin := filepath.Join(root, "bin")
			if err := os.Mkdir(bin, 0700); err != nil {
				t.Fatal(err)
			}
			// The fake CLI stands in for GitHub's workflow dispatch API.
			fake := "#!/bin/sh\nif [ -n \"$FAIL_DISPATCH\" ]; then echo dispatch-denied >&2; exit 1; fi\nprintf '%s\\n' \"$*\" > \"$DISPATCH_RESULT\"\n"
			if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(fake), 0700); err != nil {
				t.Fatal(err)
			}
			script, err := filepath.Abs("../../tools/request-release.sh")
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash", script, "0.8.3")
			cmd.Dir = checkout
			cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "GITHUB_REPOSITORY=fixture/repository", "DISPATCH_RESULT="+filepath.Join(root, "dispatch"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
			if tc.dispatchFails {
				cmd.Env = append(cmd.Env, "FAIL_DISPATCH=1")
			}
			out, err := cmd.CombinedOutput()
			if tc.diverged || tc.duplicate || tc.badReadme {
				if err == nil {
					t.Fatal("release accepted a stale main, existing tag, or inconsistent README")
				}
				if got := run(root, "git", "--git-dir", remote, "rev-parse", "refs/heads/main"); got != before {
					t.Fatalf("main changed after rejected push: %s", got)
				}
				if tc.duplicate {
					if tag := run(root, "git", "--git-dir", remote, "rev-parse", "refs/tags/v0.8.3"); tag != original {
						t.Fatalf("existing tag was changed: %s", tag)
					}
				} else if exec.Command("git", "--git-dir", remote, "rev-parse", "--verify", "refs/tags/v0.8.3").Run() == nil {
					t.Fatal("tag published despite rejected main update")
				}
				if _, err := os.Stat(filepath.Join(root, "dispatch")); !os.IsNotExist(err) {
					t.Fatalf("publication dispatched despite rejected release: %v", err)
				}
				return
			}
			if tc.dispatchFails {
				if err == nil || !strings.Contains(string(out), "dispatch-denied") || !strings.Contains(string(out), "v0.8.3") {
					t.Fatalf("missing actionable dispatch failure: %v %s", err, out)
				}
			} else if err != nil {
				t.Fatalf("release failed: %v %s", err, out)
			}
			head := run(root, "git", "--git-dir", remote, "rev-parse", "refs/heads/main")
			if head == original {
				t.Fatal("main was not updated")
			}
			tagged := run(root, "git", "--git-dir", remote, "rev-parse", "refs/tags/v0.8.3^{}")
			if tagged != head {
				t.Fatalf("tag %s does not point to main %s", tagged, head)
			}
			updated := run(root, "git", "--git-dir", remote, "show", "main:README.md")
			if !strings.Contains(updated, "-v 0.8.3") || !strings.Contains(updated, "-Version 0.8.3") {
				t.Fatalf("install versions not updated: %s", updated)
			}
			if !tc.dispatchFails {
				b, e := os.ReadFile(filepath.Join(root, "dispatch"))
				if e != nil || !strings.Contains(string(b), "--ref v0.8.3") {
					t.Fatalf("publication not dispatched for tag: %q %v", b, e)
				}
			}
		})
	}
}
