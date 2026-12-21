package integration_test

import (
	"context"
	"errors"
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
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/tui"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/vault"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/viewmodel"
	"github.com/paulharkink/another-agent-capability-toolkit/main/test/internal/vaultfixture"
)

type failSharedSaveVault struct {
	*vault.Store
	fail bool
}

func TestTUIKeepsDeniedSharedAccessUnsavedAfterPolicyFailure(t *testing.T) {
	root := copyCapabilityPackTree(t, "../../examples/capability-pack")
	path := filepath.Join(root, "vendor", "neutral-tools", "guidance", "package.toml")
	manifest, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	manifestText := strings.ReplaceAll(string(manifest), "\r\n", "\n")
	if !strings.Contains(manifestText, "[mcp]\n") {
		t.Fatal("fixture has no MCP section")
	}
	manifestText = strings.Replace(manifestText, "schema_version = 1", "schema_version = 2", 1)
	manifestText = strings.Replace(manifestText, "[mcp]\n", "[mcp]\nvault_secret_env_inputs = { PASSWORD = \"password\" }\n", 1)
	manifest = []byte(manifestText)
	manifest = append(manifest, []byte("\n[[shared.inputs]]\nname = \"password\"\nlabel = \"Password\"\ntype = \"secret\"\nvault_path = \"clusters/${target}/password\"\n")...)
	if err := os.WriteFile(path, manifest, 0600); err != nil {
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
	pack, err := config.DiscoverPack(root, filepath.Join(root, "aact.toml"), "", store.Root())
	if err != nil {
		t.Fatal(err)
	}
	key := fixtureTargetKey(t, store, pack.ID, "company-guidance", "ota")
	api := vault.NewAPI(secrets, nil)
	runtime := &failSharedPolicyRuntime{livePolicyRuntime: &livePolicyRuntime{integratedRuntime: &integratedRuntime{store: store}, api: api, key: fixtureRuntimeKey(t, store, pack.ID, "company-guidance", "ota", "reference-api")}}
	svc := app.New(pack.LegacySource(), store, app.Options{Runtime: runtime})
	ref := config.InstanceRef{PackID: pack.ID, CapabilityID: "company-guidance", Name: "ota"}
	if err := svc.UISaveInputs(context.Background(), viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref}, Inputs: map[string]any{"password": "secret"}, SharedApprovals: map[string]viewmodel.SharedInputApproval{"password": {Path: "shared/clusters/ota/password", Allowed: true}}}); err != nil {
		t.Fatal(err)
	}
	token, err := api.IssueEntryToken(key.ID(), [][]string{{"shared", "clusters", "ota"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := api.BindTokenContainer(token, "fixture-container"); err != nil {
		t.Fatal(err)
	}
	runtime.running, runtime.fail = true, true
	observed := &observedTUISaveService{Service: svc}
	model := tui.New(observed)
	cmd := model.Init()
	model, _ = model.Update(cmd())
	model, _ = model.Update(tea.WindowSizeMsg{Width: 140, Height: 45})
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	model, cmd = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	model, _ = model.Update(cmd())
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyRight})
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	model, _ = model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	model, cmd = model.Update(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	for i := 0; i < 5 && cmd != nil; i++ {
		model, cmd = model.Update(cmd())
	}
	view := ansi.Strip(model.View().Content)
	if observed.err == nil || !strings.Contains(observed.err.Error(), "synthetic policy update failure") {
		t.Fatalf("save did not reach the injected policy failure: %v\n%s", observed.err, view)
	}
	if !strings.Contains(view, "Allow shared Password: [ ]") || !strings.Contains(view, "synthetic policy update failure") || strings.Contains(view, "Inputs saved successfully") {
		t.Fatalf("denial draft was not retained; save error: %v\n%s", observed.err, view)
	}
	bindings, err := store.VaultInputBindings(key)
	if err != nil || !bindings["password"].SharedApproved {
		t.Fatalf("failed denial was persisted: %+v %v", bindings, err)
	}
	runtime.fail = false
	model, cmd = model.Update(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	for i := 0; i < 5 && cmd != nil; i++ {
		model, cmd = model.Update(cmd())
	}
	bindings, err = store.VaultInputBindings(key)
	if err != nil || bindings["password"].SharedApproved {
		t.Fatalf("retry did not retain and save denied choice: %+v %v\n%s", bindings, err, ansi.Strip(model.View().Content))
	}
}

type observedTUISaveService struct {
	*app.Service
	err error
}

func (s *observedTUISaveService) UISaveInputs(ctx context.Context, request viewmodel.SetupInstallRequest) error {
	s.err = s.Service.UISaveInputs(ctx, request)
	return s.err
}

type failSharedPolicyRuntime struct {
	*livePolicyRuntime
	fail bool
}

func (r *failSharedPolicyRuntime) UpdateVaultAccess(ctx context.Context, key state.Key, entries [][]string, inputs map[string]string) error {
	if r.fail {
		return errors.New("synthetic policy update failure")
	}
	return r.livePolicyRuntime.UpdateVaultAccess(ctx, key, entries, inputs)
}

func (v *failSharedSaveVault) SaveEntryFields(path []string, values map[string]any, reset []string) error {
	if v.fail {
		return errors.New("synthetic Vault save failure")
	}
	return v.Store.SaveEntryFields(path, values, reset)
}

func TestFailedSharedDenialCanBeRetriedSafely(t *testing.T) {
	t.Run("save inputs", func(t *testing.T) { testFailedSharedDenialCanBeRetriedSafely(t, false) })
	t.Run("apply instance", func(t *testing.T) { testFailedSharedDenialCanBeRetriedSafely(t, true) })
}

func testFailedSharedDenialCanBeRetriedSafely(t *testing.T, apply bool) {
	ctx := context.Background()
	root := t.TempDir()
	manifest := `schema_version=2
id='eve'
[mcp]
name='service'
image='fixture'
runtime='docker'
transport='streamable-http'
container_port=8765
endpoint_path='/mcp'
host_port_input='port'
vault_secret_env_inputs={PASSWORD='password'}
[[target.inputs]]
name='port'
type='integer'
default=18871
[[target.shared.inputs]]
name='password'
type='secret'
vault_path='clusters/${target}/password'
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
	failing := &failSharedSaveVault{Store: secrets}
	store.SetSecretBackend(failing)
	api := vault.NewAPI(secrets, nil)
	key := fixtureTargetKey(t, store, "fixture", "eve", "ota")
	runtime := &failSharedPolicyRuntime{livePolicyRuntime: &livePolicyRuntime{integratedRuntime: &integratedRuntime{store: store}, api: api, key: fixtureRuntimeKey(t, store, "fixture", "eve", "ota", "service")}}
	home := t.TempDir()
	probe := agents.DiscoveryProbe{Home: home, GOOS: "linux", Getenv: func(string) string { return "" }, LookPath: func(name string) (string, error) { return "fixture", nil }}
	svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{Runtime: runtime, DiscoveryProbe: &probe, AgentScopes: map[string]agents.Scope{"opencode": {ID: "opencode", Home: home, ExplicitHome: true}}})
	ref := config.InstanceRef{PackID: "fixture", CapabilityID: "eve", Name: "ota"}
	if err := svc.CreateInstance(ctx, ref); err != nil {
		t.Fatal(err)
	}
	request := viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref}, Inputs: map[string]any{"password": "shared-secret"}, SharedApprovals: map[string]viewmodel.SharedInputApproval{"password": {Path: "shared/clusters/ota/password", Allowed: true}}}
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
	request.Inputs = map[string]any{"password": "private-secret"}
	save := func() error {
		if !apply {
			return svc.UISaveInputs(ctx, request)
		}
		_, err := svc.ApplyInstance(ctx, app.InstanceRequest{Ref: ref, Inputs: request.Inputs, SharedApprovals: request.SharedApprovals, DestinationIDs: []string{"opencode"}})
		return err
	}
	failing.fail = true
	if err := save(); err == nil || !strings.Contains(err.Error(), "synthetic Vault save failure") {
		t.Fatalf("failed save not surfaced: %v", err)
	}
	bindings, err := store.VaultInputBindings(key)
	if err != nil {
		t.Fatal(err)
	}
	if !bindings["password"].SharedApproved {
		t.Fatal("failed save recorded a denial without updating the running token")
	}
	failing.fail = false
	if err := save(); err != nil {
		t.Fatalf("retry denied access: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/entries/shared/clusters/ota", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("retry left shared access active: status %d", rec.Code)
	}
	request.SharedApprovals["password"] = viewmodel.SharedInputApproval{Path: "shared/clusters/ota/password", Allowed: true}
	request.Inputs = map[string]any{"password": "shared-secret"}
	if err := save(); err != nil {
		t.Fatal(err)
	}
	request.SharedApprovals["password"] = viewmodel.SharedInputApproval{Path: "shared/clusters/ota/password", Allowed: false}
	request.Inputs = map[string]any{"password": "private-secret"}
	runtime.fail = true
	if err := save(); err == nil || !strings.Contains(err.Error(), "synthetic policy update failure") {
		t.Fatalf("policy failure not surfaced: %v", err)
	}
	bindings, err = store.VaultInputBindings(key)
	if err != nil || !bindings["password"].SharedApproved {
		t.Fatalf("failed policy update left denial persisted: %+v %v", bindings, err)
	}
	runtime.fail = false
	if err := save(); err != nil {
		t.Fatalf("retry after policy failure: %v", err)
	}
	rec = httptest.NewRecorder()
	api.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("retry after policy failure left shared access active: status %d", rec.Code)
	}
	if !apply {
		request.SharedApprovals["password"] = viewmodel.SharedInputApproval{Path: "shared/clusters/ota/password", Allowed: true}
		request.Inputs = map[string]any{"password": "shared-secret"}
		request.Generated = map[string]any{}
		request.GeneratedSkill = "missing-skill"
		err := svc.UISaveInputs(ctx, request)
		var attention interface {
			error
			InputsSaved() bool
			ViewerURL() string
		}
		if err == nil || !errors.As(err, &attention) || attention.InputsSaved() {
			t.Fatalf("rolled-back choice reported as saved after skill failure: %v", err)
		}
		bindings, err = store.VaultInputBindings(key)
		if err != nil || bindings["password"].SharedApproved {
			t.Fatalf("skill failure did not restore denied binding: %+v %v", bindings, err)
		}
	}
}
