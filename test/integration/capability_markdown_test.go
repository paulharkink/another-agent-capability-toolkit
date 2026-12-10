package integration_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestMarkdownTableCellEscapesNotesWithoutChangingSavedInput(t *testing.T) {
	root := t.TempDir()
	capDir := filepath.Join(root, "cap")
	agent := filepath.Join(root, "agent")
	stateDir := filepath.Join(root, "state")
	for _, dir := range []string{capDir, agent, stateDir} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	pack := "schema_version=1\npack_id='fixture'\n[[catalog]]\nid='example'\nsource='./cap'\n"
	manifest := `schema_version = 2
id = "example"
[skill]
name = "example"
[[instance.inputs]]
name = "note"
type = "string"
[[templates]]
source = "SKILL.md.mustache"
destination = "SKILL.md"
`
	template := "# Example\n| Note |\n| --- |\n| {{#context.markdown_table_cell}}{{{inputs.note}}}{{/context.markdown_table_cell}} |\n"
	for path, data := range map[string]string{filepath.Join(root, "aact.toml"): pack, filepath.Join(capDir, "package.toml"): manifest, filepath.Join(capDir, "SKILL.md.mustache"): template} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	exe := filepath.Join(root, "aact")
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	build := exec.Command("go", "build", "-o", exe, "./main/cmd/aact")
	build.Dir = filepath.Join("..", "..")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, out)
	}
	t.Cleanup(func() {
		stop := exec.Command(exe, "daemon", "stop")
		stop.Env = append(os.Environ(), "AACT_STATE_DIR="+stateDir, "AACT_VAULT_PASSWORD=fixture")
		if out, err := stop.CombinedOutput(); err != nil {
			t.Errorf("stop isolated daemon: %v: %s", err, out)
		}
	})
	note := "alpha|beta\nsecond"
	command := exec.Command(exe, "install", "example", "--config", filepath.Join(root, "aact.toml"), "--state-dir", stateDir, "--agent", "all", "--agent-home", "all="+agent, "--set", "note="+note, "--skills-only")
	command.Env = append(os.Environ(), "AACT_VAULT_PASSWORD=fixture")
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("install: %v: %s", err, out)
	}
	skill, err := os.ReadFile(filepath.Join(agent, ".agents", "skills", "example", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(skill), "alpha&#124;beta<br>second") {
		t.Fatalf("note not escaped in generated skill: %s", skill)
	}
	records, err := filepath.Glob(filepath.Join(stateDir, "answers", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, p := range records {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), `alpha|beta\nsecond`) {
			found = true
		}
	}
	if !found {
		t.Fatal("original note was not preserved in the saved instance inputs")
	}
}
