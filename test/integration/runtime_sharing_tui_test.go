package integration_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/mcp"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/tui"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/viewmodel"
)

func TestTUIRuntimeSharingUsesInstanceSettingsSave(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := catalog.Package{
		ID: "fixture", Name: "Fixture", Dir: root,
		Instances: &catalog.Instances{Mapping: "shared"},
		Inputs: []catalog.Input{
			{Name: "port", Label: "Local port", Type: "integer", Scope: "instance", Default: int64(8765)},
			{Name: "__aact_runtime_shared", Label: "Target choice", Type: "string", Scope: "target"},
		},
		MCP: &catalog.MCP{Name: "service", Runtime: "docker", Image: "fixture", Transport: "streamable-http", ContainerPort: 8080, HostPortInput: "port", EndpointPath: "/mcp"},
	}
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{Runtime: &integratedRuntime{store: store}})
	if err := svc.CreateSharedInstance(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"windows", "wsl"} {
		ref := config.InstanceRef{PackID: "fixture", CapabilityID: p.ID, Name: target}
		if err := svc.CreateInstance(ctx, ref); err != nil {
			t.Fatal(err)
		}
		if err := svc.UISaveInputs(ctx, viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref}, Inputs: map[string]any{"__aact_runtime_shared": target + " choice"}}); err != nil {
			t.Fatal(err)
		}
	}
	assertPolicy := func(want bool) {
		t.Helper()
		preview, err := svc.PreviewSharedInstance(ctx, p.ID)
		if err != nil || preview.RuntimeShared != want {
			t.Fatalf("sharing policy = %v, want %v (%v)", preview.RuntimeShared, want, err)
		}
	}
	assertPolicy(false)
	model := tui.New(svc)
	model, _ = model.Update(model.Init()())
	model, _ = model.Update(tea.WindowSizeMsg{Width: 160, Height: 45})
	press := func(key tea.KeyPressMsg) {
		t.Helper()
		var cmd tea.Cmd
		model, cmd = model.Update(key)
		for i := 0; i < 10 && cmd != nil; i++ {
			model, cmd = model.Update(cmd())
		}
	}
	view := func() string { return ansi.Strip(model.View().Content) }
	const sharing = "Allow other AACT installations to use this instance"
	press(tea.KeyPressMsg{Code: tea.KeyEnter})
	press(tea.KeyPressMsg{Code: tea.KeyEnter})
	if !strings.Contains(view(), sharing+": [ ]") {
		t.Fatalf("sharing checkbox missing from instance settings:\n%s", view())
	}
	press(tea.KeyPressMsg{Code: tea.KeyRight})
	press(tea.KeyPressMsg{Code: tea.KeyDown})
	if !strings.Contains(view(), "> "+sharing) {
		t.Fatalf("sharing checkbox cannot be selected:\n%s", view())
	}
	press(tea.KeyPressMsg{Code: tea.KeyEnter})
	press(tea.KeyPressMsg{Code: tea.KeyLeft})
	for i := 0; i < 4 && !strings.Contains(view(), "> Target: wsl"); i++ {
		press(tea.KeyPressMsg{Code: tea.KeyDown})
	}
	if !strings.Contains(view(), "wsl choice") || strings.Contains(view(), sharing) {
		t.Fatalf("target settings show the wrong fields:\n%s", view())
	}
	press(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	assertPolicy(false)
	for i := 0; i < 4 && !strings.Contains(view(), "> Instance settings"); i++ {
		press(tea.KeyPressMsg{Code: tea.KeyUp})
	}
	if !strings.Contains(view(), sharing+": [x]") {
		t.Fatalf("sharing draft was lost when saving a target:\n%s", view())
	}
	press(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	assertPolicy(true)
}

func TestRegistrationOnlyUsesExactSharedRuntime(t *testing.T) {
	ctx := context.Background()
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := catalog.Package{ID: "fixture", Name: "Fixture", Dir: root, Inputs: []catalog.Input{{Name: "port", Type: "integer", Default: int64(18081)}}, MCP: &catalog.MCP{Name: "service", Runtime: "docker", Image: "fixture", Transport: "streamable-http", ContainerPort: 8080, HostPortInput: "port", EndpointPath: "/mcp"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-03-26"}}`)
	}))
	defer server.Close()
	sharedKey := state.NewInstanceKey("11111111111111111111111111111111", "fixture", p.ID, "ota")
	sharedKey.Target, sharedKey.MCPDefinition = "ota", "service"
	privateKey := state.NewInstanceKey("22222222222222222222222222222222", "fixture", p.ID, "ota")
	privateKey.Target, privateKey.MCPDefinition = "ota", "service"
	runtime := &integratedRuntime{store: store, instances: []mcp.Instance{
		{Key: sharedKey, ID: "shared", Status: "running", Ownership: "other-aact", RuntimeShared: true, RegistrationName: "shared-cluster-ota", URL: server.URL + "/mcp"},
		{Key: privateKey, ID: "private", Status: "running", Ownership: "other-aact", RegistrationName: "private-cluster-ota", URL: server.URL + "/private"},
	}}
	probe := agents.DiscoveryProbe{Home: home, GOOS: "linux", Getenv: func(string) string { return "" }, LookPath: func(name string) (string, error) {
		if name == "opencode" {
			return "fixture", nil
		}
		return "", fmt.Errorf("not installed")
	}}
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{Runtime: runtime, DiscoveryProbe: &probe, AgentScopes: map[string]agents.Scope{"opencode": {ID: "opencode", Home: home, ExplicitHome: true}}})
	ref := config.InstanceRef{PackID: "fixture", CapabilityID: p.ID, Name: "ota"}
	if err := svc.CreateInstance(ctx, ref); err != nil {
		t.Fatalf("creating a local same-name instance: %v", err)
	}
	local, err := svc.UISetupPreview(ctx, viewmodel.SetupRequest{Ref: ref})
	if err != nil || local.InstanceOrigin == "observed" || local.Key.InstanceID == sharedKey.InstanceID || local.Key.InstanceID == privateKey.InstanceID {
		t.Fatalf("name-only preview did not prefer the configured local instance: %+v (%v)", local.Key, err)
	}
	ref.InstanceID = sharedKey.InstanceID
	foreign, err := svc.UISetupPreview(ctx, viewmodel.SetupRequest{Ref: ref})
	if err != nil || foreign.InstanceOrigin != "observed" || foreign.Key.InstanceID != sharedKey.InstanceID {
		t.Fatalf("exact shared preview unavailable: %+v (%v)", foreign.Key, err)
	}
	request := viewmodel.RegistrationRequest{Ref: ref, Key: sharedKey, URL: runtime.instances[0].URL, Transport: "streamable-http", AgentIDs: []string{"opencode"}}
	result, err := svc.UIConfigureRegistrations(ctx, request)
	if err != nil || len(result.Changes) != 1 || result.Changes[0].Key != sharedKey || result.Changes[0].RegistrationName != "shared-cluster-ota" {
		t.Fatalf("registration did not use the exact shared runtime: %+v (%v)", result.Changes, err)
	}
	configPath := result.Changes[0].Destination
	if relative, err := filepath.Rel(home, configPath); err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		t.Fatalf("registration destination outside isolated agent home: %s (%v)", configPath, err)
	}
	before, err := os.ReadFile(configPath)
	if err != nil || !strings.Contains(string(before), "shared-cluster-ota") {
		t.Fatalf("shared registration was not written: %v", err)
	}
	request.Ref.InstanceID, request.Key, request.URL = privateKey.InstanceID, privateKey, runtime.instances[1].URL
	if _, err := svc.UIConfigureRegistrations(ctx, request); err == nil {
		t.Fatal("private foreign runtime could be registered")
	}
	after, err := os.ReadFile(configPath)
	if err != nil || string(after) != string(before) {
		t.Fatalf("rejected private runtime changed agent configuration: %v", err)
	}
	runtime.instances[0].RuntimeShared = false
	request.Ref.InstanceID, request.Key, request.URL = sharedKey.InstanceID, sharedKey, runtime.instances[0].URL
	request.AgentIDs = nil
	request.RemoveRegistrations = []viewmodel.RegistrationIdentity{{AgentID: "opencode", Destination: result.Changes[0].Destination}}
	if _, err := svc.UIConfigureRegistrations(ctx, request); err != nil {
		t.Fatalf("could not remove local registration when the owner stopped sharing: %v", err)
	}
}
