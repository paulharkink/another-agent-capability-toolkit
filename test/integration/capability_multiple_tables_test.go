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

func TestStandaloneTablesKeepSeparateScansAndEdits(t *testing.T) {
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
[[skills]]
name='alpha'
source='.'
generator.command=['./alpha.sh']
[[skills.templates]]
source='SKILL.md.mustache'
destination='SKILL.md'
[[skills]]
name='beta'
source='.'
generator.command=['./beta.sh']
[[skills.templates]]
source='SKILL.md.mustache'
destination='SKILL.md'
[[instance.inputs]]
name='root'
type='string'
[[ui.sections]]
id='settings'
title='Settings'
fields=['root']
[[ui.actions]]
id='scan-a'
label='Scan Alpha'
type='run_generator'
skill='alpha'
[[ui.actions]]
id='save-a'
label='Save Alpha'
type='save'
skill='alpha'
publish_skill=true
generator_result='current'
[[ui.actions]]
id='scan-b'
label='Scan Beta'
type='run_generator'
skill='beta'
[[ui.actions]]
id='save-b'
label='Save Beta'
type='save'
skill='beta'
publish_skill=true
generator_result='current'
[[ui.tables]]
id='table-a'
rows_from='generated.repositories'
row_key=['name']
[[ui.tables.columns]]
field='name'
label='Name'
[[ui.tables.columns]]
field='note'
label='Note'
editable=true
type='string'
[[ui.tables]]
id='table-b'
rows_from='generated.repositories'
row_key=['name']
[[ui.tables.columns]]
field='name'
label='Name'
[[ui.tables.columns]]
field='note'
label='Note'
editable=true
type='string'
[[ui.sections]]
id='alpha-section'
title='Alpha section'
tables=['table-a']
actions=['scan-a','save-a']
[[ui.sections]]
id='beta-section'
title='Beta section'
tables=['table-b']
actions=['scan-b','save-b']
`
	files := map[string]string{"aact.toml": pack, "example/package.toml": manifest, "example/SKILL.md.mustache": "# {{#generated.repositories}}{{name}}:{{note}}{{/generated.repositories}}\n", "example/alpha.sh": "#!/bin/sh\nprintf '%s\\n' '{\"repositories\":[{\"name\":\"alpha-repo\"}]}'\n", "example/beta.sh": "#!/bin/sh\nprintf '%s\\n' '{\"repositories\":[{\"name\":\"beta-repo\"}]}'\n"}
	for path, data := range files {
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
	if !wait("Alpha section") {
		t.Fatal("alpha section missing")
	}
	send := func(keys string) {
		if _, err := io.WriteString(terminal, keys); err != nil {
			t.Fatal(err)
		}
		time.Sleep(250 * time.Millisecond)
	}
	reset := func() { mu.Lock(); output.Reset(); mu.Unlock() }
	send("\x1b[B\x1b[C\r")
	if !wait("alpha-repo") || !wait("Scan complete.") {
		t.Fatal("alpha scan failed")
	}
	send("\x1b[B\x1b[B\r")
	if !wait("Edit alpha-repo") {
		t.Fatal("alpha edit missing")
	}
	send("\r")
	for _, c := range "alpha-note" {
		send(string(c))
	}
	send("\r\x13")
	if !wait("alpha-note") {
		t.Fatal("alpha edit did not appear")
	}
	reset()
	send("\x1b[D\x1b[B\x1b[C\r")
	if !wait("beta-repo") || !wait("Scan complete.") {
		t.Fatal("beta scan failed")
	}
	send("\x1b[B\x1b[B\r")
	if !wait("Edit beta-repo") {
		t.Fatal("beta edit missing")
	}
	send("\r")
	for _, c := range "beta-note" {
		send(string(c))
	}
	send("\r\x13")
	if !wait("beta-note") {
		t.Fatal("beta edit did not appear")
	}
	send("\x1b[D\x1b[A")
	reset()
	send("\x13")
	alpha := filepath.Join(root, "agent", ".agents", "skills", "alpha", "SKILL.md")
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		data, _ := os.ReadFile(alpha)
		if strings.Contains(string(data), "alpha-repo:alpha-note") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	data, _ := os.ReadFile(alpha)
	if !strings.Contains(string(data), "alpha-repo:alpha-note") {
		t.Fatalf("alpha save lost its scan or note: %q", data)
	}
	// The skill can be written before the asynchronous save finishes and the
	// workspace accepts keyboard input again. Resize to obtain a fresh frame
	// instead of depending on which portions the terminal renderer repaints.
	reset()
	if err := pty.Setsize(terminal, &pty.Winsize{Rows: 40, Cols: 132}); err != nil {
		t.Fatal(err)
	}
	if !wait("Save Alpha") {
		mu.Lock()
		defer mu.Unlock()
		t.Fatalf("alpha save did not return to the workspace: %s", output.String())
	}
	send("\x1b[B\x13")
	beta := filepath.Join(root, "agent", ".agents", "skills", "beta", "SKILL.md")
	deadline = time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		data, _ = os.ReadFile(beta)
		if strings.Contains(string(data), "beta-repo:beta-note") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	data, _ = os.ReadFile(beta)
	if !strings.Contains(string(data), "beta-repo:beta-note") {
		t.Fatalf("beta save lost its scan or note: %q", data)
	}
}
