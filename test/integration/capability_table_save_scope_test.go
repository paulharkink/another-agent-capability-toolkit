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

func TestTableOnlySavePreservesOtherSectionDraft(t *testing.T) {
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
	manifest := `schema_version=2
id='example'
name='Example'
[skill]
name='example'
[[templates]]
source='SKILL.md.mustache'
destination='SKILL.md'
[generator]
command=['./scan.sh']
[[instance.inputs]]
name='root'
type='string'
[[ui.sections]]
id='settings'
title='Settings'
fields=['root']
[[ui.actions]]
id='scan'
label='Scan repositories'
type='run_generator'
[[ui.actions]]
id='save'
label='Save map'
type='save'
publish_skill=true
generator_result='current'
[[ui.tables]]
id='repositories'
rows_from='generated.repositories'
row_key=['name']
[[ui.tables.columns]]
field='name'
label='Name'
[[ui.sections]]
id='repositories'
title='Repositories'
tables=['repositories']
actions=['scan','save']
`
	for path, data := range map[string]string{"aact.toml": pack, "example/package.toml": manifest, "example/SKILL.md.mustache": "# Example {{inputs.root}}\n{{#generated.repositories}}{{name}}{{/generated.repositories}}", "example/scan.sh": "#!/bin/sh\nprintf '%s\\n' '{\"repositories\":[{\"name\":\"standalone-repo\"}]}'\n"} {
		if err := os.WriteFile(filepath.Join(root, path), []byte(data), 0700); err != nil {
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
	if !wait("Repositories") {
		t.Fatal("table-only section did not appear")
	}
	if _, err := io.WriteString(terminal, "\x1b[C\r"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if _, err := io.WriteString(terminal, "unsaved-root\r\x1b[D"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(terminal, "\x1b[B"); err != nil {
		t.Fatal(err)
	}
	if !wait("Scan repositories") {
		t.Fatal("table-only section did not expose its action")
	}
	if _, err := io.WriteString(terminal, "\x1b[C\r"); err != nil {
		t.Fatal(err)
	}
	if !wait("standalone-repo") {
		t.Fatal("table-only section did not show the scan result")
	}
	if !wait("Scan complete.") {
		t.Fatal("scan did not finish")
	}
	if _, err := io.WriteString(terminal, "\x13"); err != nil {
		t.Fatal(err)
	}
	skill := filepath.Join(root, "agent", ".agents", "skills", "example", "SKILL.md")
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		data, _ := os.ReadFile(skill)
		if strings.Contains(string(data), "standalone-repo") {
			if strings.Contains(string(data), "unsaved-root") {
				t.Fatal("saving the table persisted the unrelated instance draft")
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	t.Fatalf("saving the table-only section did not publish the scanned skill: %s", output.String())
}
