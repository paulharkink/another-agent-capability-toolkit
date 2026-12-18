//go:build !windows

package integration

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestReleaseDispatchWaitsForPublication(t *testing.T) {
	for _, tc := range []struct {
		name, labels, mode string
		fails, wait        bool
	}{
		{name: "unlabeled", labels: `["bug"]`},
		{name: "conflicting labels", labels: `["release:patch","release:minor"]`, fails: true},
		{name: "successful publication", labels: `["release:patch"]`, wait: true},
		{name: "dispatch failure", labels: `["release:patch"]`, mode: "dispatch-fails", fails: true},
		{name: "missing run ID", labels: `["release:patch"]`, mode: "no-id", fails: true},
		{name: "publication failure", labels: `["release:patch"]`, mode: "watch-fails", fails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			if err := os.Mkdir(bin, 0700); err != nil {
				t.Fatal(err)
			}
			fake := `#!/bin/sh
if [ "$1" = api ]; then
  cat > "$DISPATCH_PAYLOAD"
  if [ "$MODE" = dispatch-fails ]; then echo dispatch-denied >&2; exit 1; fi
  if [ "$MODE" != no-id ]; then echo 12345; fi
  exit 0
fi
if [ "$1" = run ] && [ "$2" = watch ]; then
  printf '%s\n' "$*" > "$WATCH_RESULT"
  while [ -n "$WAIT_GATE" ] && [ ! -f "$WAIT_GATE" ]; do sleep 0.05; done
  if [ "$MODE" = watch-fails ]; then echo publication-failed >&2; exit 1; fi
  exit 0
fi
exit 1
`
			if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(fake), 0700); err != nil {
				t.Fatal(err)
			}
			script, err := filepath.Abs("../../tools/dispatch-release.sh")
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash", script, "112")
			cmd.Stdin = strings.NewReader(tc.labels)
			cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "GITHUB_REPOSITORY=fixture/repository", "DISPATCH_PAYLOAD="+filepath.Join(dir, "dispatch.json"), "WATCH_RESULT="+filepath.Join(dir, "watch"), "MODE="+tc.mode)
			gate := filepath.Join(dir, "finish")
			if tc.wait {
				cmd.Env = append(cmd.Env, "WAIT_GATE="+gate)
				t.Cleanup(func() { _ = os.WriteFile(gate, nil, 0600) })
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			if tc.wait {
				deadline := time.Now().Add(10 * time.Second)
				for {
					if _, err := os.Stat(filepath.Join(dir, "watch")); err == nil {
						break
					}
					select {
					case e := <-done:
						t.Fatalf("request returned before publication: %v", e)
					default:
					}
					if time.Now().After(deadline) {
						t.Fatal("publication was not monitored")
					}
					time.Sleep(20 * time.Millisecond)
				}
				select {
				case e := <-done:
					t.Fatalf("request returned while publication was running: %v", e)
				default:
				}
				if err := os.WriteFile(gate, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			var result error
			select {
			case result = <-done:
			case <-time.After(10 * time.Second):
				_ = cmd.Process.Kill()
				t.Fatal("release request did not finish")
			}
			if (result != nil) != tc.fails {
				t.Fatalf("request error = %v, want failure %v", result, tc.fails)
			}
			if tc.labels == `["bug"]` || tc.name == "conflicting labels" {
				if _, err := os.Stat(filepath.Join(dir, "dispatch.json")); !os.IsNotExist(err) {
					t.Fatalf("unexpected dispatch: %v", err)
				}
				return
			}
			payload, err := os.ReadFile(filepath.Join(dir, "dispatch.json"))
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				Ref           string            `json:"ref"`
				ReturnDetails bool              `json:"return_run_details"`
				Inputs        map[string]string `json:"inputs"`
			}
			if err := json.Unmarshal(payload, &got); err != nil {
				t.Fatal(err)
			}
			if got.Ref != "main" || !got.ReturnDetails || got.Inputs["bump"] != "patch" || got.Inputs["request_pr"] != "112" {
				t.Fatalf("dispatch = %+v", got)
			}
			if tc.mode != "dispatch-fails" && tc.mode != "no-id" {
				b, err := os.ReadFile(filepath.Join(dir, "watch"))
				if err != nil || !strings.Contains(string(b), "12345") {
					t.Fatalf("wrong publication watched: %q, %v", b, err)
				}
			}
		})
	}
}
