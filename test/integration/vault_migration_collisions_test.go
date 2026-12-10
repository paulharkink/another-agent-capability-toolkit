package integration_test

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/test/internal/vaultfixture"
)

func TestVaultMigrationRejectsCollidingOldInstancesBeforeAnyWrites(t *testing.T) {
	for _, collision := range []struct {
		name          string
		first, second state.Key
	}{
		{"different packs", state.Key{Source: "pack-a", Package: "example", Target: "ota"}, state.Key{Source: "pack-b", Package: "example", Target: "ota"}},
		{"different environments", state.Key{Source: "pack-a", Package: "example", Environment: "one", Target: "ota"}, state.Key{Source: "pack-a", Package: "example", Environment: "two", Target: "ota"}},
	} {
		t.Run(collision.name, func(t *testing.T) {
			root := t.TempDir()
			vaultPath := filepath.Join(root, "fixture.kdbx")
			master := "fixture-vault-password"
			secret, err := vaultfixture.Open(vaultPath, []byte(master))
			if err != nil {
				t.Fatal(err)
			}
			store, err := state.Open(root)
			if err != nil {
				t.Fatal(err)
			}
			third := state.Key{Source: "pack-c", Package: "unrelated", Target: "demo"}
			for _, key := range []state.Key{collision.first, collision.second, third} {
				if err := store.RecordInstance(state.InstanceRecord{Key: key, Name: key.Target, Local: true}); err != nil {
					t.Fatal(err)
				}
			}
			old := []byte(`{"version":1,"values":{"password":"fixture-password"}}`)
			for _, key := range []state.Key{collision.first, third} {
				if err := secret.Put(key.ID(), "aact-private-inputs-v1", old); err != nil {
					t.Fatal(err)
				}
			}
			plaintext := filepath.Join(store.AuthDir(collision.second), "aact-private-inputs.json")
			if err := os.MkdirAll(filepath.Dir(plaintext), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(plaintext, old, 0600); err != nil {
				t.Fatal(err)
			}
			beforeVault, err := os.ReadFile(vaultPath)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(vaultPath + ".lock"); err != nil {
				t.Fatal(err)
			}
			if runtime.GOOS != "windows" {
				if err := os.Chmod(vaultPath, 0644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(root, 0755); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("go", "run", "./main/cmd/aact-vault-migrate", "--state-root", root, "--vault", vaultPath)
			cmd.Dir = filepath.Join("..", "..")
			cmd.Stdin = strings.NewReader(master + "\n")
			output, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(output), "collision") {
				t.Fatalf("migration did not report collision: %v: %s", err, output)
			}
			afterVault, err := os.ReadFile(vaultPath)
			if err != nil || !bytes.Equal(beforeVault, afterVault) {
				t.Fatalf("migration modified vault before rejecting collision: %v", err)
			}
			if runtime.GOOS != "windows" {
				if info, err := os.Stat(vaultPath); err != nil || info.Mode().Perm() != 0644 {
					t.Fatalf("migration changed vault permissions: %v", err)
				}
				if info, err := os.Stat(root); err != nil || info.Mode().Perm() != 0755 {
					t.Fatalf("migration changed directory permissions: %v", err)
				}
			}
			if _, err := os.Stat(vaultPath + ".lock"); !os.IsNotExist(err) {
				t.Fatalf("migration created vault lock before rejecting collision: %v", err)
			}
			if data, err := os.ReadFile(plaintext); err != nil || !bytes.Equal(data, old) {
				t.Fatalf("migration changed plaintext source: %v", err)
			}
			for _, key := range []state.Key{collision.first, collision.second, third} {
				bindings, err := store.VaultInputBindings(key)
				if err != nil || len(bindings) != 0 {
					t.Fatalf("migration changed instance bindings: %v %v", bindings, err)
				}
			}
		})
	}
}

func TestVaultMigrationPreflightsEveryRecordBeforeWrites(t *testing.T) {
	for _, kind := range []string{"destination field", "destination binding", "invalid source"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			vaultPath := filepath.Join(root, "fixture.kdbx")
			master := "fixture-vault-password"
			secret, err := vaultfixture.Open(vaultPath, []byte(master))
			if err != nil {
				t.Fatal(err)
			}
			store, err := state.Open(root)
			if err != nil {
				t.Fatal(err)
			}
			var keys []state.Key
			for i := 0; i < 8; i++ {
				key := state.Key{Source: "pack", Package: fmt.Sprintf("example%d", i), Target: "ota"}
				keys = append(keys, key)
				if err := store.RecordInstance(state.InstanceRecord{Key: key, Name: "ota", Local: true}); err != nil {
					t.Fatal(err)
				}
				old := []byte(`{"version":1,"values":{"password":"fixture-password"}}`)
				if i == 7 && kind == "invalid source" {
					old = []byte(`{"version":1,"values":{"password":true}}`)
				}
				if err := secret.Put(key.ID(), "aact-private-inputs-v1", old); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "destination field" {
				if err := secret.SaveEntryFields([]string{keys[7].Package, "target", "ota"}, map[string]any{"password": "different"}, nil); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "destination binding" {
				if err := store.SaveVaultInputBindings(keys[7], map[string]state.VaultInputBinding{"password": {Path: keys[7].Package + "/other/password"}}); err != nil {
					t.Fatal(err)
				}
			}
			beforeVault, err := os.ReadFile(vaultPath)
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("go", "run", "./main/cmd/aact-vault-migrate", "--state-root", root, "--vault", vaultPath)
			cmd.Dir = filepath.Join("..", "..")
			cmd.Stdin = strings.NewReader(master + "\n")
			output, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("migration accepted %s: %s", kind, output)
			}
			afterVault, err := os.ReadFile(vaultPath)
			if err != nil || !bytes.Equal(beforeVault, afterVault) {
				t.Fatalf("migration modified vault before rejecting %s: %v", kind, err)
			}
			for _, key := range keys[:7] {
				bindings, err := store.VaultInputBindings(key)
				if err != nil || len(bindings) != 0 {
					t.Fatalf("migration changed unrelated binding: %v %v", bindings, err)
				}
			}
		})
	}
}
