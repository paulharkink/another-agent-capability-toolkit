//go:build !windows

package integration

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReleaseRequestCommitsTagsAndStartsPublication(t *testing.T) {
	for _, tc := range []struct {
		name                                                                                string
		diverged, duplicate, badReadme, dispatchFails, missingRunID, publicationFails, wait bool
	}{
		{name: "release"}, {name: "wait for publication", wait: true}, {name: "main advanced", diverged: true}, {name: "existing tag", duplicate: true}, {name: "mismatched README versions", badReadme: true}, {name: "dispatch failure", dispatchFails: true}, {name: "missing run ID", missingRunID: true}, {name: "publication failure", publicationFails: true},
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
			fake := `#!/bin/sh
if [ "$1" = run ] && [ "$2" = watch ]; then
  printf '%s\n' "$*" > "$WATCH_RESULT"
  while [ -n "$WAIT_GATE" ] && [ ! -f "$WAIT_GATE" ]; do sleep 0.05; done
  if [ -n "$FAIL_PUBLICATION" ]; then echo publication-failed >&2; exit 1; fi
  exit 0
fi
if [ -n "$FAIL_DISPATCH" ]; then echo dispatch-denied >&2; exit 1; fi
printf '%s\n' "$*" > "$DISPATCH_RESULT"
if [ -z "$NO_RUN_ID" ]; then echo 12345; fi
`
			if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(fake), 0700); err != nil {
				t.Fatal(err)
			}
			script, err := filepath.Abs("../../tools/request-release.sh")
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash", script, "0.8.3")
			cmd.Dir = checkout
			cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "GITHUB_REPOSITORY=fixture/repository", "DISPATCH_RESULT="+filepath.Join(root, "dispatch"), "WATCH_RESULT="+filepath.Join(root, "watch"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
			if tc.dispatchFails {
				cmd.Env = append(cmd.Env, "FAIL_DISPATCH=1")
			}
			if tc.publicationFails {
				cmd.Env = append(cmd.Env, "FAIL_PUBLICATION=1")
			}
			if tc.missingRunID {
				cmd.Env = append(cmd.Env, "NO_RUN_ID=1")
			}
			var out []byte
			if tc.wait {
				gate := filepath.Join(root, "finish-publication")
				cmd.Env = append(cmd.Env, "WAIT_GATE="+gate)
				var output bytes.Buffer
				cmd.Stdout, cmd.Stderr = &output, &output
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				done := make(chan error, 1)
				go func() { done <- cmd.Wait() }()
				t.Cleanup(func() { _ = os.WriteFile(gate, nil, 0600) })
				deadline := time.Now().Add(10 * time.Second)
				for {
					if _, e := os.Stat(filepath.Join(root, "watch")); e == nil {
						break
					}
					select {
					case e := <-done:
						t.Fatalf("release returned before publication began: %v", e)
					default:
					}
					if time.Now().After(deadline) {
						t.Fatal("publication was not monitored")
					}
					time.Sleep(20 * time.Millisecond)
				}
				select {
				case e := <-done:
					t.Fatalf("release returned before publication finished: %v", e)
				default:
				}
				if e := os.WriteFile(gate, nil, 0600); e != nil {
					t.Fatal(e)
				}
				select {
				case err = <-done:
				case <-time.After(10 * time.Second):
					_ = cmd.Process.Kill()
					t.Fatal("release did not finish after publication completed")
				}
				out = output.Bytes()
			} else {
				out, err = cmd.CombinedOutput()
			}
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
			} else if tc.missingRunID {
				if err == nil || !strings.Contains(string(out), "inspect GitHub Actions before retrying") {
					t.Fatalf("missing run ID was not reported safely: %v %s", err, out)
				}
			} else if tc.publicationFails {
				if err == nil || !strings.Contains(string(out), "publication-failed") || !strings.Contains(string(out), "v0.8.3") {
					t.Fatalf("publication failure was not reported: %v %s", err, out)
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
				if e != nil || !(strings.Contains(string(b), "--ref v0.8.3") || strings.Contains(string(b), "ref=v0.8.3")) {
					t.Fatalf("publication not dispatched for tag: %q %v", b, e)
				}
				if !tc.missingRunID {
					b, e = os.ReadFile(filepath.Join(root, "watch"))
					if e != nil || !strings.Contains(string(b), "12345") {
						t.Fatalf("publication was not monitored to completion: %q %v", b, e)
					}
				}
			}
		})
	}
}
