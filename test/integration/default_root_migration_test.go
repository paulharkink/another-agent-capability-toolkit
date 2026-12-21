package integration

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/vault"
)

func TestDefaultRootMigrationPreservesStateAndSecretInputs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows already uses the AACT state directory name")
	}
	moduleCache, err := exec.Command("go", "env", "GOMODCACHE").Output()
	if err != nil {
		t.Fatal(err)
	}
	stateHome := t.TempDir()
	legacyRoot := filepath.Join(stateHome, "agent-skills")
	newRoot := filepath.Join(stateHome, "aact")
	setDefaultRootTestEnvironment(t, stateHome)

	legacyStore, err := state.Open(legacyRoot)
	if err != nil {
		t.Fatal(err)
	}
	installationID, err := legacyStore.InstallationID()
	if err != nil {
		t.Fatal(err)
	}
	oldKey := state.LegacyIdentityKey{Source: "fixture-source", Package: "fixture-pack", Target: "fixture-instance"}
	identityMigrationLedger(t, legacyStore, "installations", []map[string]any{{"key": oldKey, "agent_id": "fixture-agent", "component": "mcp", "destination": "fixture destination", "mode": "managed"}})
	identityMigrationAnswer(t, legacyStore, oldKey, map[string]any{"version": 1, "values": map[string]any{"region": "eu-test"}})
	legacyAuth := filepath.Join(legacyRoot, "profiles", "shared-auth")
	if err := state.WriteJSON(filepath.Join(legacyRoot, "manager", "auth-aliases.json"), map[string]string{oldKey.ID(): legacyAuth}); err != nil {
		t.Fatal(err)
	}
	if err := state.WriteJSON(filepath.Join(legacyAuth, "aact-private-inputs.json"), map[string]any{"version": 1, "values": map[string]any{"fixture_token": "synthetic-migration-secret"}}); err != nil {
		t.Fatal(err)
	}

	migratedStore, err := state.Open("")
	if err != nil {
		t.Fatalf("open default root and migrate legacy state: %v", err)
	}
	if migratedStore.Root() != newRoot {
		t.Fatalf("default state root=%q, want %q", migratedStore.Root(), newRoot)
	}
	migratedID, err := migratedStore.InstallationID()
	if err != nil || migratedID != installationID {
		t.Fatalf("installation ID after migration=%q, err=%v; want %q", migratedID, err, installationID)
	}
	newAuth := filepath.Join(newRoot, "profiles", "shared-auth")
	if got, err := migratedStore.LegacyVaultMigrationAuthDir(oldKey); err != nil || got != newAuth {
		t.Fatalf("auth directory after migration=%q, want %q (%v)", got, newAuth, err)
	}
	if _, err := os.Stat(legacyRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy state root remains after migration: %v", err)
	}

	vaultPath := filepath.Join(t.TempDir(), "credentials.kdbx")
	secretStore, err := vault.Open(vaultPath, []byte("isolated-migration-password"))
	if err != nil {
		t.Fatal(err)
	}
	migratedStore.SetSecretBackend(secretStore)
	command := exec.Command("go", "run", "./main/cmd/aact-vault-migrate", "--state-root", newRoot, "--vault", vaultPath)
	command.Env = append(os.Environ(), "GOMODCACHE="+strings.TrimSpace(string(moduleCache)))
	command.Dir, err = filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	command.Stdin = strings.NewReader("isolated-migration-password\n")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("migrate legacy private inputs: %v: %s", err, output)
	}
	if err := migratedStore.MigrateIdentities(context.Background(), nil, state.IdentityMigrationCapability{Source: oldKey.Source, Package: oldKey.Package, MCPDefinitions: []string{"fixture"}}); err != nil {
		t.Fatal(err)
	}
	key := state.NewInstanceKey(installationID, oldKey.Source, oldKey.Package, oldKey.Target)
	key.Target = oldKey.Target
	runtimeKey := key
	runtimeKey.MCPDefinition = "fixture"
	installation := state.Installation{Key: runtimeKey, AgentID: "fixture-agent", Component: "mcp", Destination: "fixture destination", Mode: "managed"}
	rows, err := migratedStore.Installations()
	if err != nil || !reflect.DeepEqual(rows, []state.Installation{installation}) {
		t.Fatalf("installations after migration=%#v, err=%v", rows, err)
	}
	answers, err := migratedStore.Answers(key)
	if err != nil || answers["region"] != "eu-test" {
		t.Fatalf("answers after migration=%#v, err=%v", answers, err)
	}
	if got := migratedStore.AuthDir(runtimeKey); got != newAuth {
		t.Fatalf("auth directory after identity migration=%q, want %q", got, newAuth)
	}
	secrets, err := migratedStore.SecretInputs(key)
	if err != nil || secrets["fixture_token"] != "synthetic-migration-secret" {
		t.Fatalf("private input after Vault migration=%#v, err=%v", secrets, err)
	}
	assertDefaultRootTreeDoesNotContain(t, stateHome, "synthetic-migration-secret")
}

func TestDefaultRootConflictPreservesBothRoots(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows already uses the AACT state directory name")
	}
	stateHome := t.TempDir()
	legacyRoot := filepath.Join(stateHome, "agent-skills")
	newRoot := filepath.Join(stateHome, "aact")
	setDefaultRootTestEnvironment(t, stateHome)
	writeDefaultRootFixture(t, filepath.Join(legacyRoot, "legacy-marker"), "legacy-state")
	writeDefaultRootFixture(t, filepath.Join(newRoot, "aact-marker"), "aact-state")

	_, err := state.Open("")
	if err == nil {
		t.Fatal("opening populated legacy and AACT roots unexpectedly succeeded")
	}
	for _, expected := range []string{legacyRoot, newRoot, "choose which directory to keep"} {
		if !strings.Contains(err.Error(), expected) {
			t.Errorf("conflict error %q does not contain %q", err, expected)
		}
	}
	for path, want := range map[string]string{
		filepath.Join(legacyRoot, "legacy-marker"): "legacy-state",
		filepath.Join(newRoot, "aact-marker"):      "aact-state",
	} {
		got, readErr := os.ReadFile(path)
		if readErr != nil || string(got) != want {
			t.Errorf("conflict changed %q: got %q, err=%v", path, got, readErr)
		}
	}
}

func TestReadOnlyDefaultRootOpenDoesNotMigrateOrCreateRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows already uses the AACT state directory name")
	}
	stateHome := t.TempDir()
	legacyRoot := filepath.Join(stateHome, "agent-skills")
	newRoot := filepath.Join(stateHome, "aact")
	setDefaultRootTestEnvironment(t, stateHome)
	marker := filepath.Join(legacyRoot, "legacy-marker")
	writeDefaultRootFixture(t, marker, "preserve")

	store, err := state.OpenReadOnly("")
	if err != nil {
		t.Fatal(err)
	}
	if store.Root() != legacyRoot {
		t.Fatalf("read-only root=%q, want legacy root %q", store.Root(), legacyRoot)
	}
	if got, err := os.ReadFile(marker); err != nil || string(got) != "preserve" {
		t.Fatalf("read-only open changed legacy state: got %q, err=%v", got, err)
	}
	if _, err := os.Stat(newRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only open created AACT root: %v", err)
	}
}

func TestDefaultRootInitializationAndOverrides(t *testing.T) {
	t.Run("fresh default", func(t *testing.T) {
		stateHome := t.TempDir()
		setDefaultRootTestEnvironment(t, stateHome)
		store, err := state.Open("")
		if err != nil {
			t.Fatal(err)
		}
		want := defaultRootForTest(stateHome)
		if store.Root() != want {
			t.Fatalf("default state root=%q, want %q", store.Root(), want)
		}
		if id, err := store.InstallationID(); err != nil || id == "" {
			t.Fatalf("fresh default root could not create installation identity: id=%q err=%v", id, err)
		}
	})

	for _, tc := range []struct {
		name     string
		openRoot func(string) string
		stateEnv bool
	}{
		{name: "explicit state root", openRoot: func(override string) string { return override }},
		{name: "AACT_STATE_DIR", openRoot: func(string) string { return "" }, stateEnv: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateHome := t.TempDir()
			setDefaultRootTestEnvironment(t, stateHome)
			legacyRoot := filepath.Join(stateHome, "agent-skills")
			marker := filepath.Join(legacyRoot, "legacy-marker")
			writeDefaultRootFixture(t, marker, "preserve")
			override := filepath.Join(stateHome, "override")
			if tc.stateEnv {
				t.Setenv("AACT_STATE_DIR", override)
			}
			store, err := state.Open(tc.openRoot(override))
			if err != nil {
				t.Fatal(err)
			}
			if store.Root() != override {
				t.Fatalf("override state root=%q, want %q", store.Root(), override)
			}
			if got, err := os.ReadFile(marker); err != nil || string(got) != "preserve" {
				t.Fatalf("override moved legacy state: got %q, err=%v", got, err)
			}
		})
	}
}

func setDefaultRootTestEnvironment(t *testing.T, stateHome string) {
	t.Helper()
	home := t.TempDir()
	localAppData := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", localAppData)
	t.Setenv("XDG_STATE_HOME", stateHome)
	t.Setenv("AACT_STATE_DIR", "")
}

func defaultRootForTest(stateHome string) string {
	if runtime.GOOS == "windows" {
		return filepath.Join(os.Getenv("LOCALAPPDATA"), "aact", "state")
	}
	return filepath.Join(stateHome, "aact")
}

func writeDefaultRootFixture(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
}

func assertDefaultRootTreeDoesNotContain(t *testing.T, root, secret string) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		contents, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(contents), secret) {
			t.Errorf("isolated state file %q still contains synthetic plaintext secret", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("scan isolated state for plaintext fixture secret: %v", err)
	}
}
