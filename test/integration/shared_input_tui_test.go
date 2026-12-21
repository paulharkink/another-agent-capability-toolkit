package integration_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/agents"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/app"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/catalog"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/config"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/tui"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/viewmodel"
)

func TestTUIShowsSharedInputsAndTheirRequestedKeys(t *testing.T) {
	root := copyCapabilityPackTree(t, "../../examples/capability-pack")
	path := filepath.Join(root, "vendor", "neutral-tools", "guidance", "package.toml")
	manifest, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	manifest = []byte(strings.Replace(string(manifest), "schema_version = 1", "schema_version = 2", 1))
	manifest = append(manifest, []byte("\n[[shared.inputs]]\nname = \"cluster_user\"\nlabel = \"Cluster user\"\ntype = \"string\"\nvault_path = \"clusters/${target}/username\"\n[[shared.inputs]]\nname = \"cluster_password\"\nlabel = \"Cluster password\"\ntype = \"secret\"\nvault_path = \"clusters/${target}/password\"\n")...)
	if err := os.WriteFile(path, manifest, 0600); err != nil {
		t.Fatal(err)
	}
	targetPath := filepath.Join(root, "environments", "company-guidance", "ota.toml")
	target, err := os.ReadFile(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	targetText := strings.Replace(string(target), "[aact.input_policy]", "cluster_user = \"pack-user\"\n[aact.input_policy]", 1) + "cluster_user = \"fixed\"\n"
	if err := os.WriteFile(targetPath, []byte(targetText), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pack, err := config.DiscoverPack(root, filepath.Join(root, "aact.toml"), "", store.Root())
	if err != nil {
		t.Fatal(err)
	}
	svc := app.New(pack.LegacySource(), store, app.Options{Runtime: &integratedRuntime{store: store}})
	model := tui.New(svc)
	cmd := model.Init()
	if cmd == nil {
		t.Fatal("TUI did not load")
	}
	model, _ = model.Update(cmd())
	model, _ = model.Update(tea.WindowSizeMsg{Width: 140, Height: 45})
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	model, cmd = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("TUI did not open target workspace")
	}
	model, _ = model.Update(cmd())
	view := ansi.Strip(model.View().Content)
	if !strings.Contains(view, "Shared inputs") {
		t.Fatalf("shared section not visible:\n%s", view)
	}
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	view = ansi.Strip(model.View().Content)
	if !strings.Contains(view, "shared/clusters/ota/username") || !strings.Contains(view, "Allow shared Cluster user") {
		t.Fatalf("shared key and approval not visible:\n%s", view)
	}
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyRight})
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	model, cmd = model.Update(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	for i := 0; i < 5 && cmd != nil; i++ {
		model, cmd = model.Update(cmd())
	}
	key, err := store.ResolveInstanceKey(pack.ID, "company-guidance", "ota")
	if err != nil {
		t.Fatal(err)
	}
	bindings, err := store.VaultInputBindings(key)
	if err != nil {
		t.Fatal(err)
	}
	if !bindings["cluster_user"].SharedApproved || !bindings["cluster_password"].SharedApproved {
		t.Fatalf("linked approval was not saved: %+v\n%s", bindings, ansi.Strip(model.View().Content))
	}
}

func TestTUIShowsSharedInstanceAndItsTargetsInHierarchy(t *testing.T) {
	root := copyCapabilityPackTree(t, "../../examples/capability-pack")
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pack, err := config.DiscoverPack(root, filepath.Join(root, "aact.toml"), "", store.Root())
	if err != nil {
		t.Fatal(err)
	}
	for i := range pack.Catalog {
		if pack.Catalog[i].ID == "company-guidance" {
			pack.Catalog[i].Instances = &catalog.Instances{Mapping: "shared"}
		}
	}
	svc := app.New(pack.LegacySource(), store, app.Options{Runtime: &integratedRuntime{store: store}})
	if err := svc.CreateSharedInstance(context.Background(), "company-guidance"); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"wsl", "win-peer"} {
		ref := config.InstanceRef{PackID: pack.ID, CapabilityID: "company-guidance", Name: target}
		if err := svc.CreateInstance(context.Background(), ref); err != nil {
			t.Fatal(err)
		}
		if err := svc.UISaveInputs(context.Background(), viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref}, Inputs: map[string]any{"project": target + "-project"}}); err != nil {
			t.Fatal(err)
		}
	}
	model := tui.New(svc)
	cmd := model.Init()
	model, _ = model.Update(cmd())
	model, _ = model.Update(tea.WindowSizeMsg{Width: 140, Height: 45})
	view := ansi.Strip(model.View().Content)
	if strings.Contains(view, "wsl") || strings.Contains(view, "win-peer") || !strings.Contains(view, "Instance") {
		t.Fatalf("L2 should list the shared instance, not its targets:\n%s", view)
	}
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	model, cmd = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("could not open shared instance")
	}
	model, _ = model.Update(cmd())
	view = ansi.Strip(model.View().Content)
	if !strings.Contains(view, "wsl") || !strings.Contains(view, "win-peer") || !strings.Contains(view, "Instance settings") {
		t.Fatalf("instance workspace should show its settings and targets:\n%s", view)
	}
	for i := 0; i < 4; i++ {
		view = ansi.Strip(model.View().Content)
		if strings.Contains(view, "> Target: win-peer") {
			break
		}
		model, cmd = model.Update(tea.KeyPressMsg{Code: tea.KeyDown})
		for j := 0; j < 4 && cmd != nil; j++ {
			message := cmd()
			model, cmd = model.Update(message)
		}
	}
	view = ansi.Strip(model.View().Content)
	if !strings.Contains(view, "win-peer-project") {
		t.Fatalf("selecting Windows did not show its own settings:\n%s", view)
	}
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyRight})
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	model, _ = model.Update(tea.KeyPressMsg{Code: 'u', Mod: tea.ModCtrl})
	for _, r := range "win-new" {
		model, _ = model.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	model, cmd = model.Update(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	for i := 0; i < 6 && cmd != nil; i++ {
		model, cmd = model.Update(cmd())
	}
	key, err := store.ResolveInstanceKey(pack.ID, "company-guidance", "win-peer")
	if err != nil {
		t.Fatal(err)
	}
	answers, err := store.Answers(key)
	if err != nil || answers["project"] != "win-new" {
		t.Fatalf("target save wrote incorrect values: %+v %v\n%s", answers, err, ansi.Strip(model.View().Content))
	}
}

func TestTUIKeepsInstanceDraftWhenSwitchingAndSavingTargets(t *testing.T) {
	root := t.TempDir()
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := catalog.Package{ID: "fixture", Name: "Fixture", Dir: root, Instances: &catalog.Instances{Mapping: "shared"}, Inputs: []catalog.Input{{Name: "port", Label: "Local port", Type: "integer", Scope: "instance", Default: int64(8765)}, {Name: "address", Label: "Target address", Type: "string", Scope: "target"}}, MCP: &catalog.MCP{Name: "service", Runtime: "docker", Image: "fixture", Transport: "streamable-http", ContainerPort: 8080, HostPortInput: "port", EndpointPath: "/mcp"}}
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{Runtime: &integratedRuntime{store: store}})
	ctx := context.Background()
	if err := svc.CreateSharedInstance(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"wsl", "windows"} {
		if err := svc.CreateInstance(ctx, config.InstanceRef{PackID: "fixture", CapabilityID: p.ID, Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	model := tui.New(svc)
	cmd := model.Init()
	model, _ = model.Update(cmd())
	model, _ = model.Update(tea.WindowSizeMsg{Width: 140, Height: 45})
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	model, cmd = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	for i := 0; i < 6 && cmd != nil; i++ {
		model, cmd = model.Update(cmd())
	}
	for _, key := range []tea.KeyPressMsg{{Code: tea.KeyRight}, {Code: tea.KeyEnter}, {Code: 'u', Mod: tea.ModCtrl}, {Code: '9', Text: "9"}, {Code: '9', Text: "9"}, {Code: '9', Text: "9"}, {Code: '9', Text: "9"}, {Code: tea.KeyEnter}, {Code: tea.KeyLeft}} {
		model, _ = model.Update(key)
	}
	for i := 0; i < 4; i++ {
		if strings.Contains(ansi.Strip(model.View().Content), "> Target: wsl") {
			break
		}
		model, cmd = model.Update(tea.KeyPressMsg{Code: tea.KeyDown})
		for j := 0; j < 5 && cmd != nil; j++ {
			model, cmd = model.Update(cmd())
		}
	}
	model, cmd = model.Update(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	for i := 0; i < 6 && cmd != nil; i++ {
		model, cmd = model.Update(cmd())
	}
	for i := 0; i < 4; i++ {
		if strings.Contains(ansi.Strip(model.View().Content), "> Instance settings") {
			break
		}
		model, cmd = model.Update(tea.KeyPressMsg{Code: tea.KeyUp})
		for j := 0; j < 5 && cmd != nil; j++ {
			model, cmd = model.Update(cmd())
		}
	}
	view := ansi.Strip(model.View().Content)
	if !strings.Contains(view, "9999") {
		t.Fatalf("instance draft disappeared after switching and saving a target:\n%s", view)
	}
	model, cmd = model.Update(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	for i := 0; i < 6 && cmd != nil; i++ {
		model, cmd = model.Update(cmd())
	}
	preview, err := svc.PreviewSharedInstance(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	saved := false
	for _, input := range preview.Inputs {
		if input.Definition.Name == "port" && input.Value == int64(9999) {
			saved = true
		}
	}
	if !saved {
		t.Fatalf("instance draft was not saved: %+v", preview.Inputs)
	}
	for i := 0; i < 7; i++ {
		if strings.Contains(ansi.Strip(model.View().Content), "> Run") {
			break
		}
		model, cmd = model.Update(tea.KeyPressMsg{Code: tea.KeyDown})
		for j := 0; j < 5 && cmd != nil; j++ {
			model, cmd = model.Update(cmd())
		}
	}
	view = ansi.Strip(model.View().Content)
	if !strings.Contains(view, "Instance fixture (targets ") || !strings.Contains(view, "windows") || !strings.Contains(view, "wsl") {
		t.Fatalf("run screen does not identify instance and targets:\n%s", view)
	}
}

func TestTUIShowsOneToOneInstanceAndTargetHierarchy(t *testing.T) {
	root := t.TempDir()
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := catalog.Package{ID: "fixture", Name: "Fixture", Dir: root, Inputs: []catalog.Input{{Name: "port", Label: "Local port", Type: "integer", Scope: "instance", Default: int64(8765)}, {Name: "address", Label: "Target address", Type: "string", Scope: "target"}}, MCP: &catalog.MCP{Name: "service", Runtime: "docker", Image: "fixture", Transport: "streamable-http", ContainerPort: 8080, HostPortInput: "port", EndpointPath: "/mcp"}}
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{Runtime: &integratedRuntime{store: store}})
	ref := config.InstanceRef{PackID: "fixture", CapabilityID: "fixture", Name: "ota"}
	if err := svc.CreateInstance(context.Background(), ref); err != nil {
		t.Fatal(err)
	}
	model := tui.New(svc)
	cmd := model.Init()
	model, _ = model.Update(cmd())
	model, _ = model.Update(tea.WindowSizeMsg{Width: 140, Height: 45})
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	model, cmd = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	for i := 0; i < 5 && cmd != nil; i++ {
		model, cmd = model.Update(cmd())
	}
	view := ansi.Strip(model.View().Content)
	if !strings.Contains(view, "Instance settings") || !strings.Contains(view, "Local port") || !strings.Contains(view, "Target: ota") || strings.Contains(view, "Create target") {
		t.Fatalf("one-to-one instance hierarchy is incorrect:\n%s", view)
	}
	model, cmd = model.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	for i := 0; i < 5 && cmd != nil; i++ {
		model, cmd = model.Update(cmd())
	}
	view = ansi.Strip(model.View().Content)
	if !strings.Contains(view, "Target address") {
		t.Fatalf("target settings unavailable:\n%s", view)
	}
}

func TestTUICreatesAndOpensSharedInstanceBeforeFirstTarget(t *testing.T) {
	root := t.TempDir()
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := catalog.Package{ID: "fixture", Name: "Fixture", Dir: root, Instances: &catalog.Instances{Mapping: "shared"}, Inputs: []catalog.Input{{Name: "port", Label: "Local port", Type: "integer", Scope: "instance", Default: int64(8765)}}, MCP: &catalog.MCP{Name: "service", Runtime: "docker", Image: "fixture", Transport: "streamable-http", ContainerPort: 8080, HostPortInput: "port", EndpointPath: "/mcp"}}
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
	view := ansi.Strip(model.View().Content)
	if !strings.Contains(view, "fixture") {
		t.Fatalf("created instance not displayed:\n%s", view)
	}
	model, cmd = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	for i := 0; i < 5 && cmd != nil; i++ {
		model, cmd = model.Update(cmd())
	}
	view = ansi.Strip(model.View().Content)
	if !strings.Contains(view, "Instance settings") || !strings.Contains(view, "Local port") || !strings.Contains(view, "Create target") {
		t.Fatalf("empty instance workspace unavailable:\n%s", view)
	}
	model, cmd = model.Update(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	for i := 0; i < 5 && cmd != nil; i++ {
		model, cmd = model.Update(cmd())
	}
	key, err := store.LocalInstanceKey("fixture", "fixture", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	answers, err := store.Answers(key)
	if err != nil || fmt.Sprint(answers["port"]) != "8765" {
		t.Fatalf("instance settings were not saved before first target: %+v %v\n%s", answers, err, ansi.Strip(model.View().Content))
	}
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyRight})
	model, cmd = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	for i := 0; i < 5 && cmd != nil; i++ {
		model, cmd = model.Update(cmd())
	}
	view = ansi.Strip(model.View().Content)
	if !strings.Contains(view, "New target") {
		t.Fatalf("create target did not open its form:\n%s", view)
	}
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	for _, r := range "windows" {
		model, _ = model.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	model, cmd = model.Update(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	for i := 0; i < 8 && cmd != nil; i++ {
		model, cmd = model.Update(cmd())
	}
	view = ansi.Strip(model.View().Content)
	if !strings.Contains(view, "Target: windows") {
		t.Fatalf("created target did not open inside instance:\n%s", view)
	}
}

func TestTUIInstanceSettingsAndAgentAccessUseOneSave(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "SKILL.md"), []byte("---\nname: fixture\ndescription: fixture\n---\n\nFixture.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := catalog.Package{ID: "fixture", Name: "Fixture", Dir: root, Skill: &catalog.Skill{Name: "fixture"}, Instances: &catalog.Instances{Mapping: "shared"}, Inputs: []catalog.Input{{Name: "port", Label: "Local port", Type: "integer", Scope: "instance", Default: int64(8765)}}, MCP: &catalog.MCP{Name: "service", Runtime: "docker", Image: "fixture", Transport: "streamable-http", ContainerPort: 8080, HostPortInput: "port", EndpointPath: "/mcp"}}
	p.Sets = []catalog.ComponentSet{{Name: "skill-only", Skills: []string{"fixture"}}}
	probe := agents.DiscoveryProbe{Home: home, GOOS: "linux", Getenv: func(string) string { return "" }, LookPath: func(name string) (string, error) {
		if name == "opencode" {
			return "fixture", nil
		}
		return "", fmt.Errorf("not installed")
	}}
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{Runtime: &integratedRuntime{store: store}, DiscoveryProbe: &probe, AgentScopes: map[string]agents.Scope{"opencode": {ID: "opencode", Home: home, ExplicitHome: true}}})
	if err := svc.CreateSharedInstance(context.Background(), p.ID); err != nil {
		t.Fatal(err)
	}
	model := tui.New(svc)
	cmd := model.Init()
	model, _ = model.Update(cmd())
	model, _ = model.Update(tea.WindowSizeMsg{Width: 140, Height: 100})
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	model, cmd = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("instance workspace unavailable")
	}
	model, _ = model.Update(cmd())
	view := ansi.Strip(model.View().Content)
	if !strings.Contains(view, "Local port") || !strings.Contains(view, "OpenCode") || !strings.Contains(view, "Components selected to apply") {
		t.Fatalf("instance settings and agent access are not together:\n%s", view)
	}
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyRight})
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	model, _ = model.Update(tea.KeyPressMsg{Code: 'u', Mod: tea.ModCtrl})
	for _, r := range "9999" {
		model, _ = model.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	selected := false
	for i := 0; i < 20; i++ {
		view = ansi.Strip(model.View().Content)
		for _, line := range strings.Split(view, "\n") {
			if strings.Contains(line, "> [ ] OpenCode") {
				selected = true
				break
			}
		}
		if selected {
			break
		}
		model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	}
	if !selected {
		t.Fatalf("OpenCode checkbox was not reachable:\n%s", view)
	}
	model, _ = model.Update(tea.KeyPressMsg{Code: ' '})
	componentSelected := false
	for i := 0; i < 30; i++ {
		view = ansi.Strip(model.View().Content)
		for _, line := range strings.Split(view, "\n") {
			if strings.Contains(line, "> [x] skill-only") {
				componentSelected = true
				break
			}
		}
		if componentSelected {
			break
		}
		model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	}
	if !componentSelected {
		t.Fatalf("component selection was not reachable:\n%s", view)
	}
	model, _ = model.Update(tea.KeyPressMsg{Code: ' '})
	model, cmd = model.Update(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	for i := 0; i < 8 && cmd != nil; i++ {
		model, cmd = model.Update(cmd())
	}
	data, err := os.ReadFile(filepath.Join(home, ".config", "opencode", "opencode.jsonc"))
	if err != nil || !strings.Contains(string(data), "9999") {
		t.Fatalf("one save did not configure agent access: %v\n%s", err, ansi.Strip(model.View().Content))
	}
	if _, err := os.Stat(filepath.Join(home, ".config", "opencode", "skills", "fixture", "SKILL.md")); !os.IsNotExist(err) {
		t.Fatalf("deselected skill was installed: %v", err)
	}
}

func TestTUIStartsConfiguredRuntimeWithoutAgentAccess(t *testing.T) {
	root := copyCapabilityPackTree(t, "../../examples/capability-pack")
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	pack, err := config.DiscoverPack(root, filepath.Join(root, "aact.toml"), "", store.Root())
	if err != nil {
		t.Fatal(err)
	}
	runtime := &integratedRuntime{store: store}
	svc := app.New(pack.LegacySource(), store, app.Options{Runtime: runtime})
	ref := config.InstanceRef{PackID: pack.ID, CapabilityID: "company-guidance", Name: "ota"}
	if err := svc.UISaveInputs(context.Background(), viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref}}); err != nil {
		t.Fatal(err)
	}
	model := tui.New(svc)
	cmd := model.Init()
	model, _ = model.Update(cmd())
	model, _ = model.Update(tea.WindowSizeMsg{Width: 140, Height: 45})
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	model, cmd = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("TUI did not open target workspace")
	}
	model, _ = model.Update(cmd())
	for i := 0; i < 6; i++ {
		view := ansi.Strip(model.View().Content)
		if strings.Contains(view, "Start reference-api") {
			model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyRight})
			model, cmd = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
			for j := 0; j < 5 && cmd != nil; j++ {
				model, cmd = model.Update(cmd())
			}
			if len(runtime.instances) != 1 {
				t.Fatalf("Start did not run without an agent:\n%s", ansi.Strip(model.View().Content))
			}
			return
		}
		model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	}
	t.Fatalf("Runtime section not found:\n%s", ansi.Strip(model.View().Content))
}

func TestTUIStartsSharedInstanceWithoutTargets(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := catalog.Package{ID: "fixture", Name: "Fixture", Dir: root, Instances: &catalog.Instances{Mapping: "shared"}, Inputs: []catalog.Input{{Name: "port", Type: "integer", Scope: "instance", Default: int64(8765)}}, MCP: &catalog.MCP{Name: "service", Runtime: "docker", Image: "fixture", Transport: "streamable-http", ContainerPort: 8080, HostPortInput: "port", EndpointPath: "/mcp"}}
	runtime := &integratedRuntime{store: store}
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{Runtime: runtime})
	if err := svc.CreateSharedInstance(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	model := tui.New(svc)
	model, _ = model.Update(model.Init()())
	model, _ = model.Update(tea.WindowSizeMsg{Width: 140, Height: 45})
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	model, cmd := model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("could not open shared instance")
	}
	model, _ = model.Update(cmd())
	model, cmd = model.Update(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	for i := 0; i < 6 && cmd != nil; i++ {
		model, cmd = model.Update(cmd())
	}
	for i := 0; i < 6; i++ {
		if strings.Contains(ansi.Strip(model.View().Content), "> Run") {
			break
		}
		model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	}
	view := ansi.Strip(model.View().Content)
	if !strings.Contains(view, "Start service") {
		t.Fatalf("no start action for empty shared instance:\n%s", view)
	}
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyRight})
	model, cmd = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	for i := 0; i < 6 && cmd != nil; i++ {
		model, cmd = model.Update(cmd())
	}
	preview, err := svc.PreviewSharedInstance(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	expected := preview.Key
	expected.MCPDefinition = "service"
	if len(runtime.instances) != 1 || runtime.instances[0].Key != expected || runtime.instances[0].Status != "running" {
		t.Fatalf("empty shared instance did not start its exact runtime: %+v\n%s", runtime.instances, ansi.Strip(model.View().Content))
	}
}
