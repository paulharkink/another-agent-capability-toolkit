package integration

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
)

func TestInstanceIdentityMigrationSeparateInstallations(t *testing.T) {
	for _, windowsFirst := range []bool{false, true} {
		name := "WSL upgrades first"
		if windowsFirst {
			name = "Windows upgrades first"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			wsl := identityMigrationStore(t, "11111111111111111111111111111111")
			windows := identityMigrationStore(t, "22222222222222222222222222222222")
			ap := state.LegacyIdentityKey{Source: "dso", Package: "cluster-inspector", Target: "ap"}
			polyrepo := state.LegacyIdentityKey{Source: "dso", Package: "polyrepo", SharedInstance: true}
			winTarget := state.LegacyIdentityKey{Source: "dso", Package: "polyrepo", Target: "windows"}
			wslTarget := state.LegacyIdentityKey{Source: "dso", Package: "polyrepo", Target: "wsl"}
			maps := state.LegacyIdentityKey{Source: "dso", Package: "git-repo-map", Target: "local"}
			adopted := state.LegacyIdentityKey{Source: "dso", Package: "legacy-auth", Environment: "legacy", Target: "target"}
			wslOwner, _ := wsl.InstallationID()
			windowsOwner, _ := windows.InstallationID()
			capabilities := []state.IdentityMigrationCapability{
				{Source: "dso", Package: "cluster-inspector", MCPDefinitions: []string{"cluster-inspector"}, Targets: []string{"ap"}},
				{Source: "dso", Package: "polyrepo", SharedTargets: true, MCPDefinitions: []string{"polyrepo"}},
				{Source: "dso", Package: "git-repo-map", Targets: []string{"local"}},
				{Source: "dso", Package: "legacy-auth", MCPDefinitions: []string{"legacy-auth"}},
			}
			selection := &state.InstanceSelection{ItemIDs: []string{"mcp:cluster-inspector"}, DestinationIDs: []string{"opencode"}}
			identityMigrationLedger(t, wsl, "instances", []map[string]any{
				{"key": ap, "name": "ap", "local": true, "selection": selection},
				{"key": polyrepo, "name": "polyrepo", "local": true},
				{"key": winTarget, "name": "windows", "local": true},
				{"key": maps, "name": "local", "local": true},
			})
			identityMigrationLedger(t, windows, "instances", []map[string]any{
				{"key": polyrepo, "name": "polyrepo", "local": true},
				{"key": wslTarget, "name": "wsl", "local": true},
			})
			apObservation := identityMigrationObservation(t, ap, wslOwner, "cluster-inspector", "ap-container", "cluster-inspector-ap", "http://localhost:11111/mcp")
			winObservation := identityMigrationObservation(t, polyrepo, windowsOwner, "polyrepo", "windows-container", "polyrepo-windows", "http://localhost:22222/mcp")
			wslObservation := identityMigrationObservation(t, polyrepo, wslOwner, "polyrepo", "wsl-container", "polyrepo-wsl", "http://localhost:33333/mcp")
			oldGenerated := filepath.Join(wsl.Root(), "generated", maps.ID(), "git-repo-map")
			identityMigrationFile(t, filepath.Join(oldGenerated, "SKILL.md"), "# repositories\n")
			generatedDestination := filepath.Join(t.TempDir(), "git-repo-map")
			// Creating symlinks on Windows may require Developer Mode. The saved
			// skill and other migration behaviors are still tested without it.
			linkMode := "copy"
			if err := os.Symlink(oldGenerated, generatedDestination); err == nil {
				linkMode = "symlink"
			}
			identityMigrationFile(t, filepath.Join(wsl.Root(), "instances", maps.ID(), "saved-skills", "git-repo-map", "SKILL.md"), "# saved repositories\n")
			identityMigrationFile(t, filepath.Join(wsl.Root(), "instances", ap.ID(), "auth", "kubeconfig"), "fixture kubeconfig")
			adoptedAuth := filepath.Join(wsl.Root(), "profiles", "legacy", "target")
			identityMigrationFile(t, filepath.Join(adoptedAuth, "state"), "adopted authentication")
			if err := state.WriteJSON(filepath.Join(wsl.Root(), "manager", "auth-aliases.json"), map[string]string{adopted.ID(): adoptedAuth}); err != nil {
				t.Fatal(err)
			}
			identityMigrationLedger(t, wsl, "installations", []map[string]any{
				identityMigrationRuntimeRow(ap, apObservation),
				identityMigrationRuntimeRow(polyrepo, wslObservation),
				{"key": maps, "component": "skill", "agent_id": "opencode", "source_path": oldGenerated, "destination": generatedDestination, "mode": linkMode},
			})
			identityMigrationLedger(t, windows, "installations", []map[string]any{
				identityMigrationRuntimeRow(polyrepo, winObservation),
				{"key": ap, "component": "mcp", "agent_id": "opencode", "registration_name": apObservation.Reference.RegistrationName, "url": apObservation.Reference.URL, "external_registration": true},
			})
			binding := state.VaultInputBinding{Path: "cluster-inspector/target/ap/kubeconfig"}
			identityMigrationAnswer(t, wsl, ap, map[string]any{
				"version": 1, "values": map[string]any{"name": "ap"},
				"vault_input_bindings":      map[string]state.VaultInputBinding{"kubeconfig": binding},
				"pending_auth_input_groups": map[string]any{ap.ID(): map[string]string{"identity": "pending"}},
			})
			identityMigrationAnswer(t, wsl, polyrepo, map[string]any{"version": 1, "values": map[string]any{"port": 33333}})
			identityMigrationAnswer(t, wsl, winTarget, map[string]any{"version": 1, "values": map[string]any{"address": "windows"}})
			identityMigrationAnswer(t, windows, wslTarget, map[string]any{"version": 1, "values": map[string]any{"address": "wsl"}})

			apRuntime := identityMigrationRuntimeKey(t, apObservation)
			wslRuntime := identityMigrationRuntimeKey(t, wslObservation)
			winRuntime := identityMigrationRuntimeKey(t, winObservation)
			modern := func(observation state.IdentityMigrationRuntime) state.IdentityMigrationRuntime {
				observation.Reference.Key = identityMigrationRuntimeKey(t, observation)
				observation.Reference.RuntimeShared = true
				observation.LegacyKey = nil
				return observation
			}
			migrate := func(store *state.Store, observations ...state.IdentityMigrationRuntime) {
				t.Helper()
				if err := store.MigrateIdentities(ctx, observations, capabilities...); err != nil {
					t.Fatal(err)
				}
				if done, err := store.IdentitiesMigrated(); err != nil || !done {
					t.Fatalf("migration has not committed: %v, %v", done, err)
				}
			}
			if windowsFirst {
				migrate(windows, apObservation, winObservation, wslObservation)
				migrate(wsl, apObservation, modern(winObservation), wslObservation)
			} else {
				// Simulate failure after moving and rewriting state, just before
				// publishing the captured runtime references. The second process
				// can finish the saved plan without inspecting Docker again.
				blocked := filepath.Join(wsl.Root(), "manager", "runtime-references.json")
				if err := os.Mkdir(blocked, 0700); err != nil {
					t.Fatal(err)
				}
				if err := wsl.MigrateIdentities(ctx, []state.IdentityMigrationRuntime{apObservation, winObservation, wslObservation}, capabilities...); err == nil {
					t.Fatal("migration unexpectedly succeeded with an obstructed runtime reference destination")
				}
				if err := os.Remove(blocked); err != nil {
					t.Fatal(err)
				}
				migrate(wsl)
				migrate(windows, modern(apObservation), winObservation, modern(wslObservation))
			}
			// Nothing remains dependent on an old identity decoder after commit.
			migrate(wsl)
			migrate(windows)
			if wslRuntime.InstanceID == winRuntime.InstanceID {
				t.Fatal("same-named Polyrepo instances collided across installations")
			}
			for _, item := range []struct {
				store *state.Store
				key   state.Key
			}{{wsl, apRuntime.Parent()}, {wsl, wslRuntime.Parent()}, {windows, winRuntime.Parent()}} {
				records, err := item.store.Instances()
				if err != nil {
					t.Fatal(err)
				}
				found := false
				for _, record := range records {
					if record.Key == item.key {
						found = true
						if !record.RuntimeShared || (item.key == apRuntime.Parent() && (record.Selection == nil || len(record.Selection.ItemIDs) != 1)) {
							t.Fatalf("migrated instance lost sharing or selection: %+v", record)
						}
					}
					if record.Key.Parent() == item.key && record.Key.Target != "" && record.Selection != nil {
						t.Fatalf("selection remained attached to target: %+v", record)
					}
				}
				if !found {
					t.Fatalf("migrated instance is missing: %+v", item.key)
				}
			}
			foreign := false
			rows, err := windows.Installations()
			if err != nil {
				t.Fatal(err)
			}
			for _, row := range rows {
				if row.Component == "mcp" && row.RegistrationName == apObservation.Reference.RegistrationName && row.Key == apRuntime && row.ExternalRegistration {
					foreign = true
				}
			}
			if !foreign {
				t.Fatal("Windows' existing WSL-owned Cluster Inspector registration lost its owner identity")
			}
			apTarget := apRuntime
			apTarget.MCPDefinition = ""
			values, err := wsl.Answers(apTarget)
			if err != nil || values["name"] != "ap" {
				t.Fatalf("target answers lost: %+v, %v", values, err)
			}
			bindings, err := wsl.VaultInputBindings(apTarget)
			if err != nil || bindings["kubeconfig"] != binding {
				t.Fatalf("Vault reference changed: %+v, %v", bindings, err)
			}
			pending, err := wsl.PendingAuthInputGroups(apTarget, apRuntime.ID())
			if err != nil || pending["identity"] != "pending" {
				t.Fatalf("pending authentication value lost: %+v, %v", pending, err)
			}
			identityMigrationVerifyFile(t, filepath.Join(wsl.AuthDir(apRuntime), "kubeconfig"), "fixture kubeconfig")
			adoptedRuntime := state.NewInstanceKey(wslOwner, adopted.Source, adopted.Package, adopted.Target)
			adoptedRuntime.Target, adoptedRuntime.MCPDefinition = adopted.Target, "legacy-auth"
			identityMigrationVerifyFile(t, filepath.Join(wsl.AuthDir(adoptedRuntime), "state"), "adopted authentication")
			wslPeer := wslRuntime.Parent()
			wslPeer.Target = "windows"
			values, err = wsl.Answers(wslPeer)
			if err != nil || values["address"] != "windows" {
				t.Fatalf("Polyrepo target answers lost: %+v, %v", values, err)
			}
			windowsPeer := winRuntime.Parent()
			windowsPeer.Target = "wsl"
			values, err = windows.Answers(windowsPeer)
			if err != nil || values["address"] != "wsl" {
				t.Fatalf("Windows Polyrepo target answers lost: %+v, %v", values, err)
			}
			mapParent := state.NewInstanceKey(wslOwner, "dso", "git-repo-map", "local")
			newGenerated := filepath.Join(wsl.GeneratedDir(mapParent), "git-repo-map")
			identityMigrationVerifyFile(t, filepath.Join(newGenerated, "SKILL.md"), "# repositories\n")
			identityMigrationVerifyFile(t, filepath.Join(oldGenerated, "SKILL.md"), "# repositories\n")
			identityMigrationVerifyFile(t, filepath.Join(wsl.KeyDir(mapParent), "saved-skills", "git-repo-map", "SKILL.md"), "# saved repositories\n")
			if linkMode == "symlink" {
				if target, err := os.Readlink(generatedDestination); err != nil || target != newGenerated {
					t.Fatalf("generated skill still points at old identity: %q, %v", target, err)
				}
			}
		})
	}
}

func TestIdentityMigrationArchivesEmptyOrphanAnswers(t *testing.T) {
	store := identityMigrationStore(t, "11111111111111111111111111111111")
	removed := state.LegacyIdentityKey{Source: "old-pack", Package: "find-session", Target: "default"}
	unknown := state.LegacyIdentityKey{Source: "unremembered-pack", Package: "old-skill", Target: "default"}
	configured := state.LegacyIdentityKey{Source: "old-pack", Package: "configured-skill", Target: "default"}
	for _, key := range []state.LegacyIdentityKey{removed, unknown} {
		identityMigrationAnswer(t, store, key, map[string]any{"version": 1, "values": map[string]any{}})
	}
	identityMigrationAnswer(t, store, configured, map[string]any{"version": 1, "values": map[string]any{"mode": "fixture"}})
	if err := store.MigrateIdentities(context.Background(), nil,
		state.IdentityMigrationCapability{Source: removed.Source, Package: removed.Package},
		state.IdentityMigrationCapability{Source: configured.Source, Package: configured.Package}); err != nil {
		t.Fatal(err)
	}
	for _, key := range []state.LegacyIdentityKey{removed, unknown} {
		oldPath := filepath.Join(store.Root(), "answers", key.ID()+".json")
		if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
			t.Fatalf("empty orphan answer remained active: %v", err)
		}
		if _, err := os.Stat(oldPath + ".aact-v1-backup"); err != nil {
			t.Fatalf("empty orphan answer was not archived: %v", err)
		}
	}
	owner, err := store.InstallationID()
	if err != nil {
		t.Fatal(err)
	}
	key := state.NewInstanceKey(owner, configured.Source, configured.Package, configured.Target)
	key.Target = configured.Target
	values, err := store.Answers(key)
	if err != nil || values["mode"] != "fixture" {
		t.Fatalf("unrecorded default skill settings were lost: %v, %v", values, err)
	}
	records, err := store.Instances()
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if record.Key.Parent() != key.Parent() {
			t.Fatalf("migration created a phantom instance for an empty answer: %+v", record)
		}
	}
}

func TestIdentityMigrationRejectsUnresolvedOrphanData(t *testing.T) {
	for _, test := range []struct {
		name     string
		answer   map[string]any
		artifact bool
	}{
		{"populated values", map[string]any{"version": 1, "values": map[string]any{"mode": "fixture"}}, false},
		{"unknown field", map[string]any{"version": 1, "values": map[string]any{}, "future_field": map[string]any{"setting": "fixture"}}, false},
		{"associated artifact", map[string]any{"version": 1, "values": map[string]any{}}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := identityMigrationStore(t, "11111111111111111111111111111111")
			key := state.LegacyIdentityKey{Source: "unknown-pack", Package: "removed-skill", Target: "default"}
			identityMigrationAnswer(t, store, key, test.answer)
			if test.artifact {
				identityMigrationFile(t, filepath.Join(store.Root(), "generated", key.ID(), "skill", "SKILL.md"), "# existing skill\n")
			}
			if err := store.MigrateIdentities(context.Background(), nil); err == nil {
				t.Fatal("migration accepted unidentified data")
			}
			if _, err := os.Stat(filepath.Join(store.Root(), "answers", key.ID()+".json")); err != nil {
				t.Fatalf("migration changed unidentified data before failing: %v", err)
			}
			if done, err := store.IdentitiesMigrated(); err != nil || done {
				t.Fatalf("migration committed despite unresolved data: %v, %v", done, err)
			}
		})
	}
}

func identityMigrationStore(t *testing.T, owner string) *state.Store {
	t.Helper()
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	identityMigrationFile(t, filepath.Join(store.Root(), "manager", "installation-id"), owner+"\n")
	return store
}

func identityMigrationFile(t *testing.T, path, value string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
}

func identityMigrationVerifyFile(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil || string(data) != want {
		t.Fatalf("migrated file %q: %q, %v", path, string(data), err)
	}
}

func identityMigrationLedger(t *testing.T, store *state.Store, name string, rows []map[string]any) {
	t.Helper()
	if err := state.WriteJSON(filepath.Join(store.Root(), "manager", name+".json"), map[string]any{"version": 1, name: rows}); err != nil {
		t.Fatal(err)
	}
}

func identityMigrationAnswer(t *testing.T, store *state.Store, key state.LegacyIdentityKey, answer map[string]any) {
	t.Helper()
	if err := state.WriteJSON(filepath.Join(store.Root(), "answers", key.ID()+".json"), answer); err != nil {
		t.Fatal(err)
	}
}

func identityMigrationObservation(t *testing.T, key state.LegacyIdentityKey, owner, definition, container, registration, url string) state.IdentityMigrationRuntime {
	t.Helper()
	return state.IdentityMigrationRuntime{
		LegacyKey: &key,
		Reference: state.RuntimeReference{Key: state.Key{MCPDefinition: definition}, OwnerID: owner, ContainerID: container, RegistrationName: registration, URL: url},
		Running:   true,
	}
}

func identityMigrationRuntimeKey(t *testing.T, observation state.IdentityMigrationRuntime) state.Key {
	t.Helper()
	key, err := observation.LegacyKey.RuntimeKey(observation.Reference.OwnerID, observation.Reference.Key.MCPDefinition)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func identityMigrationRuntimeRow(key state.LegacyIdentityKey, observation state.IdentityMigrationRuntime) map[string]any {
	return map[string]any{"key": key, "component": "runtime", "agent_id": "docker", "source_path": observation.Reference.ContainerID, "registration_name": observation.Reference.RegistrationName, "url": observation.Reference.URL}
}
