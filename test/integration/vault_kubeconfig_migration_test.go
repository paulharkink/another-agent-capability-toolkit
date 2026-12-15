package integration_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/test/internal/vaultfixture"
)

func runVaultMigration(t *testing.T, root, vaultPath, password string) error {
	t.Helper()
	cmd := exec.Command("go", "run", "./main/cmd/aact-vault-migrate", "--state-root", root, "--vault", vaultPath)
	cmd.Dir = filepath.Join("..", "..")
	cmd.Stdin = strings.NewReader(password + "\n")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Logf("migration output: %s", output)
	}
	return err
}

func TestVaultMigrationMovesManagedKubeconfigToProtectedTargetField(t *testing.T) {
	root := t.TempDir()
	vaultPath := filepath.Join(root, "fixture.kdbx")
	password := "fixture-vault-password"
	secrets, err := vaultfixture.Open(vaultPath, []byte(password))
	if err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	key := state.Key{Source: "pack", Package: "cluster-inspector", Target: "laptop"}
	if err := store.RecordInstance(state.InstanceRecord{Key: key, Name: key.Target, Local: true}); err != nil {
		t.Fatal(err)
	}
	old := []byte(`{"apiVersion":"v1","clusters":[]}`)
	if err := secrets.Put(key.ID(), "managed-kubeconfig", old); err != nil {
		t.Fatal(err)
	}
	if err := secrets.SaveEntryFields([]string{"cluster-inspector", "target", "laptop"}, map[string]any{"region": "eu"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := runVaultMigration(t, root, vaultPath, password); err != nil {
		t.Fatal(err)
	}
	fields, err := secrets.EntryFields([]string{"cluster-inspector", "target", "laptop"})
	if err != nil || fields["kubeconfig"] != string(old) || fields["region"] != "eu" {
		t.Fatalf("fields=%v err=%v", fields, err)
	}
	if _, found, err := secrets.Get(key.ID(), "managed-kubeconfig"); err != nil || found {
		t.Fatalf("legacy record remains: found=%v err=%v", found, err)
	}
	if err := runVaultMigration(t, root, vaultPath, password); err != nil {
		t.Fatalf("retry was not idempotent: %v", err)
	}
}

func TestVaultMigrationPreflightsConflictingManagedKubeconfigs(t *testing.T) {
	root := t.TempDir()
	vaultPath := filepath.Join(root, "fixture.kdbx")
	password := "fixture-vault-password"
	secrets, err := vaultfixture.Open(vaultPath, []byte(password))
	if err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	keys := []state.Key{{Source: "one", Package: "cluster-inspector", Target: "laptop"}, {Source: "two", Package: "cluster-inspector", Target: "laptop"}}
	for i, key := range keys {
		if err := store.RecordInstance(state.InstanceRecord{Key: key, Name: key.Target, Local: true}); err != nil {
			t.Fatal(err)
		}
		if err := secrets.Put(key.ID(), "managed-kubeconfig", []byte{byte('a' + i)}); err != nil {
			t.Fatal(err)
		}
	}
	before, err := os.ReadFile(vaultPath)
	if err != nil {
		t.Fatal(err)
	}
	err = runVaultMigration(t, root, vaultPath, password)
	if err == nil {
		t.Fatal("expected conflicting kubeconfigs to fail preflight")
	}
	after, err := os.ReadFile(vaultPath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("preflight changed vault: %v", err)
	}
	for _, key := range keys {
		if _, found, err := secrets.Get(key.ID(), "managed-kubeconfig"); err != nil || !found {
			t.Fatalf("legacy record lost: found=%v err=%v", found, err)
		}
	}
}

func TestVaultMigrationPreflightsCollisionWithOrdinaryInput(t *testing.T) {
	root := t.TempDir()
	vaultPath := filepath.Join(root, "fixture.kdbx")
	password := "fixture-vault-password"
	secrets, err := vaultfixture.Open(vaultPath, []byte(password))
	if err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	key := state.Key{Source: "pack", Package: "cluster-inspector", Target: "laptop"}
	if err := store.RecordInstance(state.InstanceRecord{Key: key, Name: key.Target, Local: true}); err != nil {
		t.Fatal(err)
	}
	if err := secrets.Put(key.ID(), "managed-kubeconfig", []byte("managed")); err != nil {
		t.Fatal(err)
	}
	if err := secrets.Put(key.ID(), "aact-private-inputs-v1", []byte(`{"version":1,"values":{"kubeconfig":"ordinary"}}`)); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(vaultPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := runVaultMigration(t, root, vaultPath, password); err == nil {
		t.Fatal("expected ordinary input collision to fail preflight")
	}
	after, err := os.ReadFile(vaultPath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("preflight changed vault: %v", err)
	}
	if _, found, err := secrets.Get(key.ID(), "managed-kubeconfig"); err != nil || !found {
		t.Fatalf("legacy kubeconfig lost: found=%v err=%v", found, err)
	}
	if _, found, err := secrets.Get(key.ID(), "aact-private-inputs-v1"); err != nil || !found {
		t.Fatalf("legacy input lost: found=%v err=%v", found, err)
	}
}
