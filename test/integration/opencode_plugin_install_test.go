package integration_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestOpenCodePluginInstallUpdateAndUninstallPreserveConfig(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	fixture := t.TempDir()
	pack := filepath.Join(fixture, "pack")
	capability := filepath.Join(pack, "plugin-fixture")
	pluginSource := filepath.Join(capability, "plugin")
	for _, dir := range []string{pluginSource, filepath.Join(fixture, "fake-bin")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	writeFixture := func(path, contents string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeFixture(filepath.Join(pack, "aact.toml"), "schema_version = 1\npack_id = \"fixture\"\n[[catalog]]\nid = \"plugin-fixture\"\nsource = \"./plugin-fixture\"\n")
	writeFixture(filepath.Join(capability, "package.toml"), "schema_version = 1\nid = \"plugin-fixture\"\nname = \"Plugin Fixture\"\n[[plugins]]\nname = \"fixture\"\nformat = \"opencode\"\nsource = \"plugin\"\nenabled_input = \"enable_plugin\"\n[[inputs]]\nname = \"enable_plugin\"\ntype = \"boolean\"\nrequired = true\ndefault = true\n")
	writeFixture(filepath.Join(pluginSource, "index.js"), "export default async () => ({})\n")
	openCodeCLI := filepath.Join(fixture, "fake-bin", "opencode")
	if runtime.GOOS == "windows" {
		openCodeCLI += ".bat"
		writeFixture(openCodeCLI, "@echo off\r\nexit /b 0\r\n")
	} else {
		writeFixture(openCodeCLI, "#!/bin/sh\nexit 0\n")
		if err := os.Chmod(openCodeCLI, 0700); err != nil {
			t.Fatal(err)
		}
	}
	stateDir := filepath.Join(fixture, "state")
	home := filepath.Join(fixture, "agent-home")
	otherHome := filepath.Join(fixture, "other-agent-home")
	configPath := filepath.Join(home, ".config", "opencode", "opencode.jsonc")
	if err := os.MkdirAll(filepath.Dir(configPath), 0700); err != nil {
		t.Fatal(err)
	}
	writeFixture(configPath, "{\"$schema\":\"https://opencode.ai/config.json\",\"custom\":{\"keep\":true},\"plugins\":[{\"package\":\"npm:keep-me\",\"options\":{\"marker\":\"original\"}}]}\n")
	otherConfigPath := filepath.Join(otherHome, ".config", "opencode", "opencode.jsonc")
	if err := os.MkdirAll(filepath.Dir(otherConfigPath), 0700); err != nil {
		t.Fatal(err)
	}
	writeFixture(otherConfigPath, "{\"custom\":{\"second\":true},\"plugins\":[{\"package\":\"npm:keep-second\"}]}\n")
	oldPath := os.Getenv("PATH")
	pathEnv := filepath.Join(fixture, "fake-bin") + string(os.PathListSeparator) + oldPath
	runWithHome := func(installHome string, args ...string) ([]byte, error) {
		t.Helper()
		commandArgs := []string{"run", "./main/cmd/aact", "--state-dir", stateDir, "--config", filepath.Join(pack, "aact.toml"), "--agent", "opencode", "--agent-home", installHome}
		commandArgs = append(commandArgs, args...)
		command := exec.Command("go", commandArgs...)
		command.Dir = repoRoot
		command.Env = append(os.Environ(), "PATH="+pathEnv, "AACT_VAULT_PASSWORD=aact-test-vault-password")
		var output bytes.Buffer
		command.Stdout = &output
		command.Stderr = &output
		err := command.Run()
		return output.Bytes(), err
	}
	run := func(args ...string) []byte {
		t.Helper()
		output, err := runWithHome(home, args...)
		if err != nil {
			t.Fatalf("aact %v: %v\n%s", args, err, output)
		}
		return output
	}
	run("instance", "create", "plugin-fixture", "local")
	apply := []string{"install", "plugin-fixture", "--instance", "local"}
	run(apply...)
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatalf("parse OpenCode config after first install: %v\n%s", err, data)
	}
	firstPlugins, ok := document["plugins"].([]any)
	if !ok || len(firstPlugins) != 2 {
		t.Fatalf("first install should preserve one unrelated and add one managed plugin: %s", data)
	}
	firstManaged, ok := firstPlugins[1].(map[string]any)
	if !ok {
		t.Fatalf("managed OpenCode entry has an unexpected shape: %#v", firstPlugins[1])
	}
	firstStage, ok := firstManaged["package"].(string)
	if !ok {
		t.Fatalf("managed OpenCode entry has no package reference: %#v", firstManaged)
	}
	firstManaged["package"] = "npm:rewritten-by-user"
	editedConfig, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(configPath, string(editedConfig))
	if output, err := runWithHome(home, apply...); err == nil {
		t.Fatalf("update unexpectedly accepted an externally changed owned plugin reference:\n%s", output)
	}
	data, err = os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatalf("parse config after rejected update: %v\n%s", err, data)
	}
	plugins, ok := document["plugins"].([]any)
	if !ok || len(plugins) != 2 || plugins[1].(map[string]any)["package"] != "npm:rewritten-by-user" {
		t.Fatalf("rejected update must preserve the externally edited entry without duplication: %s", data)
	}
	if _, err := os.Stat(firstStage); err != nil {
		t.Fatalf("rejected update removed the stage still referenced by edited config: %v", err)
	}
	plugins[1].(map[string]any)["package"] = firstStage
	restoredConfig, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(configPath, string(restoredConfig))
	run(apply...)
	data, err = os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatalf("parse OpenCode config: %v\n%s", err, data)
	}
	if document["custom"].(map[string]any)["keep"] != true {
		t.Fatalf("unrelated config was changed: %s", data)
	}
	plugins, ok = document["plugins"].([]any)
	if !ok || len(plugins) != 2 {
		t.Fatalf("update should preserve the unrelated plugin and leave one managed entry: %s", data)
	}
	if plugins[0].(map[string]any)["package"] != "npm:keep-me" {
		t.Fatalf("unrelated plugin was changed or removed: %s", data)
	}
	managed, ok := plugins[1].(map[string]any)
	if !ok || !strings.HasPrefix(managed["package"].(string), filepath.Join(stateDir, "generated")) {
		t.Fatalf("managed plugin does not point into private staged state: %#v", plugins[1])
	}
	secondStage := managed["package"].(string)
	if firstStage == secondStage {
		t.Fatalf("update reused the existing stage instead of publishing a replacement: %q", firstStage)
	}
	if _, err := os.Stat(firstStage); !os.IsNotExist(err) {
		t.Fatalf("replaced plugin stage still exists at %q: %v", firstStage, err)
	}
	runWithHomeOutput, err := runWithHome(otherHome, apply...)
	if err != nil {
		t.Fatalf("install in second OpenCode home failed: %v\n%s", err, runWithHomeOutput)
	}
	otherData, err := os.ReadFile(otherConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	var otherDocument map[string]any
	if err := json.Unmarshal(otherData, &otherDocument); err != nil {
		t.Fatalf("parse second OpenCode config: %v\n%s", err, otherData)
	}
	otherPlugins, ok := otherDocument["plugins"].([]any)
	if !ok || len(otherPlugins) != 2 || otherPlugins[0].(map[string]any)["package"] != "npm:keep-second" {
		t.Fatalf("install in a second OpenCode home must preserve its unrelated plugin: %s\nAACT output: %s", otherData, runWithHomeOutput)
	}
	otherManaged := otherPlugins[1].(map[string]any)
	otherStage := otherManaged["package"].(string)
	if _, err := os.Stat(secondStage); err != nil {
		t.Fatalf("installing to a second OpenCode home removed the first home's still-referenced stage: %v", err)
	}
	uninstallOutput := run("uninstall", "plugin-fixture", "--instance", "local")
	data, err = os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatalf("parse OpenCode config after uninstall: %v\n%s", err, data)
	}
	plugins, ok = document["plugins"].([]any)
	if !ok || len(plugins) != 1 || plugins[0].(map[string]any)["package"] != "npm:keep-me" {
		t.Fatalf("uninstall should remove only the managed plugin entry: %s\nAACT output: %s", data, uninstallOutput)
	}
	if _, err := os.Stat(secondStage); !os.IsNotExist(err) {
		t.Fatalf("uninstalled plugin stage still exists at %q: %v", secondStage, err)
	}
	if _, err := os.Stat(otherStage); !os.IsNotExist(err) {
		t.Fatalf("second OpenCode home plugin stage still exists at %q: %v", otherStage, err)
	}
	otherData, err = os.ReadFile(otherConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(otherData, &otherDocument); err != nil {
		t.Fatalf("parse second OpenCode config after uninstall: %v\n%s", err, otherData)
	}
	otherPlugins, ok = otherDocument["plugins"].([]any)
	if !ok || len(otherPlugins) != 1 || otherPlugins[0].(map[string]any)["package"] != "npm:keep-second" {
		t.Fatalf("uninstall should leave the second home's unrelated plugin in place: %s", otherData)
	}
}
