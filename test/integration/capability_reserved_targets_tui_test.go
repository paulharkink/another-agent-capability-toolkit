package integration_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/app"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/catalog"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/config"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/tui"
)

func TestTUIRejectsCapabilityReservedTargetName(t *testing.T) {
	root := t.TempDir()
	manifest := `schema_version=2
id='fixture'
name='Fixture'
[instances]
mapping='shared'
[targets]
reserved_names=['local']
[[instance.inputs]]
name='port'
type='integer'
default=8765
[mcp]
name='service'
runtime='docker'
image='fixture'
transport='streamable-http'
container_port=8080
host_port_input='port'
endpoint_path='/mcp'
`
	if err := os.WriteFile(filepath.Join(root, "package.toml"), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	p, err := catalog.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{Runtime: &integratedRuntime{store: store}})
	model := tui.New(svc)
	cmd := model.Init()
	model, _ = model.Update(cmd())
	model, _ = model.Update(tea.WindowSizeMsg{Width: 140, Height: 45})
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	model, cmd = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	for i := 0; i < 5 && cmd != nil; i++ {
		model, cmd = model.Update(cmd())
	}
	model, cmd = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	for i := 0; i < 5 && cmd != nil; i++ {
		model, cmd = model.Update(cmd())
	}
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyRight})
	model, cmd = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	for i := 0; i < 5 && cmd != nil; i++ {
		model, cmd = model.Update(cmd())
	}
	if view := ansi.Strip(model.View().Content); !strings.Contains(view, "New target") {
		t.Fatalf("target form not open: %s", view)
	}
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	for _, r := range "local" {
		model, _ = model.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	model, cmd = model.Update(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	for i := 0; i < 8 && cmd != nil; i++ {
		model, cmd = model.Update(cmd())
	}
	view := ansi.Strip(model.View().Content)
	if !strings.Contains(view, "reserved") || !strings.Contains(view, "local") {
		t.Fatalf("reserved name failure not shown: %s", view)
	}
	records, err := store.Instances()
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if record.Key.Target == "local" {
			t.Fatal("reserved target was created")
		}
	}
}

func TestReservedPackTargetCannotEnterSharedRuntime(t *testing.T) {
	root := t.TempDir()
	packTargets := filepath.Join(root, "environments", "fixture")
	if err := os.MkdirAll(packTargets, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packTargets, "local.toml"), []byte(""), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := catalog.Package{SchemaVersion: 2, ID: "fixture", Name: "Fixture", Dir: root, Instances: &catalog.Instances{Mapping: "shared"}, Targets: &catalog.TargetRules{ReservedNames: []string{"local"}}, MCP: &catalog.MCP{Name: "service", Runtime: "docker", Image: "fixture", Transport: "streamable-http", ContainerPort: 8080, EndpointPath: "/mcp"}}
	runtime := &integratedRuntime{store: store}
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{Runtime: runtime})
	ctx := context.Background()
	if err := svc.CreateSharedInstance(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	ref := config.InstanceRef{PackID: "fixture", CapabilityID: p.ID, Name: "remote"}
	if err := svc.CreateInstance(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.RunInstanceMCP(ctx, "start", app.InstanceRequest{Ref: ref}, "service"); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("reserved Pack target did not prevent runtime start: %v", err)
	}
	if len(runtime.instances) != 0 {
		t.Fatal("runtime started with a reserved target")
	}
}
