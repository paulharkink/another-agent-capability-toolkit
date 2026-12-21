package integration

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/mcp"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
)

type dockerInventoryFixture func([]string, func([]byte)) ([]byte, error)

func (fixture dockerInventoryFixture) Run(_ context.Context, args []string, _ string, _ []byte, _ map[string]string, stderr func([]byte)) ([]byte, error) {
	return fixture(args, stderr)
}

func TestDockerInventorySurvivesConcurrentContainerRemoval(t *testing.T) {
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	owner, err := store.InstallationID()
	if err != nil {
		t.Fatal(err)
	}
	key := state.NewInstanceKey(owner, "fixture-pack", "fixture", "live")
	key.Target, key.MCPDefinition = "live", "fixture"
	live, err := json.Marshal([]any{map[string]any{
		"Id": "live", "Name": "/fixture-live", "State": map[string]any{"Running": true, "Status": "running"},
		"Config": map[string]any{"Labels": map[string]string{
			"aact.managed": "1", "aact.metadata_version": "2", "aact.runtime_shared": "0",
			"aact.owner": owner, "aact.source": key.Source, "aact.package": key.Package,
			"aact.instance_id": key.InstanceID, "aact.instance_name": key.Instance,
			"aact.target": key.Target, "aact.mcp_definition": key.MCPDefinition,
		}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	for _, diagnostic := range []string{"Error: No such object: removed", "Error: daemon unavailable"} {
		t.Run(diagnostic, func(t *testing.T) {
			runtime := mcp.NewDockerRuntime(store)
			runtime.Executor = dockerInventoryFixture(func(args []string, stderr func([]byte)) ([]byte, error) {
				if args[1] == "ps" {
					return []byte("removed\nlive\n"), nil
				}
				if args[1] == "inspect" && args[2] == "live" {
					return live, nil
				}
				stderr([]byte(diagnostic))
				return nil, errors.New("exit status 1")
			})
			items, err := runtime.List(t.Context())
			if strings.Contains(diagnostic, "No such object") {
				if err != nil || len(items) != 1 || items[0].ID != "live" || items[0].Key != key {
					t.Fatalf("remaining running container must still be observed: %v, %v", items, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), diagnostic) {
				t.Fatalf("Docker inventory failure must be reported: %v", err)
			}
		})
	}
}
