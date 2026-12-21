package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/config"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/vault"
	"github.com/paulharkink/another-agent-capability-toolkit/main/test/internal/vaultfixture"
	keepass "github.com/tobischo/gokeepasslib/v3"
)

func TestSavedInputsAreNativeKeePassFields(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "credentials.kdbx")
	password := []byte("isolated-fixture-master-password")
	secrets, err := vaultfixture.Open(path, password)
	if err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	store.SetSecretBackend(secrets)
	key := nativeVaultTargetKey(t, store, "fixture", "eve", "ota")
	if err := store.SaveSecretInputs(key, map[string]any{"password": "synthetic-password", "token": "synthetic-token"}, nil); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	db := keepass.NewDatabase()
	db.Credentials = keepass.NewPasswordCredentials(string(password))
	if err := keepass.NewDecoder(file).Decode(db); err != nil {
		t.Fatal(err)
	}
	if err := db.UnlockProtectedEntries(); err != nil {
		t.Fatal(err)
	}
	var entry *keepass.Entry
	for i := range db.Content.Root.Groups {
		rootGroup := &db.Content.Root.Groups[i]
		if rootGroup.Name != "AACT" {
			continue
		}
		for j := range rootGroup.Groups {
			capability := &rootGroup.Groups[j]
			if capability.Name != "eve" {
				continue
			}
			for k := range capability.Groups {
				targets := &capability.Groups[k]
				if targets.Name != "target" {
					continue
				}
				for j := range targets.Entries {
					if targets.Entries[j].GetTitle() == "ota" {
						entry = &targets.Entries[j]
					}
				}
			}
		}
	}
	if entry == nil {
		t.Fatal("KeePass entry eve/ota was not created")
	}
	for name, want := range map[string]string{"password": "synthetic-password", "token": "synthetic-token"} {
		field := entry.Get(name)
		if field == nil || field.Value.Content != want {
			t.Fatalf("KeePass field %q not saved as its native value", name)
		}
		if !field.Value.Protected.Bool {
			t.Fatalf("KeePass field %q is not protected", name)
		}
	}
}

func TestOneVaultTokenGrantsWholeEntriesAcrossPaths(t *testing.T) {
	store, err := vaultfixture.Open(filepath.Join(t.TempDir(), "credentials.kdbx"), []byte("isolated-fixture-master-password"))
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		path   []string
		values map[string]any
	}{
		{[]string{"eve", "ota"}, map[string]any{"password": "synthetic-private", "token": "synthetic-token"}},
		{[]string{"shared", "clusters", "ota"}, map[string]any{"username": "synthetic-user", "password": "synthetic-shared"}},
		{[]string{"adam", "ota"}, map[string]any{"password": "synthetic-forbidden"}},
	} {
		if err := store.SaveEntryFields(item.path, item.values, nil); err != nil {
			t.Fatal(err)
		}
	}
	api := vault.NewAPI(store, nil)
	namespace := state.NewInstanceKey("11111111111111111111111111111111", "fixture", "eve", "ota").ID()
	token, err := api.IssueEntryToken(namespace, [][]string{{"eve", "ota"}, {"shared", "clusters", "ota"}, {"shared", "missing"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := api.BindTokenContainer(token, "fixture-container"); err != nil {
		t.Fatal(err)
	}
	api = vault.NewAPI(store, nil)
	if err := api.LoadTokens(); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		path   string
		code   int
		fields []string
	}{
		{"/v1/entries/eve/ota", http.StatusOK, []string{"password", "token"}},
		{"/v1/entries/shared/clusters/ota", http.StatusOK, []string{"username", "password"}},
		{"/v1/entries/shared/missing", http.StatusNotFound, nil},
		{"/v1/entries/adam/ota", http.StatusForbidden, nil},
	} {
		request := httptest.NewRequest(http.MethodGet, item.path, nil)
		request.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		api.ServeHTTP(response, request)
		if response.Code != item.code {
			t.Fatalf("entry %s status=%d, want %d", item.path, response.Code, item.code)
		}
		if item.code == http.StatusOK {
			var fields map[string]any
			if err := json.Unmarshal(response.Body.Bytes(), &fields); err != nil {
				t.Fatal(err)
			}
			for _, name := range item.fields {
				if _, ok := fields[name]; !ok {
					t.Fatalf("entry %s missing field %s", item.path, name)
				}
			}
		}
	}
	if err := api.RevokeTokensByContainerID("fixture-container"); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/v1/entries/eve/ota", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	api.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("revoked token status=%d", response.Code)
	}
	single, err := api.IssueEntryToken(namespace, [][]string{{"eve", "ota"}})
	if err != nil {
		t.Fatal(err)
	}
	request = httptest.NewRequest(http.MethodGet, "/v1/private-inputs/token", nil)
	request.Header.Set("Authorization", "Bearer "+single)
	response = httptest.NewRecorder()
	api.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("native field read status=%d", response.Code)
	}
	mapped, err := api.IssueEntryTokenForInputs(namespace, [][]string{{"eve", "ota"}, {"shared", "clusters", "ota"}}, map[string]string{"credential": "shared/clusters/ota/password"})
	if err != nil {
		t.Fatal(err)
	}
	request = httptest.NewRequest(http.MethodGet, "/v1/private-inputs/credential", nil)
	request.Header.Set("Authorization", "Bearer "+mapped)
	response = httptest.NewRecorder()
	api.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("mapped input status=%d", response.Code)
	}
	var value struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &value); err != nil || value.Value != "synthetic-shared" {
		t.Fatalf("mapped input did not read its configured field: %v", err)
	}
}

func TestRunningVaultTokenUsesUpdatedEntryPermissions(t *testing.T) {
	store, err := vaultfixture.Open(filepath.Join(t.TempDir(), "credentials.kdbx"), []byte("fixture-vault-password"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range [][]string{{"eve", "ota"}, {"shared", "clusters", "ota"}} {
		if err := store.SaveEntryFields(path, map[string]any{"password": "synthetic-value"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	api := vault.NewAPI(store, nil)
	namespace := state.NewInstanceKey("11111111111111111111111111111111", "fixture", "eve", "ota").ID()
	token, err := api.IssueEntryToken(namespace, [][]string{{"eve", "ota"}, {"shared", "clusters", "ota"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := api.BindTokenContainer(token, "fixture-container"); err != nil {
		t.Fatal(err)
	}
	if err := api.UpdateContainerEntryAccess("fixture-container", [][]string{{"eve", "ota"}}, map[string]string{"password": "eve/ota/password"}); err != nil {
		t.Fatal(err)
	}
	api = vault.NewAPI(store, nil)
	if err := api.LoadTokens(); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		path string
		want int
	}{{"/v1/entries/shared/clusters/ota", http.StatusForbidden}, {"/v1/entries/eve/ota", http.StatusOK}} {
		request := httptest.NewRequest(http.MethodGet, item.path, nil)
		request.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		api.ServeHTTP(response, request)
		if response.Code != item.want {
			t.Fatalf("updated policy for %s: got %d want %d", item.path, response.Code, item.want)
		}
	}
	if err := api.UpdateContainerEntryAccess("fixture-container", nil, nil); err != nil {
		t.Fatal(err)
	}
	api = vault.NewAPI(store, nil)
	if err := api.LoadTokens(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/v1/secrets", nil)
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	api.ServeHTTP(response, request)
	if response.Code != http.StatusForbidden {
		t.Fatalf("empty entry policy became unrestricted after reload: %d", response.Code)
	}
}

func TestStandaloneVaultMigrationMovesExistingPrivateInputs(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "credentials.kdbx")
	master := "isolated-fixture-master-password"
	secrets, err := vaultfixture.Open(path, []byte(master))
	if err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	key := state.LegacyIdentityKey{Source: "fixture", Package: "eve", Target: "ota"}
	identityMigrationLedger(t, store, "instances", []map[string]any{{"key": key, "name": "ota", "local": true}})
	old, err := json.Marshal(map[string]any{"version": 1, "values": map[string]any{"password": "synthetic-migrated-password"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := secrets.Put(key.ID(), "aact-private-inputs-v1", old); err != nil {
		t.Fatal(err)
	}
	oldPath := filepath.Join(filepath.Join(root, "instances", key.ID(), "auth"), "aact-private-inputs.json")
	if err := os.MkdirAll(filepath.Dir(oldPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldPath, old, 0600); err != nil {
		t.Fatal(err)
	}
	command := exec.Command("go", "run", "./main/cmd/aact-vault-migrate", "--state-root", root, "--vault", path)
	command.Dir, err = filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	command.Stdin = strings.NewReader(master + "\n")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("migration failed: %v: %s", err, output)
	}
	fields, err := secrets.EntryFields([]string{"eve", "target", "ota"})
	if err != nil || fields["password"] != "synthetic-migrated-password" {
		t.Fatalf("private input not migrated: %v", err)
	}
	if _, found, err := secrets.Get(key.ID(), "aact-private-inputs-v1"); err != nil || found {
		t.Fatalf("old private-input record remains: found=%v err=%v", found, err)
	}
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Fatal("old plaintext input record remains")
	}
	if err := store.MigrateIdentities(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	bindings, err := store.VaultInputBindings(nativeVaultTargetKey(t, store, "fixture", "eve", "ota"))
	if err != nil || bindings["password"].Path != "eve/target/ota/password" {
		t.Fatalf("migrated instance does not reference its private field: %v", err)
	}
}

func TestStandaloneVaultMigrationReportsUnmappedOldRecords(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "credentials.kdbx")
	master := "isolated-fixture-master-password"
	secrets, err := vaultfixture.Open(path, []byte(master))
	if err != nil {
		t.Fatal(err)
	}
	key := state.LegacyIdentityKey{Source: "fixture", Package: "eve", Target: "ota"}
	old := []byte(`{"version":1,"values":{"password":"synthetic-value"}}`)
	if err := secrets.Put(key.ID(), "aact-private-inputs-v1", old); err != nil {
		t.Fatal(err)
	}
	command := exec.Command("go", "run", "./main/cmd/aact-vault-migrate", "--state-root", root, "--vault", path)
	command.Dir, err = filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	command.Stdin = strings.NewReader(master + "\n")
	if output, err := command.CombinedOutput(); err == nil {
		t.Fatalf("migration silently ignored an unmapped old record: %s", output)
	}
	if _, found, err := secrets.Get(key.ID(), "aact-private-inputs-v1"); err != nil || !found {
		t.Fatalf("unmapped old record was not preserved: found=%v err=%v", found, err)
	}
}

func TestStandaloneVaultMigrationPreservesConflictingOldRecords(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "credentials.kdbx")
	master := "isolated-fixture-master-password"
	secrets, err := vaultfixture.Open(path, []byte(master))
	if err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	key := state.LegacyIdentityKey{Source: "fixture", Package: "eve", Target: "ota"}
	identityMigrationLedger(t, store, "instances", []map[string]any{{"key": key, "name": "ota", "local": true}})
	if err := secrets.Put(key.ID(), "aact-private-inputs-v1", []byte(`{"version":1,"values":{"password":"one"}}`)); err != nil {
		t.Fatal(err)
	}
	oldPath := filepath.Join(filepath.Join(root, "instances", key.ID(), "auth"), "aact-private-inputs.json")
	if err := os.MkdirAll(filepath.Dir(oldPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldPath, []byte(`{"version":1,"values":{"password":"two"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	command := exec.Command("go", "run", "./main/cmd/aact-vault-migrate", "--state-root", root, "--vault", path)
	command.Dir, _ = filepath.Abs("../..")
	command.Stdin = strings.NewReader(master + "\n")
	if output, err := command.CombinedOutput(); err == nil || !strings.Contains(string(output), "conflicting old input records") {
		t.Fatalf("migration did not report conflict: %s", output)
	}
	if _, found, err := secrets.Get(key.ID(), "aact-private-inputs-v1"); err != nil || !found {
		t.Fatal("old Vault record was not preserved")
	}
	if _, err := os.Stat(oldPath); err != nil {
		t.Fatal("old plaintext record was not preserved")
	}
}

func TestStandaloneVaultMigrationReportsUnmappedPlaintextRecords(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "credentials.kdbx")
	if _, err := vaultfixture.Open(path, []byte("fixture-vault-password")); err != nil {
		t.Fatal(err)
	}
	key := state.LegacyIdentityKey{Source: "fixture", Package: "eve", Target: "ota"}
	oldPath := filepath.Join(root, "instances", key.ID(), "auth", "aact-private-inputs.json")
	if err := os.MkdirAll(filepath.Dir(oldPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldPath, []byte(`{"version":1,"values":{"password":"synthetic-value"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	command := exec.Command("go", "run", "./main/cmd/aact-vault-migrate", "--state-root", root, "--vault", path)
	command.Dir, _ = filepath.Abs("../..")
	command.Stdin = strings.NewReader("fixture-vault-password\n")
	if output, err := command.CombinedOutput(); err == nil {
		t.Fatalf("migration silently ignored unmapped plaintext record: %s", output)
	}
	if _, err := os.Stat(oldPath); err != nil {
		t.Fatal("unmapped plaintext source was not preserved")
	}
}

func TestStandaloneVaultMigrationDoesNotCreateMissingVault(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "missing.kdbx")
	command := exec.Command("go", "run", "./main/cmd/aact-vault-migrate", "--state-root", root, "--vault", path)
	command.Dir, _ = filepath.Abs("../..")
	command.Stdin = strings.NewReader("fixture-vault-password\n")
	if output, err := command.CombinedOutput(); err == nil {
		t.Fatalf("migration accepted a missing Vault: %s", output)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("migration created missing Vault: %v", err)
	}
}

func TestStandaloneVaultMigrationFindsPackPresetWithoutInstanceRecord(t *testing.T) {
	root := t.TempDir()
	packRoot, err := filepath.Abs("../../examples/capability-pack")
	if err != nil {
		t.Fatal(err)
	}
	pack, err := config.DiscoverPack(packRoot, filepath.Join(packRoot, "aact.toml"), "", root)
	if err != nil {
		t.Fatal(err)
	}
	if err := state.WriteJSON(filepath.Join(root, "manager", "sources.json"), []map[string]string{{"id": pack.ID, "root": packRoot, "manifest_path": filepath.Join(packRoot, "aact.toml")}}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "credentials.kdbx")
	secrets, err := vaultfixture.Open(path, []byte("fixture-vault-password"))
	if err != nil {
		t.Fatal(err)
	}
	key := state.LegacyIdentityKey{Source: pack.ID, Package: "company-guidance", Target: "ota"}
	if err := secrets.Put(key.ID(), "aact-private-inputs-v1", []byte(`{"version":1,"values":{"password":"synthetic-value"}}`)); err != nil {
		t.Fatal(err)
	}
	command := exec.Command("go", "run", "./main/cmd/aact-vault-migrate", "--state-root", root, "--vault", path)
	command.Dir, err = filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	command.Stdin = strings.NewReader("fixture-vault-password\n")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("migrate Pack preset: %v: %s", err, output)
	}
	fields, err := secrets.EntryFields([]string{"company-guidance", "target", "ota"})
	if err != nil || fields["password"] != "synthetic-value" {
		t.Fatalf("Pack preset credential not migrated: %v", err)
	}
}

func TestNativeInputRevisionChangesWhenCredentialRotates(t *testing.T) {
	root := t.TempDir()
	secrets, err := vaultfixture.Open(filepath.Join(root, "credentials.kdbx"), []byte("isolated-fixture-master-password"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	store.SetSecretBackend(secrets)
	key := nativeVaultTargetKey(t, store, "fixture", "eve", "ota")
	if err := store.SaveSecretInputs(key, map[string]any{"password": "synthetic-first"}, nil); err != nil {
		t.Fatal(err)
	}
	first, err := store.SecretInputsRevision(key)
	if err != nil || first == "" {
		t.Fatalf("first credential revision is unavailable: %v", err)
	}
	if err := store.SaveSecretInputs(key, map[string]any{"password": "synthetic-second"}, nil); err != nil {
		t.Fatal(err)
	}
	second, err := store.SecretInputsRevision(key)
	if err != nil || second == "" || first == second {
		t.Fatalf("credential rotation did not update revision: %v", err)
	}
}

func TestSavedInstanceUsesItsResolvedPrivateVaultPath(t *testing.T) {
	root := t.TempDir()
	secrets, err := vaultfixture.Open(filepath.Join(root, "credentials.kdbx"), []byte("isolated-fixture-master-password"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	store.SetSecretBackend(secrets)
	key := nativeVaultTargetKey(t, store, "fixture", "eve", "ota")
	if err := store.SaveVaultInputBindings(key, map[string]state.VaultInputBinding{"password": {Path: "eve/service/secret"}}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveSecretInputs(key, map[string]any{"password": "synthetic-bound-value"}, nil); err != nil {
		t.Fatal(err)
	}
	fields, err := secrets.EntryFields([]string{"eve", "service"})
	if err != nil || fields["secret"] != "synthetic-bound-value" {
		t.Fatalf("resolved private path was not used: %v", err)
	}
	values, err := store.SecretInputs(key)
	if err != nil || values["password"] != "synthetic-bound-value" {
		t.Fatalf("bound input could not be read: %v", err)
	}
}

func TestInstanceCannotUseAnotherCapabilityPrivateVaultPath(t *testing.T) {
	root := t.TempDir()
	secrets, err := vaultfixture.Open(filepath.Join(root, "credentials.kdbx"), []byte("fixture-vault-password"))
	if err != nil {
		t.Fatal(err)
	}
	store, err := state.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	store.SetSecretBackend(secrets)
	key := nativeVaultTargetKey(t, store, "fixture", "eve", "ota")
	if err := store.SaveVaultInputBindings(key, map[string]state.VaultInputBinding{"password": {Path: "adam/banking/password"}}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveSecretInputs(key, map[string]any{"password": "synthetic-forbidden"}, nil); err == nil {
		t.Fatal("another capability's private path was accepted")
	}
	fields, err := secrets.EntryFields([]string{"adam", "banking"})
	if err != nil || len(fields) != 0 {
		t.Fatal("another capability's private entry was modified")
	}
}

func nativeVaultTargetKey(t *testing.T, store *state.Store, pack, capability, target string) state.Key {
	t.Helper()
	owner, err := store.InstallationID()
	if err != nil {
		t.Fatal(err)
	}
	key := state.NewInstanceKey(owner, pack, capability, target)
	key.Target = target
	return key
}
