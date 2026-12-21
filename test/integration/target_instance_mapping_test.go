package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"

	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/agents"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/app"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/catalog"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/config"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/forms"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/mcp"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/vault"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/viewmodel"
	"github.com/paulharkink/another-agent-capability-toolkit/main/test/internal/vaultfixture"
)

func TestCapabilityTargetInstanceMappingManifest(t *testing.T) {
	for _, tc := range []struct {
		name, section, want string
		invalid             bool
	}{
		{name: "default", want: "per-target"},
		{name: "empty instances section", section: "[instances]\n", want: "per-target"},
		{name: "explicit per target", section: "[instances]\nmapping = \"per-target\"\n", want: "per-target"},
		{name: "shared", section: "[instances]\nmapping = \"shared\"\n", want: "shared"},
		{name: "unsupported mapping", section: "[instances]\nmapping = \"groups\"\n", invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			manifest := "schema_version = 2\nid = \"example\"\nname = \"Example\"\n" + tc.section + "\n[skill]\nname = \"example\"\n"
			if err := os.WriteFile(filepath.Join(dir, "package.toml"), []byte(manifest), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("# Example\n"), 0600); err != nil {
				t.Fatal(err)
			}
			pkg, err := catalog.Load(dir)
			if tc.invalid {
				if err == nil || !strings.Contains(err.Error(), "mapping") {
					t.Fatalf("invalid mapping accepted: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("load manifest: %v", err)
			}
			if got := pkg.InstanceMapping(); got != tc.want {
				t.Fatalf("mapping=%q, want %q", got, tc.want)
			}
		})
	}
}

func TestSharedEntryApprovalCheckboxesStayLinked(t *testing.T) {
	form := forms.NewForm(context.Background(), []catalog.Input{{Name: "share_username", Type: "boolean"}, {Name: "share_password", Type: "boolean"}}, map[string]any{"share_username": false, "share_password": false})
	form.LinkBooleanFields("share_username", "share_password")
	form.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	values := form.Values()
	if values["share_username"] != true || values["share_password"] != true {
		t.Fatal("approving one field did not approve the entire entry")
	}
	form.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	form.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	values = form.Values()
	if values["share_username"] != false || values["share_password"] != false {
		t.Fatal("denying one field did not deny the entire entry")
	}
}

func TestCapabilityManifestDeclaresPrivateAndSharedInputPaths(t *testing.T) {
	dir := t.TempDir()
	manifest := `schema_version = 2
id = "example"
name = "Example"
[skill]
name = "example"
[[inputs]]
name = "private_token"
type = "secret"
vault_path = "ota/token"
[[shared.inputs]]
name = "cluster_password"
type = "secret"
vault_path = "clusters/${target}/password"
`
	if err := os.WriteFile(filepath.Join(dir, "package.toml"), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("# Example\n"), 0600); err != nil {
		t.Fatal(err)
	}
	pkg, err := catalog.Load(dir)
	if err != nil {
		t.Fatalf("load shared inputs: %v", err)
	}
	if len(pkg.Inputs) != 2 || pkg.Inputs[0].VaultPath != "ota/token" || !pkg.Inputs[1].Shared {
		t.Fatalf("private input declaration not loaded")
	}
	if pkg.Shared == nil || len(pkg.Shared.Inputs) != 1 || pkg.Shared.Inputs[0].VaultPath != "clusters/${target}/password" {
		t.Fatalf("shared input declaration not loaded")
	}
	resolved, err := catalog.ResolveExpressions(pkg, map[string]any{}, "prod")
	if err != nil {
		t.Fatalf("resolve selected target: %v", err)
	}
	if resolved.Shared.Inputs[0].VaultPath != "clusters/prod/password" {
		t.Fatalf("target path did not resolve: %q", resolved.Shared.Inputs[0].VaultPath)
	}
}

func TestCapabilityManifestSeparatesInstanceAndTargetInputs(t *testing.T) {
	dir := t.TempDir()
	manifest := `schema_version = 2
id = "example"
name = "Example"
[skill]
name = "example"
[[instance.inputs]]
name = "port"
type = "integer"
default = 8765
[[target.inputs]]
name = "address"
type = "string"
[[target.shared.inputs]]
name = "password"
type = "secret"
vault_path = "hosts/${target}/password"
`
	if err := os.WriteFile(filepath.Join(dir, "package.toml"), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("# Example\n"), 0600); err != nil {
		t.Fatal(err)
	}
	pkg, err := catalog.Load(dir)
	if err != nil {
		t.Fatalf("load scoped input sections: %v", err)
	}
	inputs, err := catalog.ResolveInputDefinitions(pkg, nil, "windows")
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(inputs)
	if err != nil {
		t.Fatal(err)
	}
	var observed []map[string]any
	if err := json.Unmarshal(encoded, &observed); err != nil {
		t.Fatal(err)
	}
	byName := map[string]map[string]any{}
	for _, input := range observed {
		byName[input["name"].(string)] = input
	}
	if byName["port"]["scope"] != "instance" || byName["address"]["scope"] != "target" || byName["password"]["scope"] != "target" || byName["password"]["shared"] != true || byName["password"]["vault_path"] != "hosts/windows/password" {
		t.Fatalf("incorrect scoped inputs: %s", encoded)
	}
	resolved, err := catalog.ResolveExpressions(pkg, nil, "windows")
	if err != nil {
		t.Fatal(err)
	}
	if len(resolved.Inputs) != 3 || resolved.Inputs[0].Scope != "instance" || resolved.Inputs[1].Scope != "target" || !resolved.Inputs[2].Shared || resolved.Inputs[2].VaultPath != "hosts/windows/password" {
		t.Fatalf("full resolution lost input sections: %+v", resolved.Inputs)
	}
}

func TestSharedInstanceSettingsAreIndependentOfTargetSettings(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	p := catalog.Package{ID: "fixture", Name: "Fixture", Dir: root, Instances: &catalog.Instances{Mapping: "shared"}, Inputs: []catalog.Input{{Name: "port", Type: "integer", Scope: "instance", Default: int64(8765)}, {Name: "address", Type: "string", Scope: "target"}}}
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{Runtime: &integratedRuntime{store: store}})
	if err := svc.CreateSharedInstance(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	wsl := config.InstanceRef{PackID: "fixture", CapabilityID: p.ID, Name: "wsl"}
	windows := config.InstanceRef{PackID: "fixture", CapabilityID: p.ID, Name: "windows"}
	for _, ref := range []config.InstanceRef{wsl, windows} {
		if err := svc.CreateInstance(ctx, ref); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.UISaveInputs(ctx, viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: wsl}, Inputs: map[string]any{"port": int64(9999), "address": "http://wsl"}}); err != nil {
		t.Fatal(err)
	}
	if err := svc.UISaveInputs(ctx, viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: windows}, Inputs: map[string]any{"address": "http://windows"}}); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		ref     config.InstanceRef
		address string
	}{{wsl, "http://wsl"}, {windows, "http://windows"}} {
		preview, err := svc.UISetupPreview(ctx, viewmodel.SetupRequest{Ref: item.ref})
		if err != nil {
			t.Fatal(err)
		}
		values := map[string]any{}
		for _, input := range preview.Inputs {
			values[input.Definition.Name] = input.Value
		}
		if values["port"] != int64(9999) || values["address"] != item.address {
			t.Fatalf("%s has incorrect settings: %+v", item.ref.Name, values)
		}
	}
}

func TestSharedInstanceIsExplicitAndCanExistWithoutTargets(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	p := catalog.Package{ID: "fixture", Name: "Fixture", Dir: root, Instances: &catalog.Instances{Mapping: "shared"}}
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{Runtime: &integratedRuntime{store: store}})
	creator, ok := any(svc).(interface {
		CreateSharedInstance(context.Context, string) error
	})
	if !ok {
		t.Fatal("shared instance cannot be created independently of targets")
	}
	if err := svc.CreateInstance(ctx, config.InstanceRef{PackID: "fixture", CapabilityID: p.ID, Name: "wsl"}); err == nil {
		t.Fatal("target was created before the explicit shared instance")
	}
	if err := creator.CreateSharedInstance(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	if err := creator.CreateSharedInstance(ctx, p.ID); err == nil {
		t.Fatal("created a second shared instance")
	}
	records, err := store.Instances()
	if err != nil {
		t.Fatal(err)
	}
	instanceKey, err := store.LocalInstanceKey("fixture", p.ID, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].Key != instanceKey || records[0].Name != "fixture" {
		t.Fatalf("incorrect shared instance record: %+v", records)
	}
	snapshot, err := svc.InstanceSnapshot(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	var observed map[string]any
	if err := json.Unmarshal(encoded, &observed); err != nil {
		t.Fatal(err)
	}
	groups, ok := observed["ManagedInstances"].([]any)
	if !ok || len(groups) != 1 {
		t.Fatalf("explicit instance missing from snapshot: %s", encoded)
	}
	for _, target := range []string{"wsl", "windows"} {
		if err := svc.CreateInstance(ctx, config.InstanceRef{PackID: "fixture", CapabilityID: p.ID, Name: target}); err != nil {
			t.Fatal(err)
		}
	}
	snapshot, err = svc.InstanceSnapshot(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err = json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(encoded, &observed); err != nil {
		t.Fatal(err)
	}
	groups, ok = observed["ManagedInstances"].([]any)
	if !ok || len(groups) != 1 {
		t.Fatalf("targets created extra instances: %s", encoded)
	}
	group, ok := groups[0].(map[string]any)
	if !ok {
		t.Fatalf("invalid instance snapshot: %s", encoded)
	}
	targets, ok := group["Targets"].([]any)
	if !ok || len(targets) != 2 {
		t.Fatalf("instance does not contain both targets: %s", encoded)
	}
}

func TestSharedInstanceSettingsCanBeSavedBeforeAnyTarget(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	p := catalog.Package{ID: "fixture", Name: "Fixture", Dir: root, Instances: &catalog.Instances{Mapping: "shared"}, Inputs: []catalog.Input{{Name: "port", Type: "integer", Scope: "instance", Default: int64(8765)}}}
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{Runtime: &integratedRuntime{store: store}})
	if err := svc.CreateSharedInstance(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	ref := config.InstanceRef{PackID: "fixture", CapabilityID: p.ID, Name: p.ID}
	result, err := svc.UISaveInstanceSettings(ctx, viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref, InstanceOnly: true}, Inputs: map[string]any{"port": int64(9999)}, DestinationIDs: []string{}})
	if err != nil || !result.Saved {
		t.Fatalf("save instance without targets: %+v %v", result, err)
	}
	preview, err := svc.PreviewSharedInstance(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(preview.Inputs) != 1 || preview.Inputs[0].Value != int64(9999) {
		t.Fatalf("saved instance setting not shown: %+v", preview.Inputs)
	}
}

func TestSharedInstanceAgentAccessCanBeSavedBeforeAnyTarget(t *testing.T) {
	ctx := context.Background()
	root, home := t.TempDir(), t.TempDir()
	p := catalog.Package{ID: "fixture", Name: "Fixture", Dir: root, Instances: &catalog.Instances{Mapping: "shared"}, Inputs: []catalog.Input{{Name: "port", Type: "integer", Scope: "instance", Default: int64(8765)}}, MCP: &catalog.MCP{Name: "service", Runtime: "docker", Image: "fixture", Transport: "streamable-http", ContainerPort: 8080, HostPortInput: "port", EndpointPath: "/mcp"}}
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	probe := agents.DiscoveryProbe{Home: home, GOOS: "linux", Getenv: func(string) string { return "" }, LookPath: func(name string) (string, error) {
		if name == "opencode" {
			return "fixture", nil
		}
		return "", fmt.Errorf("not installed")
	}}
	runtime := &integratedRuntime{store: store}
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{Runtime: runtime, DiscoveryProbe: &probe, AgentScopes: map[string]agents.Scope{"opencode": {ID: "opencode", Home: home, ExplicitHome: true}}})
	if err := svc.CreateSharedInstance(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	ref := config.InstanceRef{PackID: "fixture", CapabilityID: p.ID, Name: p.ID}
	request := viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref, InstanceOnly: true}, Inputs: map[string]any{"port": int64(9999)}, DestinationIDs: []string{"opencode"}}
	result, err := svc.UISaveInstanceSettings(ctx, request)
	if err != nil {
		t.Fatalf("save instance and agent before targets: %+v %v", result, err)
	}
	data, err := os.ReadFile(filepath.Join(home, ".config", "opencode", "opencode.jsonc"))
	if err != nil || !strings.Contains(string(data), "9999") {
		t.Fatalf("agent config does not contain instance address: %v", err)
	}
	if len(runtime.instances) != 0 {
		t.Fatal("saving started a runtime")
	}
	target := config.InstanceRef{PackID: "fixture", CapabilityID: p.ID, Name: "windows"}
	if err := svc.CreateInstance(ctx, target); err != nil {
		t.Fatal(err)
	}
	preview, err := svc.UISetupPreview(ctx, viewmodel.SetupRequest{Ref: target})
	if err != nil {
		t.Fatal(err)
	}
	for _, destination := range preview.Destinations {
		if destination.ID == "opencode" && destination.Selected {
			return
		}
	}
	t.Fatal("agent access saved on the instance was not selected when viewing its target")
}

func TestSharedInstanceResolvesInputExpressionsBeforeFirstTarget(t *testing.T) {
	root := t.TempDir()
	manifest := `schema_version = 2
id = "fixture"
name = "Fixture"
[skill]
name = "fixture"
[instances]
mapping = "shared"
[[instance.inputs]]
name = "base"
type = "string"
default = "local"
[[instance.inputs]]
name = "derived"
type = "string"
default = "${inputs.base}-suffix"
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
	ctx := context.Background()
	if err := svc.CreateSharedInstance(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	preview, err := svc.PreviewSharedInstance(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range preview.Inputs {
		if input.Definition.Name == "derived" && input.Value == "local-suffix" {
			return
		}
	}
	t.Fatalf("instance default expression was not resolved: %+v", preview.Inputs)
}

func TestProfileLaunchStartsSharedInstanceOnceForMultipleTargets(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := catalog.Package{ID: "fixture", Name: "Fixture", Dir: root, Instances: &catalog.Instances{Mapping: "shared"}, MCP: &catalog.MCP{Name: "service", Runtime: "docker", Image: "fixture", Transport: "streamable-http", ContainerPort: 8080, HostPortInput: "port", EndpointPath: "/mcp"}}
	runtime := &rotatingRuntime{store: store}
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{Runtime: runtime})
	if err := svc.CreateSharedInstance(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"wsl", "windows"} {
		if err := svc.CreateInstance(ctx, config.InstanceRef{PackID: "fixture", CapabilityID: p.ID, Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SaveGroupProfile(state.GroupProfile{PackID: "fixture", Name: "both", Members: []state.GroupProfileMember{{CapabilityID: "fixture", InstanceName: "wsl"}, {CapabilityID: "fixture", InstanceName: "windows"}}}); err != nil {
		t.Fatal(err)
	}
	results, err := svc.UIGroupProfileLaunch(ctx, "both")
	if err != nil {
		t.Fatal(err)
	}
	if runtime.starts != 1 {
		t.Fatalf("profile started the one shared instance %d times: %+v", runtime.starts, results)
	}
	if len(results) != 2 || results[0].Status != "ready" || results[1].Status != "ready" {
		t.Fatalf("profile did not report both target members ready: %+v", results)
	}
}

func TestSharedInstancePortDoesNotDependOnTargetDefaults(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	profileRoot := filepath.Join(root, "environments")
	if err := os.MkdirAll(filepath.Join(profileRoot, "fixture"), 0700); err != nil {
		t.Fatal(err)
	}
	for name, port := range map[string]string{"wsl": "1111", "windows": "2222"} {
		if err := os.WriteFile(filepath.Join(profileRoot, "fixture", name+".toml"), []byte("[inputs]\nport = "+port+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	p := catalog.Package{ID: "fixture", Name: "Fixture", Dir: root, Instances: &catalog.Instances{Mapping: "shared"}, Inputs: []catalog.Input{{Name: "port", Type: "integer", Scope: "instance", Default: int64(8765)}}}
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: profileRoot, Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{Runtime: &integratedRuntime{store: store}})
	for _, name := range []string{"wsl", "windows"} {
		ref := config.InstanceRef{PackID: "fixture", CapabilityID: "fixture", Name: name}
		preview, err := svc.UISetupPreview(ctx, viewmodel.SetupRequest{Ref: ref})
		if err != nil {
			t.Fatal(err)
		}
		if len(preview.Inputs) != 1 || preview.Inputs[0].Value != int64(8765) {
			t.Fatalf("instance port depended on target %s: %+v", name, preview.Inputs)
		}
	}
}

func TestSharedInstanceSecretIsAvailableFromEveryTarget(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	p := catalog.Package{ID: "fixture", Name: "Fixture", Dir: root, Instances: &catalog.Instances{Mapping: "shared"}, Inputs: []catalog.Input{{Name: "token", Type: "secret", Scope: "instance"}}}
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	secrets, err := vaultfixture.Open(filepath.Join(t.TempDir(), "credentials.kdbx"), []byte("fixture-vault-password"))
	if err != nil {
		t.Fatal(err)
	}
	store.SetSecretBackend(secrets)
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{Runtime: &integratedRuntime{store: store}})
	if err := svc.CreateSharedInstance(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	wsl := config.InstanceRef{PackID: "fixture", CapabilityID: p.ID, Name: "wsl"}
	windows := config.InstanceRef{PackID: "fixture", CapabilityID: p.ID, Name: "windows"}
	for _, ref := range []config.InstanceRef{wsl, windows} {
		if err := svc.CreateInstance(ctx, ref); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.UISaveInputs(ctx, viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: wsl}, Inputs: map[string]any{"token": "synthetic-instance-secret"}}); err != nil {
		t.Fatal(err)
	}
	fields, err := secrets.EntryFields([]string{"fixture", "instance", "fixture"})
	if err != nil || fields["token"] != "synthetic-instance-secret" {
		t.Fatalf("instance secret was not stored in its instance entry: %v", err)
	}
	preview, err := svc.UISetupPreview(ctx, viewmodel.SetupRequest{Ref: windows})
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range preview.Inputs {
		if input.Definition.Name == "token" && input.SecretSaved {
			return
		}
	}
	t.Fatal("instance secret was not available from the other target")
}

func TestOneToOneInstanceAndTargetSecretsUseTheirOwnDefaultEntries(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	p := catalog.Package{ID: "fixture", Name: "Fixture", Dir: root, Inputs: []catalog.Input{{Name: "local_token", Type: "secret", Scope: "instance"}, {Name: "remote_password", Type: "secret", Scope: "target"}}}
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	secrets, err := vaultfixture.Open(filepath.Join(t.TempDir(), "credentials.kdbx"), []byte("fixture-vault-password"))
	if err != nil {
		t.Fatal(err)
	}
	store.SetSecretBackend(secrets)
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{Runtime: &integratedRuntime{store: store}})
	ref := config.InstanceRef{PackID: "fixture", CapabilityID: p.ID, Name: "ota"}
	if err := svc.CreateInstance(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if err := svc.UISaveInputs(ctx, viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref}, Inputs: map[string]any{"local_token": "synthetic-instance", "remote_password": "synthetic-target"}}); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		path        []string
		name, value string
	}{{[]string{"fixture", "instance", "ota"}, "local_token", "synthetic-instance"}, {[]string{"fixture", "target", "ota"}, "remote_password", "synthetic-target"}} {
		fields, err := secrets.EntryFields(item.path)
		if err != nil || fields[item.name] != item.value {
			t.Fatalf("secret was not stored in its expected entry: %v", err)
		}
	}
}

func TestSavingInstanceSettingsWithoutAgentsDoesNotStartRuntime(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	p := catalog.Package{ID: "fixture", Name: "Fixture", Dir: root, Inputs: []catalog.Input{{Name: "port", Type: "integer", Scope: "instance", Default: int64(8765)}}}
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runtime := &integratedRuntime{store: store}
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{Runtime: runtime})
	ref := config.InstanceRef{PackID: "fixture", CapabilityID: p.ID, Name: "ota"}
	if err := svc.CreateInstance(ctx, ref); err != nil {
		t.Fatal(err)
	}
	backend, ok := any(svc).(interface {
		UISaveInstanceSettings(context.Context, viewmodel.SetupInstallRequest) (viewmodel.OperationResult, error)
	})
	if !ok {
		t.Fatal("instance settings and agent access cannot be saved together")
	}
	result, err := backend.UISaveInstanceSettings(ctx, viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref}, Inputs: map[string]any{"port": int64(9999)}, DestinationIDs: []string{}})
	if err != nil || !result.Saved {
		t.Fatalf("save settings without agents: %+v %v", result, err)
	}
	if len(runtime.instances) != 0 {
		t.Fatal("saving settings started a runtime")
	}
	preview, err := svc.UISetupPreview(ctx, viewmodel.SetupRequest{Ref: ref})
	if err != nil {
		t.Fatal(err)
	}
	if len(preview.Inputs) != 1 || preview.Inputs[0].Value != int64(9999) {
		t.Fatalf("instance setting was not saved: %+v", preview.Inputs)
	}
}

func TestSavingInstanceSettingsReconcilesAgentAccessWithoutStarting(t *testing.T) {
	for _, mapping := range []string{"per-target", "shared"} {
		t.Run(mapping, func(t *testing.T) {
			ctx := context.Background()
			root, home := t.TempDir(), t.TempDir()
			p := catalog.Package{ID: "fixture", Name: "Fixture", Dir: root, Inputs: []catalog.Input{{Name: "port", Type: "integer", Scope: "instance", Default: int64(8765)}}, MCP: &catalog.MCP{Name: "service", Runtime: "docker", Image: "fixture", Transport: "streamable-http", ContainerPort: 8080, HostPortInput: "port", EndpointPath: "/mcp"}}
			if mapping == "shared" {
				p.Instances = &catalog.Instances{Mapping: "shared"}
			}
			store, err := state.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			runtime := &integratedRuntime{store: store}
			probe := agents.DiscoveryProbe{Home: home, GOOS: "linux", Getenv: func(string) string { return "" }, LookPath: func(name string) (string, error) {
				if name == "opencode" {
					return "fixture", nil
				}
				return "", fmt.Errorf("not installed")
			}}
			svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{Runtime: runtime, DiscoveryProbe: &probe, AgentScopes: map[string]agents.Scope{"opencode": {ID: "opencode", Home: home, ExplicitHome: true}}})
			if mapping == "shared" {
				if err := svc.CreateSharedInstance(ctx, p.ID); err != nil {
					t.Fatal(err)
				}
			}
			ref := config.InstanceRef{PackID: "fixture", CapabilityID: p.ID, Name: "ota"}
			if err := svc.CreateInstance(ctx, ref); err != nil {
				t.Fatal(err)
			}
			request := viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref}, Inputs: map[string]any{"port": int64(9876)}, DestinationIDs: []string{"opencode"}}
			if result, err := svc.UISaveInstanceSettings(ctx, request); err != nil {
				t.Fatalf("save and register: %+v %v", result, err)
			}
			configPath := filepath.Join(home, ".config", "opencode", "opencode.jsonc")
			data, err := os.ReadFile(configPath)
			if err != nil || !strings.Contains(string(data), "9876") {
				t.Fatalf("agent config missing saved address: %v", err)
			}
			if mapping == "shared" {
				other := config.InstanceRef{PackID: "fixture", CapabilityID: p.ID, Name: "windows"}
				if err := svc.CreateInstance(ctx, other); err != nil {
					t.Fatal(err)
				}
				request.Ref = other
				request.Inputs["port"] = int64(9999)
				if result, err := svc.UISaveInstanceSettings(ctx, request); err != nil {
					t.Fatalf("save through another target: %+v %v", result, err)
				}
				data, err = os.ReadFile(configPath)
				if err != nil || !strings.Contains(string(data), "9999") || strings.Contains(string(data), "9876") {
					t.Fatalf("shared agent config did not follow instance setting: %v", err)
				}
			}
			request.DestinationIDs = []string{}
			if result, err := svc.UISaveInstanceSettings(ctx, request); err != nil {
				t.Fatalf("save and remove agent: %+v %v", result, err)
			}
			data, err = os.ReadFile(configPath)
			if err != nil || strings.Contains(string(data), "9876") || strings.Contains(string(data), "9999") {
				t.Fatalf("agent registration remains after deselection: %v", err)
			}
			if len(runtime.instances) != 0 {
				t.Fatal("saving started a runtime")
			}
		})
	}
}

func TestVaultInputPathsStayInsideTheirRequiredRoot(t *testing.T) {
	input := catalog.Input{Name: "password", Type: "secret", VaultPath: "clusters/${target}/password"}
	for _, item := range []struct {
		name             string
		shared, approved bool
		want             string
	}{
		{"approved shared", true, true, "shared/clusters/ota/password"},
		{"denied shared", true, false, "eve/clusters/ota/password"},
		{"private", false, false, "eve/clusters/ota/password"},
	} {
		path, err := config.ResolveVaultInputPath("eve", "ota", input, item.shared, item.approved)
		if err != nil {
			t.Fatalf("%s: %v", item.name, err)
		}
		if path != item.want {
			t.Fatalf("%s resolved to %q", item.name, path)
		}
	}
	for _, bad := range []string{"../adam/password", "/adam/password", "clusters/${target}/../password", `clusters\adam\password`} {
		input.VaultPath = bad
		if _, err := config.ResolveVaultInputPath("eve", "ota", input, false, false); err == nil {
			t.Fatalf("accepted escaping path %q", bad)
		}
	}
	input.VaultPath = ""
	path, err := config.ResolveVaultInputPath("eve", "ota", input, false, false)
	if err != nil || path != "eve/target/ota/password" {
		t.Fatalf("default path=%q err=%v", path, err)
	}
}

func TestResolvedVaultBindingsPersistWithInstanceConfiguration(t *testing.T) {
	root := t.TempDir()
	store, err := state.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	key := fixtureTargetKey(t, store, "fixture", "eve", "ota")
	if err := store.SaveAnswers(key, map[string]any{"region": "eu"}); err != nil {
		t.Fatal(err)
	}
	bindings := map[string]state.VaultInputBinding{"password": {Path: "shared/clusters/ota/password", RequestedSharedPath: "shared/clusters/ota/password", SharedApproved: true}}
	if err := store.SaveVaultInputBindings(key, bindings); err != nil {
		t.Fatal(err)
	}
	store, err = state.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	actual, err := store.VaultInputBindings(key)
	if err != nil || actual["password"] != bindings["password"] {
		t.Fatalf("instance binding did not persist: %v", err)
	}
	answers, err := store.Answers(key)
	if err != nil || answers["region"] != "eu" {
		t.Fatalf("existing answer was not preserved: %v", err)
	}
	if err := store.SaveAnswers(key, map[string]any{"region": "us"}); err != nil {
		t.Fatal(err)
	}
	actual, err = store.VaultInputBindings(key)
	if err != nil || actual["password"] != bindings["password"] {
		t.Fatalf("saving ordinary answers lost the binding: %v", err)
	}
}

func TestSavingInstanceResolvesPrivateVaultPath(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	secrets, err := vaultfixture.Open(filepath.Join(t.TempDir(), "credentials.kdbx"), []byte("fixture-vault-password"))
	if err != nil {
		t.Fatal(err)
	}
	store.SetSecretBackend(secrets)
	p := catalog.Package{ID: "eve", Name: "Eve", Dir: root, Inputs: []catalog.Input{{Name: "password", Type: "secret", VaultPath: "services/${target}/secret"}}, MCP: &catalog.MCP{Name: "service", Image: "fixture", Runtime: "docker", Transport: "streamable-http", ContainerPort: 8765, EndpointPath: "/mcp"}}
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{Runtime: &integratedRuntime{store: store}})
	ref := config.InstanceRef{PackID: "fixture", CapabilityID: "eve", Name: "ota"}
	if err := svc.CreateInstance(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if err := svc.UISaveInputs(ctx, viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref}, Inputs: map[string]any{"password": "synthetic-password"}}); err != nil {
		t.Fatal(err)
	}
	key, err := store.ResolveInstanceKey("fixture", "eve", "ota")
	if err != nil {
		t.Fatal(err)
	}
	bindings, err := store.VaultInputBindings(key)
	if err != nil || bindings["password"].Path != "eve/services/ota/secret" {
		t.Fatalf("resolved private binding not saved: %v", err)
	}
	fields, err := secrets.EntryFields([]string{"eve", "services", "ota"})
	if err != nil || fields["secret"] != "synthetic-password" {
		t.Fatalf("value not saved at resolved private path: %v", err)
	}
}

func TestSharedInputsDefaultPrivateAndCanBeApprovedByEntry(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	manifest := `schema_version = 2
id = "eve"
name = "Eve"
[mcp]
name = "service"
image = "fixture"
runtime = "docker"
transport = "streamable-http"
container_port = 8765
endpoint_path = "/mcp"
[[shared.inputs]]
name = "username"
type = "string"
vault_path = "clusters/${target}/username"
[[shared.inputs]]
name = "password"
type = "secret"
vault_path = "clusters/${target}/password"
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
	secrets, err := vaultfixture.Open(filepath.Join(t.TempDir(), "credentials.kdbx"), []byte("fixture-vault-password"))
	if err != nil {
		t.Fatal(err)
	}
	store.SetSecretBackend(secrets)
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{Runtime: &integratedRuntime{store: store}})
	ref := config.InstanceRef{PackID: "fixture", CapabilityID: "eve", Name: "ota"}
	if err := svc.CreateInstance(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if err := svc.UISaveInputs(ctx, viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref}, Inputs: map[string]any{"username": "synthetic-user", "password": "synthetic-private"}}); err != nil {
		t.Fatal(err)
	}
	key, err := store.ResolveInstanceKey("fixture", "eve", "ota")
	if err != nil {
		t.Fatal(err)
	}
	bindings, err := store.VaultInputBindings(key)
	if err != nil {
		t.Fatal(err)
	}
	if bindings["password"].SharedApproved || bindings["password"].Path != "eve/clusters/ota/password" {
		t.Fatalf("unapproved input did not remain private: %+v", bindings["password"])
	}
	privateFields, err := secrets.EntryFields([]string{"eve", "clusters", "ota"})
	if err != nil || privateFields["username"] != "synthetic-user" {
		t.Fatalf("non-secret shared input did not use private Vault field: %v", err)
	}
	if err := svc.UISaveInputs(ctx, viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref}, SharedApprovals: map[string]viewmodel.SharedInputApproval{"username": {Path: "shared/clusters/ota/username", Allowed: true}, "password": {Path: "shared/clusters/ota/password", Allowed: true}}}); err != nil {
		t.Fatal(err)
	}
	bindings, err = store.VaultInputBindings(key)
	if err != nil {
		t.Fatal(err)
	}
	if !bindings["username"].SharedApproved || !bindings["password"].SharedApproved || bindings["password"].Path != "shared/clusters/ota/password" {
		t.Fatal("shared entry approval was not persisted")
	}
	shared, err := secrets.EntryFields([]string{"shared", "clusters", "ota"})
	if err != nil || len(shared) != 0 {
		t.Fatalf("approving access unexpectedly copied values: %v", err)
	}
	if err := secrets.SaveEntryFields([]string{"shared", "clusters", "ota"}, map[string]any{"password": "synthetic-old-shared"}, nil); err != nil {
		t.Fatal(err)
	}
	updated := strings.ReplaceAll(manifest, "clusters/${target}/", "changed/${target}/")
	if err := os.WriteFile(filepath.Join(root, "package.toml"), []byte(updated), 0600); err != nil {
		t.Fatal(err)
	}
	changed, err := catalog.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	svc = app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{changed}}.LegacySource(), store, app.Options{Runtime: &integratedRuntime{store: store}})
	preview, err := svc.UISetupPreview(ctx, viewmodel.SetupRequest{Ref: ref})
	if err != nil {
		t.Fatalf("preview changed path: %v", err)
	}
	for _, input := range preview.Inputs {
		if input.Definition.Shared && (input.SharedApproved || !strings.HasPrefix(input.SharedPath, "shared/changed/ota/")) {
			t.Fatalf("changed path did not reset its approval: %+v", input)
		}
		if input.Definition.Name == "password" && input.SecretSaved {
			t.Fatal("preview used the old shared password after the path changed")
		}
	}
	if _, err := svc.RunInstanceMCP(ctx, "start", app.InstanceRequest{Ref: ref}, "service"); err != nil {
		t.Fatalf("start after shared path change: %v", err)
	}
	bindings, err = store.VaultInputBindings(key)
	if err != nil {
		t.Fatal(err)
	}
	if bindings["password"].SharedApproved || bindings["password"].Path != "eve/changed/ota/password" {
		t.Fatalf("changed shared path retained approval: %+v", bindings["password"])
	}
}

func TestVaultMappedBooleanInputRoundTrips(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	p := catalog.Package{ID: "eve", Name: "Eve", Dir: root, Inputs: []catalog.Input{{Name: "enabled", Type: "boolean", VaultPath: "settings/${target}/enabled"}}}
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	secrets, err := vaultfixture.Open(filepath.Join(t.TempDir(), "credentials.kdbx"), []byte("fixture-vault-password"))
	if err != nil {
		t.Fatal(err)
	}
	store.SetSecretBackend(secrets)
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{Runtime: &integratedRuntime{store: store}})
	ref := config.InstanceRef{PackID: "fixture", CapabilityID: "eve", Name: "ota"}
	if err := svc.CreateInstance(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if err := svc.UISaveInputs(ctx, viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref}, Inputs: map[string]any{"enabled": true}}); err != nil {
		t.Fatal(err)
	}
	fields, err := secrets.EntryFields([]string{"eve", "settings", "ota"})
	if err != nil || fields["enabled"] != "true" {
		t.Fatalf("boolean was not stored in its KeePass field: %v", err)
	}
	preview, err := svc.UISetupPreview(ctx, viewmodel.SetupRequest{Ref: ref})
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range preview.Inputs {
		if input.Definition.Name == "enabled" && input.Value == true {
			return
		}
	}
	t.Fatal("boolean input did not round-trip")
}

func TestDifferentCapabilitiesCanUseSameApprovedVaultEntry(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	packages := []catalog.Package{}
	for _, name := range []string{"eve", "adam"} {
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		manifest := "schema_version = 2\nid = \"" + name + "\"\nname = \"" + name + "\"\n[skill]\nname = \"" + name + "\"\n[[shared.inputs]]\nname = \"password\"\ntype = \"secret\"\nvault_path = \"clusters/${target}/password\"\n"
		if err := os.WriteFile(filepath.Join(dir, "package.toml"), []byte(manifest), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("# fixture\n"), 0600); err != nil {
			t.Fatal(err)
		}
		p, err := catalog.Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		packages = append(packages, p)
	}
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	secrets, err := vaultfixture.Open(filepath.Join(t.TempDir(), "credentials.kdbx"), []byte("fixture-vault-password"))
	if err != nil {
		t.Fatal(err)
	}
	store.SetSecretBackend(secrets)
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: packages}.LegacySource(), store, app.Options{Runtime: &integratedRuntime{store: store}})
	for _, capability := range []string{"eve", "adam"} {
		ref := config.InstanceRef{PackID: "fixture", CapabilityID: capability, Name: "ota"}
		if err := svc.CreateInstance(ctx, ref); err != nil {
			t.Fatal(err)
		}
		request := viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref}, SharedApprovals: map[string]viewmodel.SharedInputApproval{"password": {Path: "shared/clusters/ota/password", Allowed: true}}}
		if capability == "eve" {
			request.Inputs = map[string]any{"password": "synthetic-shared-value"}
		}
		if err := svc.UISaveInputs(ctx, request); err != nil {
			t.Fatalf("configure %s: %v", capability, err)
		}
	}
	key, err := store.ResolveInstanceKey("fixture", "adam", "ota")
	if err != nil {
		t.Fatal(err)
	}
	values, err := store.SecretInputs(key)
	if err != nil || values["password"] != "synthetic-shared-value" {
		t.Fatalf("second capability could not use approved shared field: %v", err)
	}
	ref := config.InstanceRef{PackID: "fixture", CapabilityID: "adam", Name: "ota"}
	request := viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref}, SharedApprovals: map[string]viewmodel.SharedInputApproval{"password": {Path: "shared/clusters/ota/password", Allowed: false}}}
	if err := svc.UISaveInputs(ctx, request); err != nil {
		t.Fatalf("deny shared access: %v", err)
	}
	values, err = store.SecretInputs(key)
	if err != nil || len(values) != 0 {
		t.Fatalf("denied input did not use an independent private value: %v", err)
	}
	entries, _, err := store.VaultEntriesForInputs(key, []string{"password"})
	if err != nil || len(entries) != 1 || strings.Join(entries[0], "/") != "adam/clusters/ota" {
		t.Fatalf("denied shared entry remained in runtime access: %v", err)
	}
	shared, err := secrets.EntryFields([]string{"shared", "clusters", "ota"})
	if err != nil || shared["password"] != "synthetic-shared-value" {
		t.Fatalf("denying access modified the shared entry: %v", err)
	}
}

type livePolicyRuntime struct {
	*integratedRuntime
	api     *vault.API
	key     state.Key
	running bool
}

func (r *livePolicyRuntime) List(context.Context) ([]mcp.Instance, error) {
	if !r.running {
		return nil, nil
	}
	return []mcp.Instance{{Key: r.key, ID: "fixture-container", Status: "running", Ownership: "local"}}, nil
}
func (r *livePolicyRuntime) UpdateVaultAccess(_ context.Context, _ state.Key, entries [][]string, inputs map[string]string) error {
	return r.api.UpdateContainerEntryAccess("fixture-container", entries, inputs)
}

func TestSavingDeniedSharedAccessUpdatesRunningVaultToken(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	manifest := `schema_version = 2
id = "eve"
name = "Eve"
[mcp]
name = "service"
image = "fixture"
runtime = "docker"
transport = "streamable-http"
container_port = 8765
endpoint_path = "/mcp"
vault_secret_env_inputs = { PASSWORD = "password" }
[[shared.inputs]]
name = "password"
type = "secret"
vault_path = "clusters/${target}/password"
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
	secrets, err := vaultfixture.Open(filepath.Join(t.TempDir(), "credentials.kdbx"), []byte("fixture-vault-password"))
	if err != nil {
		t.Fatal(err)
	}
	store.SetSecretBackend(secrets)
	api := vault.NewAPI(secrets, nil)
	key := fixtureTargetKey(t, store, "fixture", "eve", "ota")
	runtime := &livePolicyRuntime{integratedRuntime: &integratedRuntime{store: store}, api: api, key: fixtureRuntimeKey(t, store, "fixture", "eve", "ota", "service")}
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{Runtime: runtime})
	ref := config.InstanceRef{PackID: "fixture", CapabilityID: "eve", Name: "ota"}
	if err := svc.CreateInstance(ctx, ref); err != nil {
		t.Fatal(err)
	}
	request := viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref}, SharedApprovals: map[string]viewmodel.SharedInputApproval{"password": {Path: "shared/clusters/ota/password", Allowed: true}}}
	if err := svc.UISaveInputs(ctx, request); err != nil {
		t.Fatal(err)
	}
	token, err := api.IssueEntryToken(key.ID(), [][]string{{"shared", "clusters", "ota"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := api.BindTokenContainer(token, "fixture-container"); err != nil {
		t.Fatal(err)
	}
	runtime.running = true
	request.SharedApprovals["password"] = viewmodel.SharedInputApproval{Path: "shared/clusters/ota/password", Allowed: false}
	if err := svc.UISaveInputs(ctx, request); err != nil {
		t.Fatal(err)
	}
	httpRequest := httptest.NewRequest(http.MethodGet, "/v1/entries/shared/clusters/ota", nil)
	httpRequest.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	api.ServeHTTP(response, httpRequest)
	if response.Code != http.StatusForbidden {
		t.Fatalf("denied entry is still accessible using running token: %d", response.Code)
	}
}

func TestSharedTargetsUseOneRuntime(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p := catalog.Package{ID: "shared-example", Name: "Shared Example", Dir: root, Instances: &catalog.Instances{Mapping: "shared"}, MCP: &catalog.MCP{Name: "service", Image: "fixture", Runtime: "docker", Transport: "streamable-http", ContainerPort: 8765, EndpointPath: "/mcp"}}
	runtime := &integratedRuntime{store: store}
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{Runtime: runtime})
	if err := svc.CreateSharedInstance(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"wsl", "windows"} {
		ref := config.InstanceRef{PackID: "fixture", CapabilityID: p.ID, Name: name}
		if err := svc.CreateInstance(ctx, ref); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.RunInstanceMCP(ctx, "start", app.InstanceRequest{Ref: ref}, "service"); err != nil {
			t.Fatalf("start target %s: %v", name, err)
		}
	}
	running, err := runtime.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(running) != 1 {
		t.Fatalf("two targets must share one runtime; observed %d", len(running))
	}
	if _, err := svc.RemoveInstance(ctx, app.InstanceRequest{Ref: config.InstanceRef{PackID: "fixture", CapabilityID: p.ID, Name: "windows", InstanceID: running[0].Key.InstanceID}}); err != nil {
		t.Fatal(err)
	}
	afterRemoval, err := runtime.List(ctx)
	if err != nil || len(afterRemoval) != 1 || afterRemoval[0].ID != running[0].ID || afterRemoval[0].Status != "running" {
		t.Fatalf("removing one target disrupted the shared runtime: %+v (%v)", afterRemoval, err)
	}
	snapshot, err := svc.InstanceSnapshot(ctx, p.ID)
	if err != nil || len(snapshot.ManagedInstances) != 1 || len(snapshot.ManagedInstances[0].Targets) != 1 || snapshot.ManagedInstances[0].Targets[0].Ref.Name != "wsl" {
		t.Fatalf("shared instance or its remaining target was removed: %+v (%v)", snapshot.ManagedInstances, err)
	}
}

func TestTargetToRuntimeMapping(t *testing.T) {
	targets := []config.InstanceRef{{PackID: "fixture", CapabilityID: "polyrepo", Name: "wsl"}, {PackID: "fixture", CapabilityID: "polyrepo", Name: "windows"}}
	for _, tc := range []struct {
		name, mapping string
		wantCount     int
	}{
		{name: "default", wantCount: 2},
		{name: "per target", mapping: "per-target", wantCount: 2},
		{name: "shared", mapping: "shared", wantCount: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := catalog.Package{ID: "polyrepo", Name: "Polyrepo"}
			if tc.mapping != "" {
				p.Instances = &catalog.Instances{Mapping: tc.mapping}
			}
			groups, err := config.TargetInstances(p, targets)
			if err != nil {
				t.Fatal(err)
			}
			if len(groups) != tc.wantCount {
				t.Fatalf("instances=%+v", groups)
			}
			if tc.mapping == "shared" {
				if groups[0].Name != "Polyrepo" || len(groups[0].Targets) != 2 || groups[0].Targets[0].Name != "wsl" || groups[0].Targets[1].Name != "windows" {
					t.Fatalf("shared instance=%+v", groups[0])
				}
			} else if groups[0].Name != "wsl" || len(groups[0].Targets) != 1 || groups[1].Name != "windows" || len(groups[1].Targets) != 1 {
				t.Fatalf("per-target instances=%+v", groups)
			}
		})
	}
}

type sharedConfigRuntime struct {
	store    *state.Store
	endpoint string
	data     []byte
}

func (r *sharedConfigRuntime) Start(_ context.Context, key state.Key, spec mcp.RunSpec) (mcp.Instance, error) {
	var data []byte
	for _, mount := range spec.Mounts {
		if mount.Destination != "/run/aact-config" {
			continue
		}
		if !mount.ReadOnly {
			return mcp.Instance{}, errors.New("shared target configuration must be read-only")
		}
		var err error
		data, err = os.ReadFile(filepath.Join(mount.Source, "targets.json"))
		if err != nil {
			return mcp.Instance{}, err
		}
	}
	if data == nil {
		return mcp.Instance{}, errors.New("shared target configuration was not supplied")
	}
	r.data = data
	return mcp.Instance{Key: key, ID: key.ID(), Status: "running", Ownership: "local", URL: r.endpoint}, nil
}
func (r *sharedConfigRuntime) Stop(context.Context, state.Key) error        { return nil }
func (r *sharedConfigRuntime) List(context.Context) ([]mcp.Instance, error) { return nil, nil }
func (r *sharedConfigRuntime) Logs(context.Context, state.Key) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("")), nil
}

func TestSharedRuntimeReceivesEveryTargetConfiguration(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	secrets, err := vaultfixture.Open(filepath.Join(t.TempDir(), "vault.kdbx"), []byte("fixture-vault-password"))
	if err != nil {
		t.Fatal(err)
	}
	store.SetSecretBackend(secrets)
	runtime := &sharedConfigRuntime{store: store}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write(runtime.data)
	}))
	defer server.Close()
	runtime.endpoint = server.URL
	p := catalog.Package{ID: "polyrepo", Name: "Polyrepo", Dir: root, Instances: &catalog.Instances{Mapping: "shared"}, Inputs: []catalog.Input{{Name: "address", Type: "string"}, {Name: "password", Type: "secret"}}, MCP: &catalog.MCP{Name: "service", Image: "fixture", Runtime: "docker", Transport: "streamable-http", ContainerPort: 8765, EndpointPath: "/mcp", VaultSecretEnvInputs: map[string]string{"PASSWORD": "password"}}}
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{Runtime: runtime})
	if err := svc.CreateSharedInstance(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct{ name, address, password string }{{"wsl", "http://wsl:1111", "secret-wsl"}, {"windows", "http://windows:2222", "secret-windows"}} {
		ref := config.InstanceRef{PackID: "fixture", CapabilityID: p.ID, Name: item.name}
		if err := svc.CreateInstance(ctx, ref); err != nil {
			t.Fatal(err)
		}
		if err := svc.UISaveInputs(ctx, viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref}, Inputs: map[string]any{"address": item.address, "password": item.password}}); err != nil {
			t.Fatal(err)
		}
	}
	ref := config.InstanceRef{PackID: "fixture", CapabilityID: p.ID, Name: "wsl"}
	if _, err := svc.RunInstanceMCP(ctx, "start", app.InstanceRequest{Ref: ref}, "service"); err != nil {
		t.Fatal(err)
	}
	response, err := http.Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"wsl", "windows", "http://wsl:1111", "http://windows:2222"} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("shared runtime did not receive %q: %s", want, body)
		}
	}
	if strings.Contains(string(body), "secret-wsl") || strings.Contains(string(body), "secret-windows") {
		t.Fatalf("credentials leaked into target configuration: %s", body)
	}
}
