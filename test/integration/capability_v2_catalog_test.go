package integration_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCatalogAcceptsV2TableManifest(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "example"), 0700); err != nil {
		t.Fatal(err)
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
[generator]
command = ["fixture"]
[[ui.actions]]
id = "scan"
label = "Scan"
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
field = "note"
label = "Note"
editable = true
type = "string"
[[ui.sections]]
id = "repositories"
title = "Repositories"
actions = ["scan", "save"]
tables = ["repositories"]
`
	for path, data := range map[string]string{filepath.Join(root, "aact.toml"): pack, filepath.Join(root, "example", "package.toml"): manifest, filepath.Join(root, "example", "SKILL.md"): "# Example\n"} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("go", "run", "./main/cmd/aact", "catalog", "--config", filepath.Join(root, "aact.toml"), "--state-dir", filepath.Join(root, "state"), "--json")
	cmd.Dir = filepath.Join("..", "..")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("catalog: %v\n%s", err, output)
	}
	if !strings.Contains(string(output), `"id":"example"`) {
		t.Fatalf("missing capability: %s", output)
	}
	multi := strings.Replace(manifest, "[skill]\nname = \"example\"\n[generator]\ncommand = [\"fixture\"]", "[[skills]]\nname = \"example\"\ngenerator.command = [\"fixture\"]\n[[skills]]\nname = \"other\"\ngenerator.command = [\"other\"]", 1)
	multi = strings.ReplaceAll(multi, "type = \"run_generator\"", "type = \"run_generator\"\nskill = \"example\"")
	multi = strings.ReplaceAll(multi, "type = \"save\"", "type = \"save\"\nskill = \"example\"")
	if err := os.WriteFile(filepath.Join(root, "example", "package.toml"), []byte(multi), 0600); err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command("go", "run", "./main/cmd/aact", "catalog", "--config", filepath.Join(root, "aact.toml"), "--state-dir", filepath.Join(root, "state"), "--json")
	cmd.Dir = filepath.Join("..", "..")
	if output, err = cmd.CombinedOutput(); err != nil {
		t.Fatalf("catalog rejected named skill: %v\n%s", err, output)
	}
	for _, bad := range []struct{ name, manifest string }{
		{"missing skill", strings.Replace(multi, "skill = \"example\"\n", "", 1)},
		{"unknown skill", strings.Replace(multi, "skill = \"example\"", "skill = \"missing\"", 1)},
	} {
		t.Run(bad.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(root, "example", "package.toml"), []byte(bad.manifest), 0600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("go", "run", "./main/cmd/aact", "catalog", "--config", filepath.Join(root, "aact.toml"), "--state-dir", filepath.Join(root, "state"), "--json")
			cmd.Dir = filepath.Join("..", "..")
			if output, err := cmd.CombinedOutput(); err == nil {
				t.Fatalf("catalog accepted %s: %s", bad.name, output)
			}
		})
	}
	invalid := strings.Replace(manifest, `actions = ["scan", "save"]`, `actions = ["missing"]`, 1)
	if err := os.WriteFile(filepath.Join(root, "example", "package.toml"), []byte(invalid), 0600); err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command("go", "run", "./main/cmd/aact", "catalog", "--config", filepath.Join(root, "aact.toml"), "--state-dir", filepath.Join(root, "state"), "--json")
	cmd.Dir = filepath.Join("..", "..")
	output, err = cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "missing") {
		t.Fatalf("catalog accepted an undeclared section action: %s", output)
	}
	legacy := `schema_version = 1
id = "example"
[skill]
name = "example"
[[instance.inputs]]
name = "port"
type = "integer"
`
	if err := os.WriteFile(filepath.Join(root, "example", "package.toml"), []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command("go", "run", "./main/cmd/aact", "catalog", "--config", filepath.Join(root, "aact.toml"), "--state-dir", filepath.Join(root, "state"), "--json")
	cmd.Dir = filepath.Join("..", "..")
	output, err = cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("version 1 accepted a version 2 input section: %s", output)
	}
}
