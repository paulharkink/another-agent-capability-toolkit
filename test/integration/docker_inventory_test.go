package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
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
	// Generate an actual process exit error and wrap it exactly as the native
	// executor wraps a failed Docker command on Windows.
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	processErr := exec.CommandContext(t.Context(), executable, "-test.aact-invalid-fixture-flag").Run()
	var exitErr *exec.ExitError
	if !errors.As(processErr, &exitErr) {
		t.Fatalf("expected a native process exit error, got %v", processErr)
	}
	windowsExit := fmt.Errorf("command docker.exe failed: %w", processErr)
	for _, test := range []struct {
		name, diagnostic string
		exitErr          error
		removed          bool
	}{
		{"container removed", "Error: No such object: removed", errors.New("exit status 1"), true},
		{"Windows container removed", "error: no such object: removed\r\n", windowsExit, true},
		{"Windows serialized exit status", "Error: No such container: removed", errors.New("command docker.exe failed: exit status 1"), true},
		{"daemon unavailable", "Error: daemon unavailable", windowsExit, false},
		{"mixed diagnostics", "Error: No such object: removed\r\nError: daemon unavailable", windowsExit, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtime := mcp.NewDockerRuntime(store)
			runtime.Executor = dockerInventoryFixture(func(args []string, stderr func([]byte)) ([]byte, error) {
				if args[1] == "ps" {
					return []byte("removed\nlive\n"), nil
				}
				if args[1] == "inspect" && args[2] == "live" {
					return live, nil
				}
				stderr([]byte(test.diagnostic))
				return nil, test.exitErr
			})
			items, err := runtime.List(t.Context())
			if test.removed {
				if err != nil || len(items) != 1 || items[0].ID != "live" || items[0].Key != key {
					t.Fatalf("remaining running container must still be observed: %v, %v", items, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), test.diagnostic) {
				t.Fatalf("Docker inventory failure must be reported: %v", err)
			}
		})
	}
}
