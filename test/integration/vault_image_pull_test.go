//go:build integration && !windows

package integration

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/mcp"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/vault"
)

// A registry-backed image must be available before selecting the handoff helper.
// The Docker fixture models an initially empty image cache and a reachable registry.
func TestVaultBackedStartPullsMissingImage(t *testing.T) {
	for _, tc := range []struct {
		name      string
		pullFails bool
		cached    bool
		want      string
	}{
		{"available", false, false, ""},
		{"cached while registry unavailable", true, true, ""},
		{"registry failure", true, false, "fixture registry denied pull"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			script := `#!/bin/sh
case "$1" in
 inspect) if [ -f "$FIXTURE_CONTAINER" ]; then echo '[{"Id":"fixture-id","Name":"/aact-fixture","Config":{"Labels":{"aact.managed":"1","aact.metadata_version":"2","aact.runtime_shared":"0","aact.owner":"'"$FIXTURE_OWNER"'","aact.instance_id":"'"$FIXTURE_INSTANCE_ID"'","aact.instance_name":"test","aact.mcp_definition":"git-provider","aact.source":"fixture","aact.package":"git-provider","aact.target":"test","aact.url":"http://127.0.0.1:18772/mcp"}},"State":{"Running":true,"Status":"running"}}]'; exit 0; fi; echo "Error: No such object: $2" >&2; exit 1 ;;
 ps) if [ -f "$FIXTURE_CONTAINER" ]; then echo fixture-id; fi; exit 0 ;;
 image) if [ -f "$FIXTURE_IMAGE" ]; then echo ` + runtime.GOARCH + `; exit 0; fi; echo "Error response from daemon: No such image: $5" >&2; exit 1 ;;
 pull) if [ "$FIXTURE_DENY" = yes ]; then echo "fixture registry denied pull" >&2; exit 1; fi; touch "$FIXTURE_IMAGE"; exit 0 ;;
 run) touch "$FIXTURE_CONTAINER"; echo fixture-id; exit 0 ;;
 exec) exit 0 ;;
esac
exit 1
`
			if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("FIXTURE_IMAGE", filepath.Join(dir, "image"))
			t.Setenv("FIXTURE_CONTAINER", filepath.Join(dir, "container"))
			if tc.cached {
				if err := os.WriteFile(filepath.Join(dir, "image"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.pullFails {
				t.Setenv("FIXTURE_DENY", "yes")
			} else {
				t.Setenv("FIXTURE_DENY", "")
			}
			t.Setenv("AACT_VAULT_HANDOFF_HELPER", "")
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			helper := filepath.Join(filepath.Dir(exe), "aact-vault-handoff-linux-"+runtime.GOARCH)
			if err := os.WriteFile(helper, []byte("fixture"), 0755); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Remove(helper) })
			store, err := state.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			owner, err := store.InstallationID()
			if err != nil {
				t.Fatal(err)
			}
			key := state.NewInstanceKey(owner, "fixture", "git-provider", "test")
			key.Target, key.MCPDefinition = "test", "git-provider"
			t.Setenv("FIXTURE_OWNER", owner)
			t.Setenv("FIXTURE_INSTANCE_ID", key.InstanceID)
			handoff := &vault.ContainerHandoff{APIAddress: "https://localhost:1234", Certificate: "fixture", Token: base64.RawURLEncoding.EncodeToString(make([]byte, 32))}
			manager := mcp.NewDockerRuntime(store)
			manager.SkipHealth = true
			started, err := manager.Start(context.Background(), key, mcp.RunSpec{Image: "example.invalid/fixture:v1", Host: "127.0.0.1", HostPort: 18772, ContainerPort: 8765, VaultHandoff: handoff})
			if tc.want == "" {
				if err != nil || started.Status != "running" {
					t.Fatalf("start = %+v, %v; want running instance", started, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("start error = %v, want %q", err, tc.want)
			}
		})
	}
}
