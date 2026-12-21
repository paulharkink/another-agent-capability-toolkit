package integration_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/agents"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/app"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/catalog"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/config"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/mcp"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/vault"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/viewmodel"
)

func TestClusterSnapshotRespectsSelectedSavedCredentials(t *testing.T) {
	ctx := context.Background()
	p, err := catalog.Load(filepath.Join("..", "..", "packages", "cluster-inspector"))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	store, err := state.Open(filepath.Join(root, "state"))
	if err != nil {
		t.Fatal(err)
	}
	secrets, err := vault.Open(filepath.Join(root, "credentials.kdbx"), []byte("fixture-master-password"))
	if err != nil {
		t.Fatal(err)
	}
	store.SetSecretBackend(secrets)
	ref := config.InstanceRef{PackID: "fixture", CapabilityID: p.ID, Name: "cluster"}
	incomplete := config.InstanceRef{PackID: ref.PackID, CapabilityID: p.ID, Name: "incomplete"}
	source := config.Pack{
		ID: ref.PackID, Root: root, ProfileRoot: filepath.Join(root, "instances"), Catalog: []catalog.Package{p},
		GroupProfiles: []config.GroupProfile{{PackID: ref.PackID, Name: "fixture", Members: []config.InstanceRef{ref, incomplete}}},
	}.LegacySource()
	runtime := &integratedRuntime{store: store}
	probe := agents.DiscoveryProbe{Home: t.TempDir(), GOOS: "linux", Getenv: func(string) string { return "" }, LookPath: func(string) (string, error) { return "", errors.New("not installed") }}
	svc := app.New(source, store, app.Options{Runtime: runtime, DiscoveryProbe: &probe})
	for _, instance := range []config.InstanceRef{ref, incomplete} {
		if err := svc.CreateInstance(ctx, instance); err != nil {
			t.Fatal(err)
		}
	}
	if err := svc.UISaveInputs(ctx, viewmodel.SetupInstallRequest{
		SetupRequest:      viewmodel.SetupRequest{Ref: ref},
		Inputs:            map[string]any{"api_server": "https://cluster.test", "registration_name": "fixture", "token": "fixture-token"},
		ActiveInputGroups: map[string]string{"cluster_credentials": "token"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.UISaveInputs(ctx, viewmodel.SetupInstallRequest{
		SetupRequest:      viewmodel.SetupRequest{Ref: ref},
		Inputs:            map[string]any{"username": "fixture-user", "password": "fixture-password"},
		ActiveInputGroups: map[string]string{"cluster_credentials": "password"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.UISaveInputs(ctx, viewmodel.SetupInstallRequest{
		SetupRequest: viewmodel.SetupRequest{Ref: incomplete}, Inputs: map[string]any{"registration_name": "incomplete"},
	}); err != nil {
		t.Fatal(err)
	}
	key, err := store.LocalInstanceKey(ref.PackID, ref.CapabilityID, ref.Name)
	if err != nil {
		t.Fatal(err)
	}
	key.Target = ref.Name
	const managed = `{"mode":"openshift","kubeconfig":{"apiVersion":"v1","kind":"Config","clusters":[{"name":"fixture","cluster":{"server":"https://cluster.test"}}],"users":[{"name":"fixture","user":{"token":"fixture-cluster-token"}}],"contexts":[{"name":"fixture","context":{"cluster":"fixture","user":"fixture"}}],"current-context":"fixture"}}`
	if err := secrets.SaveEntryFields(vault.ClusterInspectorCredentialEntry(key.Target), map[string]any{vault.ClusterInspectorCredentialField: managed}, nil); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"authenticated":true}`)
	}))
	defer server.Close()
	child := key
	child.MCPDefinition = "cluster-inspector"
	runtime.instances = []mcp.Instance{{Key: child, ID: "fixture", Status: "running", Ownership: "local", URL: server.URL + "/mcp"}}

	preview, err := svc.PreviewInstance(ctx, app.InstanceRequest{Ref: ref})
	if err != nil || !preview.Configured {
		t.Fatalf("selected method should be configured in setup preview: %v, %v", preview.ValidationIssues, err)
	}
	snapshot, err := svc.UIGroupProfileSnapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Profiles) != 1 || len(snapshot.Profiles[0].Members) != 2 {
		t.Fatal("expected both configured Profile members")
	}
	member := snapshot.Profiles[0].Members[0]
	if len(member.MCPs) != 1 || member.MCPs[0].Status != "running" || member.MCPs[0].AuthenticationStatus != viewmodel.AuthenticationComplete {
		t.Fatalf("expected the running MCP to be authenticated: %+v", member.MCPs)
	}
	if member.ConfigStatus != "configured" || member.Status != "ready" || member.Error != "" {
		t.Fatalf("selected method should be configured and ready in the Profile: %s (%s): %s", member.ConfigStatus, member.Status, member.Error)
	}
	missing := snapshot.Profiles[0].Members[1]
	if missing.ConfigStatus != "needs-input" || missing.Status != "needs input" || !strings.Contains(missing.Error, "input api_server is required") {
		t.Fatalf("missing API server should still require input: %s (%s): %s", missing.ConfigStatus, missing.Status, missing.Error)
	}
}
