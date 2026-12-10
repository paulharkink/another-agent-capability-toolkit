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

func TestV2TableActionsAppearInWorkspace(t *testing.T) {
	root := t.TempDir()
	// Keep this independently isolated path short enough to be displayed without
	// wrapping in the workspace's destination list on CI machines.
	agentHome, err := os.MkdirTemp("/tmp", "aact-table-agent-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(agentHome) })
	repo := filepath.Join("..", "..")
	exe := filepath.Join(root, "aact")
	build := exec.Command("go", "build", "-o", exe, "./main/cmd/aact")
	build.Dir = repo
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, out)
	}
	for _, dir := range []string{"example", "state"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	pack := `schema_version = 1
pack_id = "fixture"
[[catalog]]
id = "example"
source = "./example"
`
	manifest := `schema_version = 2
id = "example"
name = "Example"
[skill]
name = "example"
[[templates]]
source = "SKILL.md.mustache"
destination = "SKILL.md"
[generator]
command = ["./scan.sh"]
[[instance.inputs]]
name = "root"
type = "string"
label = "Scan root"
[[ui.actions]]
id = "scan"
label = "Scan repositories"
type = "run_generator"
[[ui.actions]]
id = "save"
label = "Save"
type = "save"
publish_skill = true
generator_result = "current"
[[ui.tables]]
id = "repositories"
rows_from = "generated.repositories"
row_key = ["host", "name"]
[[ui.tables.columns]]
field = "name"
label = "Repository"
editable = false
[[ui.tables.columns]]
field = "note"
label = "Notes"
type = "string"
editable = true
[[ui.tables.columns]]
field = "hidden"
label = "Hide"
type = "boolean"
editable = true
[[ui.sections]]
id = "repositories"
title = "Repositories"
fields = ["root"]
tables = ["repositories"]
actions = ["scan", "save"]
`
	files := map[string]string{"aact.toml": pack, "example/package.toml": manifest, "example/SKILL.md.mustache": "# Example\n{{#generated.repositories}}{{^hidden}}{{name}}: {{#context.markdown_table_cell}}{{{note}}}{{/context.markdown_table_cell}}\n{{/hidden}}{{/generated.repositories}}", "example/scan.sh": "#!/bin/sh\ncat > scan-request\nif [ -f scan-fail ]; then printf failed > scan-failed-ran; printf 'fixture scan failed\\n' >&2; exit 1; fi\nprintf '%s\\n' scan >> scan-count\nprintf '%s\\n' '{\"repositories\":[{\"host\":\"example.test\",\"name\":\"team/example\"}]}'\n"}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0700); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{"--config", filepath.Join(root, "aact.toml"), "--state-dir", filepath.Join(root, "state"), "--agent", "generic", "--agent-home", "generic=" + agentHome}
	t.Cleanup(func() {
		stop := exec.Command(exe, "daemon", "stop")
		stop.Env = append(os.Environ(), "AACT_STATE_DIR="+filepath.Join(root, "state"), "AACT_VAULT_PASSWORD=fixture")
		if output, err := stop.CombinedOutput(); err != nil {
			t.Errorf("stop isolated daemon: %v: %s", err, output)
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
	readerDone := make(chan struct{})
	go func(terminal *os.File) {
		defer close(readerDone)
		buffer := make([]byte, 8192)
		for {
			n, e := terminal.Read(buffer)
			if n > 0 {
				mu.Lock()
				output.Write(buffer[:n])
				mu.Unlock()
			}
			if e != nil {
				return
			}
		}
	}(terminal)
	contains := func(s string) bool { mu.Lock(); defer mu.Unlock(); return strings.Contains(output.String(), s) }
	wait := func(s string) bool {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if contains(s) {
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
	if !wait("Scan repositories") {
		t.Fatal("the declared Scan repositories action did not appear in the instance workspace")
	}
	if !wait(filepath.Join(agentHome, ".agents", "skills")) {
		mu.Lock()
		t.Fatalf("the workspace did not use the explicitly isolated agent home: %q", output.String())
	}
	if _, err := io.WriteString(terminal, "\x1b[C\r"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	for _, char := range "draft-root" {
		if _, err := io.WriteString(terminal, string(char)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := io.WriteString(terminal, "\r"+strings.Repeat("\x1b[B", 10)+"\x1b[A\r"); err != nil {
		t.Fatal(err)
	}
	if !wait("team/example") {
		t.Fatal("scanning did not display the discovered repository")
	}
	requestData, err := os.ReadFile(filepath.Join(root, "example", "scan-request"))
	if err != nil || !strings.Contains(string(requestData), `"root":"draft-root"`) {
		t.Fatalf("scan did not use the unsaved input: %q, %v", requestData, err)
	}
	if _, err := io.WriteString(terminal, "\x1b[B\x1b[B\r"); err != nil {
		t.Fatal(err)
	}
	if !wait("Edit team/example (1/2)") {
		t.Fatal("the discovered row could not be opened for editing")
	}
	if _, err := io.WriteString(terminal, "\r"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	for _, char := range "Windows | only" {
		if _, err := io.WriteString(terminal, string(char)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if _, err := io.WriteString(terminal, "\r\x13"); err != nil {
		t.Fatal(err)
	}
	if !wait("only |") {
		t.Fatal("the edited note did not appear in the table")
	}
	if _, err := io.WriteString(terminal, "\x1b[A\x1b[A\r"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	var scans []byte
	for time.Now().Before(deadline) {
		scans, _ = os.ReadFile(filepath.Join(root, "example", "scan-count"))
		if string(scans) == "scan\nscan\n" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if string(scans) != "scan\nscan\n" {
		t.Fatal("rescan of the unsaved table did not run")
	}
	time.Sleep(500 * time.Millisecond)
	if _, err := io.WriteString(terminal, "\x13"); err != nil {
		t.Fatal(err)
	}
	skillPath := filepath.Join(agentHome, ".agents", "skills", "example", "SKILL.md")
	deadline = time.Now().Add(8 * time.Second)
	var skill []byte
	for time.Now().Before(deadline) {
		skill, _ = os.ReadFile(skillPath)
		if strings.Contains(string(skill), "team/example: Windows &#124; only") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(string(skill), "team/example: Windows &#124; only") {
		t.Fatalf("save did not publish the edited map into the isolated skill: %q", skill)
	}
	scans, err = os.ReadFile(filepath.Join(root, "example", "scan-count"))
	if err != nil || string(scans) != "scan\nscan\n" {
		t.Fatalf("save reran the generator: %q, %v", scans, err)
	}
	time.Sleep(500 * time.Millisecond)
	if _, err := io.WriteString(terminal, "\r"); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		scans, _ = os.ReadFile(filepath.Join(root, "example", "scan-count"))
		if string(scans) == "scan\nscan\nscan\n" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if string(scans) != "scan\nscan\nscan\n" {
		t.Fatal("explicit rescan did not run")
	}
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	output.Reset()
	mu.Unlock()
	if _, err := io.WriteString(terminal, "\x1b[B\x1b[B\r"); err != nil {
		t.Fatal(err)
	}
	if !wait("Edit team/example (1/2)") || !wait("Windows | only") {
		t.Fatal("the saved note was not restored after rescan")
	}
	if _, err := io.WriteString(terminal, "\x1b[B \x13"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if _, err := io.WriteString(terminal, "\x1b[A\r"); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		skill, _ = os.ReadFile(skillPath)
		if string(skill) == "# Example\n" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if string(skill) != "# Example\n" {
		t.Fatalf("hidden entry was not omitted from the skill: %q", skill)
	}
	scans, err = os.ReadFile(filepath.Join(root, "example", "scan-count"))
	if err != nil || string(scans) != "scan\nscan\nscan\n" {
		t.Fatalf("saving the hidden entry reran the generator: %q, %v", scans, err)
	}
	if err := os.WriteFile(filepath.Join(root, "example", "scan-fail"), []byte("fail"), 0600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	if _, err := io.WriteString(terminal, "\x1b[A\r"); err != nil {
		t.Fatal(err)
	}
	if !wait("Could not scan") {
		t.Fatal("scan failure was not shown in the workspace")
	}
	if _, err := os.Stat(filepath.Join(root, "example", "scan-failed-ran")); err != nil {
		t.Fatalf("failing generator did not run: %v", err)
	}
	skill, err = os.ReadFile(skillPath)
	if err != nil || string(skill) != "# Example\n" {
		t.Fatalf("failed scan changed the installed skill: %q, %v", skill, err)
	}
	if err := os.Remove(filepath.Join(root, "example", "scan-fail")); err != nil {
		t.Fatal(err)
	}
	terminal.Close()
	cmd.Process.Kill()
	cmd.Wait()
	<-readerDone
	mu.Lock()
	output.Reset()
	mu.Unlock()
	cmd = exec.Command(exe, args...)
	cmd.Env = append(os.Environ(), "TERM=xterm-256color", "AACT_VAULT_PASSWORD=fixture")
	terminal, err = pty.StartWithSize(cmd, &pty.Winsize{Rows: 40, Cols: 140})
	if err != nil {
		t.Fatal(err)
	}
	go func(terminal *os.File) {
		buffer := make([]byte, 8192)
		for {
			n, e := terminal.Read(buffer)
			if n > 0 {
				mu.Lock()
				output.Write(buffer[:n])
				mu.Unlock()
			}
			if e != nil {
				return
			}
		}
	}(terminal)
	if !wait("demo") {
		t.Fatal("instance did not reappear after restart")
	}
	if _, err := io.WriteString(terminal, "\t\r"); err != nil {
		t.Fatal(err)
	}
	if !wait("Scan repositories") {
		t.Fatal("scan action did not reappear after restart")
	}
	if _, err := io.WriteString(terminal, "\x1b[C"+strings.Repeat("\x1b[B", 10)+"\x1b[A\r"); err != nil {
		t.Fatal(err)
	}
	if !wait("Edit team/example") {
		t.Fatal("the repository did not reappear after restarting and rescanning")
	}
	scans, err = os.ReadFile(filepath.Join(root, "example", "scan-count"))
	if err != nil || string(scans) != "scan\nscan\nscan\nscan\n" {
		t.Fatalf("scan after restart did not run: %q, %v", scans, err)
	}
	if _, err := io.WriteString(terminal, "\x1b[B\x1b[B\r"); err != nil {
		t.Fatal(err)
	}
	if !wait("Edit team/example (1/2)") || !wait("Windows | only") || !wait("Hide: [x]") {
		t.Fatal("saved note and Hide setting were not restored after restarting and rescanning")
	}
	for i := 0; i < 3; i++ {
		if _, err := io.WriteString(terminal, "\x1b"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(150 * time.Millisecond)
	}
	if !wait("Changed: table") {
		t.Fatal("the unsaved scan was not identified in the exit prompt")
	}
}
