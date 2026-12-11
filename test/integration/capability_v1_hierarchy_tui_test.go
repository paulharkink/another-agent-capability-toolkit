//go:build !windows

package integration_test

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"
)

func TestV1CapabilityShowsInstanceTargetHierarchy(t *testing.T) {
	root := t.TempDir()
	exe := filepath.Join(root, "aact")
	build := exec.Command("go", "build", "-o", exe, "./main/cmd/aact")
	build.Dir = filepath.Join("..", "..")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, out)
	}
	for _, dir := range []string{"example", "state", "agent"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	pack := "schema_version=1\npack_id='fixture'\n[[catalog]]\nid='example'\nsource='./example'\n"
	manifest := "schema_version=1\nid='example'\nname='Example'\n[skill]\nname='example'\n[[inputs]]\nname='server'\ntype='string'\nlabel='Server'\n"
	for path, data := range map[string]string{"aact.toml": pack, "example/package.toml": manifest, "example/SKILL.md": "# Example\n"} {
		if err := os.WriteFile(filepath.Join(root, path), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{"--config", filepath.Join(root, "aact.toml"), "--state-dir", filepath.Join(root, "state"), "--agent", "generic", "--agent-home", "generic=" + filepath.Join(root, "agent")}
	t.Cleanup(func() {
		stop := exec.Command(exe, "daemon", "stop")
		stop.Env = append(os.Environ(), "AACT_STATE_DIR="+filepath.Join(root, "state"), "AACT_VAULT_PASSWORD=fixture")
		if out, err := stop.CombinedOutput(); err != nil {
			t.Errorf("stop isolated daemon: %v: %s", err, out)
		}
	})
	create := exec.Command(exe, append([]string{"instance", "create", "example", "demo"}, args...)...)
	create.Env = append(os.Environ(), "AACT_VAULT_PASSWORD=fixture")
	if out, err := create.CombinedOutput(); err != nil {
		t.Fatalf("create: %v: %s", err, out)
	}
	cmd := exec.Command(exe, args...)
	cmd.Env = append(os.Environ(), "TERM=xterm-256color", "AACT_VAULT_PASSWORD=fixture")
	terminal, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 40, Cols: 140})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		terminal.Close()
		if cmd.Process != nil {
			cmd.Process.Kill()
		}
		cmd.Wait()
	})
	var output bytes.Buffer
	var mu sync.Mutex
	go func() {
		b := make([]byte, 8192)
		for {
			n, e := terminal.Read(b)
			if n > 0 {
				mu.Lock()
				output.Write(b[:n])
				mu.Unlock()
			}
			if e != nil {
				return
			}
		}
	}()
	wait := func(text string) bool {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			found := strings.Contains(output.String(), text)
			mu.Unlock()
			if found {
				return true
			}
			time.Sleep(50 * time.Millisecond)
		}
		return false
	}
	if !wait("demo") {
		t.Fatal("instance did not appear")
	}
	if _, err := io.WriteString(terminal, "\t\r"); err != nil {
		t.Fatal(err)
	}
	if !wait("Instance settings") || !wait("Target: demo") {
		t.Fatal("v1 capability did not show the instance and its target")
	}
}
