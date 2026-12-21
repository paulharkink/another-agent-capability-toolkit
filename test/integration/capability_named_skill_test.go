//go:build !windows

package integration_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/agents"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/app"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/config"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/viewmodel"
)

func TestNamedSkillScanRunsSelectedGenerator(t *testing.T) {
	root := copyCapabilityPackTree(t, "../../examples/capability-pack")
	path := filepath.Join(root, "vendor", "neutral-tools", "guidance", "package.toml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Replace(string(data), "schema_version = 1", "schema_version = 2", 1)
	text = strings.Replace(text, "source = \"./skills/guide\"", "source = \"./skills/guide\"\ngenerator.command = [\"./scan.sh\"]", 1)
	text = strings.Replace(text, "source = \"./skills/review\"", "source = \"./skills/review\"\ngenerator.command = [\"./scan.sh\"]", 1)
	text += "\n[[ui.actions]]\nid='scan'\nlabel='Scan'\ntype='run_generator'\nskill='review'\n"
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"guide", "review"} {
		script := "#!/bin/sh\nprintf '%s\\n' '{\"selected\":\"" + name + "\"}'\n"
		if err := os.WriteFile(filepath.Join(root, "vendor", "neutral-tools", "guidance", "skills", name, "scan.sh"), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "vendor", "neutral-tools", "guidance", "skills", name, "SKILL.md.mustache"), []byte("# {{generated.selected}}\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pack, err := config.DiscoverPack(root, filepath.Join(root, "aact.toml"), "", store.Root())
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	probe := agents.DiscoveryProbe{Home: home, GOOS: "linux", Getenv: func(string) string { return "" }, LookPath: func(name string) (string, error) {
		if name == "opencode" {
			return "fixture", nil
		}
		return "", fmt.Errorf("not installed")
	}}
	svc := app.New(pack.LegacySource(), store, app.Options{Runtime: &integratedRuntime{store: store}, DiscoveryProbe: &probe, AgentScopes: map[string]agents.Scope{"opencode": {ID: "opencode", Home: home, ExplicitHome: true}}})
	request := viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: config.InstanceRef{PackID: pack.ID, CapabilityID: "company-guidance", Name: "ota"}}, GeneratedSkill: "review"}
	result, err := svc.UIScanCapabilityGenerator(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	if result["selected"] != "review" {
		t.Fatalf("selected generator result = %v", result)
	}
	base := app.InstanceRequest{Ref: request.Ref, Inputs: map[string]any{"project": "example-project", "enabled": false}, DestinationIDs: []string{"opencode"}, ItemIDs: []string{"set:reference", "skill:review"}, InstallOnly: true, ExternalURLs: map[string]string{"reference-api": "https://example.test/mcp"}}
	if _, err = svc.ApplyInstance(context.Background(), base); err != nil {
		t.Fatal(err)
	}
	base.Generated = map[string]any{"selected": "edited-review"}
	base.GeneratedSkill = "review"
	_, err = svc.ApplyInstance(context.Background(), base)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"guide": "# guide", "review": "# edited-review"} {
		path := filepath.Join(home, ".config", "opencode", "skills", name, "SKILL.md")
		data, err := os.ReadFile(path)
		if err != nil || !strings.Contains(string(data), want) {
			t.Fatalf("%s skill = %q, err = %v", name, data, err)
		}
	}
}
