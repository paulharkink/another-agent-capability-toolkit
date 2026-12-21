package integration

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/app"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/catalog"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/config"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/mcp"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/vault"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/viewmodel"
)

type polyrepoEnvRuntime struct{ marker, address string }

func (r *polyrepoEnvRuntime) Start(_ context.Context, key state.Key, s mcp.RunSpec) (mcp.Instance, error) {
	r.marker = s.Env["AACT_VAULT_SECRET_INPUT_AACT_POLYREPO_LOCAL_PASSWORD"]
	r.address = s.Env["AACT_POLYREPO_LOCAL_ADDRESS"]
	return mcp.Instance{Key: key, ID: key.ID(), Status: "running", Ownership: "local", URL: "http://127.0.0.1:1234/mcp"}, nil
}
func (*polyrepoEnvRuntime) Stop(context.Context, state.Key) error        { return nil }
func (*polyrepoEnvRuntime) List(context.Context) ([]mcp.Instance, error) { return nil, nil }
func (*polyrepoEnvRuntime) Logs(context.Context, state.Key) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("")), nil
}

func TestPolyrepoStartupMarksOnlyConfiguredLocalPassword(t *testing.T) {
	for _, tc := range []struct{ name, password, want string }{{"unset", "", ""}, {"configured", "fixture-password", "local_password"}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			store, err := state.Open(filepath.Join(root, "state"))
			if err != nil {
				t.Fatal(err)
			}
			secrets, err := vault.Open(filepath.Join(root, "vault.kdbx"), []byte("fixture-master"))
			if err != nil {
				t.Fatal(err)
			}
			store.SetSecretBackend(secrets)
			p := catalog.Package{ID: "polyrepo", Name: "Polyrepo", Dir: root, Instances: &catalog.Instances{Mapping: "shared"}, Inputs: []catalog.Input{{Name: "local_address", Type: "string", Scope: "instance"}, {Name: "local_password", Type: "secret", Scope: "instance"}, {Name: "address", Type: "string", Scope: "target"}}, MCP: &catalog.MCP{Name: "service", Runtime: "docker", Image: "fixture", Transport: "streamable-http", ContainerPort: 8080, EndpointPath: "/mcp", EnvInputs: map[string]string{"AACT_POLYREPO_LOCAL_ADDRESS": "local_address"}, VaultSecretEnvInputs: map[string]string{"AACT_POLYREPO_LOCAL_PASSWORD": "local_password"}}}
			runtime := &polyrepoEnvRuntime{}
			svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), store, app.Options{Runtime: runtime})
			if err := svc.CreateSharedInstance(ctx, p.ID); err != nil {
				t.Fatal(err)
			}
			instance := config.InstanceRef{PackID: "fixture", CapabilityID: p.ID, Name: p.ID}
			inputs := map[string]any{"local_address": "http://local:1234"}
			if tc.password != "" {
				inputs["local_password"] = tc.password
			}
			if err := svc.UISaveInputs(ctx, viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: instance, InstanceOnly: true}, Inputs: inputs}); err != nil {
				t.Fatal(err)
			}
			ref := config.InstanceRef{PackID: "fixture", CapabilityID: p.ID, Name: "win"}
			if err := svc.CreateInstance(ctx, ref); err != nil {
				t.Fatal(err)
			}
			if err := svc.UISaveInputs(ctx, viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref}, Inputs: map[string]any{"address": "http://win:1234"}}); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.RunInstanceMCP(ctx, "start", app.InstanceRequest{Ref: ref}, "service"); err != nil {
				t.Fatal(err)
			}
			if runtime.address != "http://local:1234" || runtime.marker != tc.want {
				t.Fatalf("runtime config: address=%q marker=%q, want marker %q", runtime.address, runtime.marker, tc.want)
			}
			if strings.Contains(runtime.marker, tc.password) && tc.password != "" {
				t.Fatal("credential leaked into container configuration")
			}
		})
	}
}
