package integration_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestClaudePluginReusesOwnedMarketplaceAcrossReinstall(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	fixture := t.TempDir()
	pack := filepath.Join(fixture, "pack")
	plugin := filepath.Join(pack, "claude-fixture", "plugin")
	if err := os.MkdirAll(filepath.Join(plugin, ".claude-plugin"), 0700); err != nil {
		t.Fatal(err)
	}
	write := func(path, contents string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(pack, "aact.toml"), "schema_version = 1\npack_id = \"fixture\"\n[[catalog]]\nid = \"claude-fixture\"\nsource = \"./claude-fixture\"\n")
	write(filepath.Join(pack, "claude-fixture", "package.toml"), "schema_version = 1\nid = \"claude-fixture\"\nname = \"Claude Fixture\"\n[[plugins]]\nname = \"fixture\"\nformat = \"claude-code\"\nsource = \"plugin\"\nenabled_input = \"enable_plugin\"\n[[inputs]]\nname = \"enable_plugin\"\ntype = \"boolean\"\nrequired = true\ndefault = true\n")
	write(filepath.Join(plugin, ".claude-plugin", "plugin.json"), "{\"name\":\"fixture\"}\n")
	bin := filepath.Join(fixture, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(fixture, "state")
	home := filepath.Join(fixture, "claude-home")
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0700); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(home, ".claude.json"), "{}\n")
	inventory := filepath.Join(fixture, "inventory.json")
	log := filepath.Join(fixture, "claude.log")
	write(inventory, "[]\n")
	claude := filepath.Join(bin, "claude")
	write(claude, "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 'Claude Code 1.0'; exit 0; fi\nif [ \"$1\" = \"plugin\" ] && [ \"$2\" = \"list\" ]; then cat '"+inventory+"'; exit 0; fi\nif [ \"$1\" = \"plugin\" ] && [ \"$2\" = \"marketplace\" ] && [ \"$3\" = \"add\" ]; then echo add >> '"+log+"'; exit 0; fi\nif [ \"$1\" = \"plugin\" ] && [ \"$2\" = \"marketplace\" ] && [ \"$3\" = \"update\" ]; then exit 0; fi\nif [ \"$1\" = \"plugin\" ] && [ \"$2\" = \"install\" ]; then printf '[{\"id\":\"%s\",\"scope\":\"user\",\"installPath\":\"%s\"}]\\n' \"$3\" '"+filepath.Join(home, ".claude", "plugins", "fixture")+"' > '"+inventory+"'; exit 0; fi\nif [ \"$1\" = \"plugin\" ] && [ \"$2\" = \"uninstall\" ]; then echo '[]' > '"+inventory+"'; exit 0; fi\necho \"unexpected claude args: $*\" >&2; exit 2\n")
	if err := os.Chmod(claude, 0700); err != nil {
		t.Fatal(err)
	}
	commandEnv := append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "AACT_VAULT_PASSWORD=aact-test-vault-password")
	run := func(args ...string) []byte {
		t.Helper()
		commandArgs := []string{"run", "./main/cmd/aact", "--state-dir", stateDir, "--config", filepath.Join(pack, "aact.toml"), "--agent", "claude", "--agent-home", home}
		commandArgs = append(commandArgs, args...)
		command := exec.Command("go", commandArgs...)
		command.Dir = repoRoot
		command.Env = commandEnv
		var output bytes.Buffer
		command.Stdout, command.Stderr = &output, &output
		if err := command.Run(); err != nil {
			t.Fatalf("aact %v: %v\n%s", args, err, output.Bytes())
		}
		return output.Bytes()
	}
	run("instance", "create", "claude-fixture", "local")
	for i := 0; i < 2; i++ {
		run("install", "claude-fixture", "--instance", "local")
	}
	marketplaceAdds, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(marketplaceAdds), "add") != 1 {
		t.Fatalf("reinstall should reuse the marketplace record at its native destination; marketplace add calls: %q", marketplaceAdds)
	}
}
