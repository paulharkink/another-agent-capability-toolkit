package integration_test

import (
	"path/filepath"
	"testing"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
)

func writeLegacyVaultInstances(t *testing.T, root string, keys ...state.LegacyIdentityKey) {
	t.Helper()
	rows := make([]map[string]any, 0, len(keys))
	for _, key := range keys {
		rows = append(rows, map[string]any{"key": key, "name": key.Target, "local": true})
	}
	if err := state.WriteJSON(filepath.Join(root, "manager", "instances.json"), map[string]any{"version": 1, "instances": rows}); err != nil {
		t.Fatal(err)
	}
}
