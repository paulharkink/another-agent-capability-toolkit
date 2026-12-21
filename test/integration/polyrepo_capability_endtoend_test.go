package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/app"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/catalog"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/config"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/mcp"
	polyrepogateway "github.com/paulharkink/another-agent-capability-toolkit/main/internal/polyrepo"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/vault"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/viewmodel"
	"github.com/paulharkink/another-agent-capability-toolkit/main/test/internal/vaultfixture"
)

type polyrepoCapabilityRuntime struct {
	specs     []mcp.RunSpec
	instances []mcp.Instance
	endpoint  string
}

type unavailablePolyrepoVault struct{}

func (unavailablePolyrepoVault) Get(string, string) ([]byte, bool, error) {
	return nil, false, errors.New("fixture Vault unavailable")
}
func (unavailablePolyrepoVault) Put(string, string, []byte) error {
	return errors.New("fixture Vault unavailable")
}
func (unavailablePolyrepoVault) Delete(string, string) error {
	return errors.New("fixture Vault unavailable")
}
func (unavailablePolyrepoVault) EntryFields([]string) (map[string]any, error) {
	return nil, errors.New("fixture Vault unavailable")
}
func (unavailablePolyrepoVault) SaveEntryFields([]string, map[string]any, []string) error {
	return errors.New("fixture Vault unavailable")
}
func (unavailablePolyrepoVault) EntryRevision([]string) (string, error) {
	return "", errors.New("fixture Vault unavailable")
}

func (r *polyrepoCapabilityRuntime) Start(_ context.Context, key state.Key, spec mcp.RunSpec) (mcp.Instance, error) {
	r.specs = append(r.specs, spec)
	for i, instance := range r.instances {
		if instance.Key == key {
			if spec.ReplaceRunningID == instance.ID {
				instance.ID = "upgraded-polyrepo-runtime"
				r.instances[i] = instance
			}
			return instance, nil
		}
	}
	instance := mcp.Instance{Key: key, ID: "isolated-polyrepo-runtime", Status: "running", Ownership: "local", URL: r.endpoint + "/mcp"}
	r.instances = append(r.instances, instance)
	return instance, nil
}
func (r *polyrepoCapabilityRuntime) Stop(context.Context, state.Key) error { return nil }
func (r *polyrepoCapabilityRuntime) List(context.Context) ([]mcp.Instance, error) {
	return append([]mcp.Instance(nil), r.instances...), nil
}
func (r *polyrepoCapabilityRuntime) Logs(context.Context, state.Key) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("")), nil
}

func TestActualPolyrepoCapabilityConfiguresSharedRuntime(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	load := func(name string) catalog.Package {
		t.Helper()
		dir, err := filepath.Abs(filepath.Join("..", "..", "packages", name))
		if err != nil {
			t.Fatal(err)
		}
		p, err := catalog.Load(dir)
		if err != nil {
			t.Fatalf("load %s manifest: %v", name, err)
		}
		return p
	}
	repoMap, polyrepo := load("git-repo-map"), load("polyrepo")
	store, err := state.Open(filepath.Join(root, "state"))
	if err != nil {
		t.Fatal(err)
	}
	secretStore, err := vaultfixture.Open(filepath.Join(root, "vault.kdbx"), []byte("fixture-vault-password"))
	if err != nil {
		t.Fatal(err)
	}
	store.SetSecretBackend(secretStore)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2024-11-05"}}`)
	}))
	defer server.Close()
	unauthenticated := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/skill" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"id": "git-repo-map", "content": "| Host | Repository | Local path | Notes |\n| --- | --- | --- | --- |\n| `git.example` | `team/project` | `/fixture/project` | |\n"}}})
	}))
	defer unauthenticated.Close()
	runtime := &polyrepoCapabilityRuntime{endpoint: server.URL}
	pack := config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{repoMap, polyrepo}}
	svc := app.New(pack.LegacySource(), store, app.Options{Runtime: runtime})
	if err := svc.UISetMCPImageSource(ctx, "local"); err != nil {
		t.Fatal(err)
	}
	repoRef := config.InstanceRef{PackID: "fixture", CapabilityID: "git-repo-map", Name: "map"}
	if err := svc.CreateInstance(ctx, repoRef); err != nil {
		t.Fatal(err)
	}
	saveMap := func(note string) {
		t.Helper()
		generated := map[string]any{"repositories": []any{map[string]any{"host": "git.example", "name": "team/project", "paths": []any{"/fixture/project"}, "note": note}}}
		if err := svc.UISaveInputs(ctx, viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: repoRef}, Inputs: map[string]any{"scan_roots": []string{root}}, Generated: generated, GeneratedSkill: "git-repo-map", TableEdits: map[string]map[string]map[string]any{}}); err != nil {
			t.Fatalf("save map: %v", err)
		}
	}
	saveMap("fixture note")
	if err := svc.CreateSharedInstance(ctx, "polyrepo"); err != nil {
		t.Fatal(err)
	}
	localRef := config.InstanceRef{PackID: "fixture", CapabilityID: "polyrepo", Name: "polyrepo"}
	if err := svc.UISaveInputs(ctx, viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: localRef, InstanceOnly: true}, Inputs: map[string]any{"registration_name": "polyrepo-wsl", "local_port": int64(18765), "local_address": "http://local.test:4096", "local_password": "local-secret"}}); err != nil {
		t.Fatalf("save instance settings: %v", err)
	}
	if err := svc.CreateInstance(ctx, config.InstanceRef{PackID: "fixture", CapabilityID: "polyrepo", Name: "local"}); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("reserved name accepted: %v", err)
	}
	for _, target := range []struct{ name, address, password string }{{"wsl", "http://wsl.test:4096", "wsl-secret"}, {"windows", "http://windows.test:4096", "windows-secret"}, {"unauthed", unauthenticated.URL, ""}} {
		ref := config.InstanceRef{PackID: "fixture", CapabilityID: "polyrepo", Name: target.name}
		if err := svc.CreateInstance(ctx, ref); err != nil {
			t.Fatal(err)
		}
		if err := svc.UISaveInputs(ctx, viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref}, Inputs: map[string]any{"address": target.address, "password": target.password}}); err != nil {
			t.Fatalf("save %s: %v", target.name, err)
		}
	}
	ref := config.InstanceRef{PackID: "fixture", CapabilityID: "polyrepo", Name: "wsl"}
	if _, err := svc.RunInstanceMCP(ctx, "start", app.InstanceRequest{Ref: ref}, "polyrepo"); err != nil {
		t.Fatalf("start Polyrepo: %v", err)
	}
	if len(runtime.specs) != 1 || len(runtime.instances) != 1 {
		t.Fatalf("unexpected runtime starts: %d / %d", len(runtime.specs), len(runtime.instances))
	}
	spec := runtime.specs[0]
	if spec.RegistrationName != "polyrepo-wsl" {
		t.Fatalf("expected the configured gateway registration name, got %q", spec.RegistrationName)
	}
	if spec.HostPort != 18765 || spec.Env["AACT_POLYREPO_LOCAL_ADDRESS"] != "http://local.test:4096" {
		t.Fatalf("instance settings missing: port=%d env=%v", spec.HostPort, spec.Env)
	}
	if spec.Env["AACT_VAULT_SECRET_INPUT_AACT_POLYREPO_LOCAL_PASSWORD"] != "local_password" || spec.VaultInputPaths["local_password"] != "polyrepo/instance/polyrepo/local_password" {
		t.Fatal("the local OpenCode credential is not mapped to its Vault entry")
	}
	var reader, configMount mcp.Mount
	for _, mount := range spec.Mounts {
		switch mount.Destination {
		case "/run/aact-dependencies/git-repo-map":
			reader = mount
		case "/run/aact-config":
			configMount = mount
		}
	}
	if reader.Source == "" || !reader.ReadOnly || configMount.Source == "" || !configMount.ReadOnly {
		t.Fatalf("missing read-only mounts: %+v", spec.Mounts)
	}
	if goruntime.GOOS != "windows" {
		info, err := os.Stat(configMount.Source)
		if err != nil || info.Mode().Perm()&0077 != 0 {
			t.Fatalf("target configuration directory is not private: %v %v", info, err)
		}
		info, err = os.Stat(filepath.Join(configMount.Source, "targets.json"))
		if err != nil || info.Mode().Perm()&0200 == 0 || info.Mode().Perm()&0022 != 0 {
			t.Fatalf("target configuration must be owner-writable only: %v %v", info, err)
		}
	}
	skill, err := os.ReadFile(filepath.Join(reader.Source, "SKILL.md"))
	if err != nil || !strings.Contains(string(skill), "team/project") || !strings.Contains(string(skill), "fixture note") {
		t.Fatalf("saved map missing: %q %v", skill, err)
	}
	configBytes, err := os.ReadFile(filepath.Join(configMount.Source, "targets.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"local-secret", "wsl-secret", "windows-secret"} {
		if strings.Contains(string(configBytes), secret) {
			t.Fatal("a secret was exposed in target configuration")
		}
	}
	var configFile struct {
		Targets []struct {
			Name            string            `json:"name"`
			Inputs          map[string]any    `json:"inputs"`
			VaultInputPaths map[string]string `json:"vault_input_paths"`
		} `json:"targets"`
	}
	if err := json.Unmarshal(configBytes, &configFile); err != nil {
		t.Fatal(err)
	}
	expected := map[string]string{"wsl": "http://wsl.test:4096", "windows": "http://windows.test:4096", "unauthed": unauthenticated.URL}
	if len(configFile.Targets) != len(expected) {
		t.Fatalf("target count=%d", len(configFile.Targets))
	}
	for _, target := range configFile.Targets {
		if target.Inputs["address"] != expected[target.Name] {
			t.Fatalf("invalid target %q", target.Name)
		}
		if target.Name == "unauthed" && target.VaultInputPaths["password"] != "" {
			t.Fatalf("unset password has a Vault path for %q", target.Name)
		}
		if target.Name != "unauthed" && target.VaultInputPaths["password"] != "polyrepo/target/"+target.Name+"/password" {
			t.Fatalf("invalid target %q", target.Name)
		}
	}
	gateway := polyrepogateway.NewGateway(filepath.Join(configMount.Source, "targets.json"), filepath.Join(root, "missing-handoff"), polyrepogateway.NewRepositoryCache(filepath.Join(root, "maps.json")), unauthenticated.Client())
	repositories, err := gateway.RefreshRepositoryMap(ctx, "unauthed")
	if err != nil || len(repositories) != 1 {
		t.Fatalf("refresh without a password: %+v %v", repositories, err)
	}
	api := vault.NewAPI(secretStore, nil)
	token, err := api.IssueEntryToken(spec.VaultNamespaceID, spec.VaultEntryPaths)
	if err != nil {
		t.Fatalf("issue entry-scoped token: %v", err)
	}
	for path, want := range map[string]string{"polyrepo/instance/polyrepo": "local-secret", "polyrepo/target/wsl": "wsl-secret", "polyrepo/target/windows": "windows-secret"} {
		req := httptest.NewRequest(http.MethodGet, "/v1/entries/"+path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, req)
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("scoped entry %s not available: status %d", path, rec.Code)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/entries/unrelated/other", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("unrelated Vault entry status=%d", rec.Code)
	}
	saveMap("updated note")
	skill, err = os.ReadFile(filepath.Join(reader.Source, "SKILL.md"))
	if err != nil || !strings.Contains(string(skill), "updated note") {
		t.Fatalf("running reader did not see saved update: %v", err)
	}
	if goruntime.GOOS == "windows" {
		// Reproduce a file created by the previous 0444 implementation.
		if err := os.Chmod(filepath.Join(configMount.Source, "targets.json"), 0444); err != nil {
			t.Fatal(err)
		}
	}
	ref.Name = "windows"
	if _, err := svc.RunInstanceMCP(ctx, "start", app.InstanceRequest{Ref: ref}, "polyrepo"); err != nil {
		t.Fatalf("start second target: %v", err)
	}
	if len(runtime.instances) != 1 || runtime.instances[0].ID != "isolated-polyrepo-runtime" {
		t.Fatalf("targets did not share one runtime: %+v", runtime.instances)
	}
	running, err := runtime.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.RestartRunningAfterUpgrade(ctx, running, nil); err != nil {
		t.Fatalf("upgrade shared Polyrepo instance: %v", err)
	}
	upgraded, err := runtime.List(ctx)
	if err != nil || len(upgraded) != 1 || upgraded[0].ID != "upgraded-polyrepo-runtime" {
		t.Fatalf("expected one replacement runtime after upgrade: %+v %v", upgraded, err)
	}
	store.SetSecretBackend(unavailablePolyrepoVault{})
	ref.Name = "wsl"
	if _, err := svc.RunInstanceMCP(ctx, "start", app.InstanceRequest{Ref: ref}, "polyrepo"); err == nil || !strings.Contains(err.Error(), "fixture Vault unavailable") {
		t.Fatalf("Vault read error was treated as an unset password: %v", err)
	}
}
