package integration_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/app"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/config"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/vault"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/viewmodel"
	"github.com/paulharkink/another-agent-capability-toolkit/main/test/internal/vaultfixture"
)

func TestPackTargetVaultInputMappings(t *testing.T) {
	ctx := context.Background()
	root := copyCapabilityPackTree(t, "../../examples/capability-pack")
	targetPath := filepath.Join(root, "environments", "company-guidance", "ota.toml")
	target, err := os.ReadFile(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	// The feature maps existing schema v1 input names; no new input scope is
	// declared in the Capability manifest.
	target = append(target, []byte("\n[aact.private_inputs]\nproject = \"custom/target/label\"\n[aact.shared_inputs]\nenabled = \"logins/ot/enabled\"\n")...)
	if err := os.WriteFile(targetPath, target, 0600); err != nil {
		t.Fatal(err)
	}
	svc, store, secrets := openPackVaultInputsFixture(t, root)
	ref := config.InstanceRef{PackID: svc.Source.ID, CapabilityID: "company-guidance", Name: "ota"}
	preview, err := svc.UISetupPreview(ctx, viewmodel.SetupRequest{Ref: ref})
	if err != nil {
		t.Fatal(err)
	}
	foundEnabled := false
	for _, input := range preview.Inputs {
		if input.Definition.Name == "enabled" && (input.SharedApproved || input.SharedPath != "shared/logins/ot/enabled") {
			t.Fatalf("shared mapping preview = approved %v, path %q", input.SharedApproved, input.SharedPath)
		}
		if input.Definition.Name == "enabled" {
			foundEnabled = true
		}
	}
	if !foundEnabled {
		t.Fatal("preview did not include existing enabled input")
	}
	if err := svc.UISaveInputs(ctx, viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref}, Inputs: map[string]any{"project": "synthetic-project", "enabled": true}}); err != nil {
		t.Fatal(err)
	}
	key, err := store.ResolveInstanceKey(svc.Source.ID, "company-guidance", "ota")
	if err != nil {
		t.Fatal(err)
	}
	bindings, err := store.VaultInputBindings(key)
	if err != nil {
		t.Fatal(err)
	}
	if got := bindings["project"].Path; got != "company-guidance/custom/target/label" {
		t.Fatalf("private mapping path = %q", got)
	}
	if got := bindings["enabled"].Path; got != "company-guidance/target/ota/enabled" {
		t.Fatalf("unapproved shared mapping did not retain private path: %q", got)
	}
	privateFields, err := secrets.EntryFields([]string{"company-guidance", "custom", "target"})
	if err != nil || privateFields["label"] != "synthetic-project" {
		t.Fatalf("private mapped value missing from KeePass: %v", err)
	}
	sharedFallback, err := secrets.EntryFields([]string{"company-guidance", "target", "ota"})
	if err != nil || sharedFallback["enabled"] != "true" {
		t.Fatalf("denied shared input did not remain at private KeePass location: %v", err)
	}
	if err := svc.UISaveInputs(ctx, viewmodel.SetupInstallRequest{
		SetupRequest:    viewmodel.SetupRequest{Ref: ref},
		SharedApprovals: map[string]viewmodel.SharedInputApproval{"enabled": {Path: "shared/logins/ot/enabled", Allowed: true}},
	}); err != nil {
		t.Fatal(err)
	}
	bindings, err = store.VaultInputBindings(key)
	if err != nil || !bindings["enabled"].SharedApproved || bindings["enabled"].Path != "shared/logins/ot/enabled" {
		t.Fatalf("shared mapping approval was not saved: %+v %v", bindings["enabled"], err)
	}
	if err := secrets.SaveEntryFields([]string{"shared", "logins", "ot"}, map[string]any{"enabled": "false"}, nil); err != nil {
		t.Fatal(err)
	}
	updated := []byte("[inputs]\nproject = \"example-project\"\nenabled = false\n[aact.input_policy]\nproject = \"fixed\"\nenabled = \"default\"\n\n[aact.private_inputs]\nproject = \"custom/target/label\"\n[aact.shared_inputs]\nenabled = \"logins/other/enabled\"\n")
	if err := os.WriteFile(targetPath, updated, 0600); err != nil {
		t.Fatal(err)
	}
	changedPack, err := config.DiscoverPack(root, filepath.Join(root, "aact.toml"), "", store.Root())
	if err != nil {
		t.Fatal(err)
	}
	svc = app.New(changedPack.LegacySource(), store, app.Options{Runtime: &integratedRuntime{store: store}})
	preview, err = svc.UISetupPreview(ctx, viewmodel.SetupRequest{Ref: ref})
	if err != nil {
		t.Fatal(err)
	}
	foundEnabled = false
	for _, input := range preview.Inputs {
		if input.Definition.Name == "enabled" && (input.SharedApproved || input.SharedPath != "shared/logins/other/enabled") {
			t.Fatalf("changed mapping retained stale approval: %+v", input)
		}
		if input.Definition.Name == "enabled" {
			foundEnabled = true
		}
	}
	if !foundEnabled {
		t.Fatal("preview after mapping change did not include enabled input")
	}
	if err := svc.UISaveInputs(ctx, viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref}}); err != nil {
		t.Fatal(err)
	}
	bindings, err = store.VaultInputBindings(key)
	if err != nil || bindings["enabled"].SharedApproved || bindings["enabled"].Path != "company-guidance/target/ota/enabled" {
		t.Fatalf("changed mapping did not revoke approval and restore private location: %+v %v", bindings["enabled"], err)
	}
	updated = []byte("[inputs]\nproject = \"example-project\"\nenabled = false\n[aact.input_policy]\nproject = \"fixed\"\nenabled = \"default\"\n\n[aact.private_inputs]\nproject = \"custom/target/label\"\nenabled = \"operator/feature/flag\"\n")
	if err := os.WriteFile(targetPath, updated, 0600); err != nil {
		t.Fatal(err)
	}
	privatePack, err := config.DiscoverPack(root, filepath.Join(root, "aact.toml"), "", store.Root())
	if err != nil {
		t.Fatal(err)
	}
	svc = app.New(privatePack.LegacySource(), store, app.Options{Runtime: &integratedRuntime{store: store}})
	preview, err = svc.UISetupPreview(ctx, viewmodel.SetupRequest{Ref: ref})
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range preview.Inputs {
		if input.Definition.Name == "enabled" && (input.SharedApproved || input.SharedPath != "") {
			t.Fatalf("explicit private mapping retained shared consent: %+v", input)
		}
	}
	if err := svc.UISaveInputs(ctx, viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref}}); err != nil {
		t.Fatal(err)
	}
	bindings, err = store.VaultInputBindings(key)
	if err != nil || bindings["enabled"].SharedApproved || bindings["enabled"].Path != "company-guidance/operator/feature/flag" {
		t.Fatalf("explicit private mapping did not revoke shared approval: %+v %v", bindings["enabled"], err)
	}
	sharedValue, err := secrets.EntryFields([]string{"shared", "logins", "ot"})
	if err != nil || sharedValue["enabled"] != "false" {
		t.Fatalf("changing to private mapping altered old shared entry: %v", err)
	}
}

func TestPackPrivateMappingOverridesDeclaredSharedInput(t *testing.T) {
	ctx := context.Background()
	root := copyCapabilityPackTree(t, "../../examples/capability-pack")
	manifestPath := filepath.Join(root, "vendor", "neutral-tools", "guidance", "package.toml")
	manifest, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	manifestText := strings.ReplaceAll(string(manifest), "\r\n", "\n")
	manifestText = strings.Replace(manifestText, "schema_version = 1", "schema_version = 2", 1)
	manifestText = strings.Replace(manifestText, "[[inputs]]\nname = \"enabled\"\nlabel = \"Include review guidance\"\ntype = \"boolean\"\nrequired = true\ndefault = false", "[[shared.inputs]]\nname = \"enabled\"\nlabel = \"Review guidance\"\ntype = \"boolean\"\nrequired = true\ndefault = false\nvault_path = \"logins/${target}/enabled\"", 1)
	manifest = []byte(manifestText)
	if err := os.WriteFile(manifestPath, manifest, 0600); err != nil {
		t.Fatal(err)
	}
	targetPath := filepath.Join(root, "environments", "company-guidance", "ota.toml")
	target, err := os.ReadFile(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	target = append(target, []byte("\n[aact.private_inputs]\nenabled = \"operators/ota/review\"\n")...)
	if err := os.WriteFile(targetPath, target, 0600); err != nil {
		t.Fatal(err)
	}
	svc, store, secrets := openPackVaultInputsFixture(t, root)
	ref := config.InstanceRef{PackID: svc.Source.ID, CapabilityID: "company-guidance", Name: "ota"}
	preview, err := svc.UISetupPreview(ctx, viewmodel.SetupRequest{Ref: ref})
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range preview.Inputs {
		if input.Definition.Name == "enabled" && (input.SharedApproved || input.SharedPath != "") {
			t.Fatalf("private mapping of declared shared input showed shared consent: %+v", input)
		}
	}
	if err := svc.UISaveInputs(ctx, viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref}, Inputs: map[string]any{"enabled": true}}); err != nil {
		t.Fatal(err)
	}
	key, err := store.ResolveInstanceKey(svc.Source.ID, "company-guidance", "ota")
	if err != nil {
		t.Fatal(err)
	}
	bindings, err := store.VaultInputBindings(key)
	if err != nil || bindings["enabled"].SharedApproved || bindings["enabled"].Path != "company-guidance/operators/ota/review" {
		t.Fatalf("declared shared input ignored Pack private mapping: %+v %v", bindings["enabled"], err)
	}
	fields, err := secrets.EntryFields([]string{"company-guidance", "operators", "ota"})
	if err != nil || fields["review"] != "true" {
		t.Fatalf("private override did not save to KeePass: %v", err)
	}
}

func TestPackConsumersApproveSameMappedEntryIndependently(t *testing.T) {
	ctx := context.Background()
	root := copyCapabilityPackTree(t, "../../examples/capability-pack")
	secondaryRoot := filepath.Join(root, "vendor", "secondary")
	if err := os.MkdirAll(filepath.Join(secondaryRoot, "reader"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(secondaryRoot, "aact.toml"), []byte("schema_version = 1\npack_id = \"secondary\"\n[[catalog]]\nid = \"reader\"\nsource = \"./reader\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(secondaryRoot, "reader", "package.toml"), []byte("schema_version = 1\nid = \"reader\"\nname = \"Reader\"\n[skill]\nname = \"reader\"\n[[inputs]]\nname = \"switch\"\nlabel = \"Feature switch\"\ntype = \"boolean\"\nrequired = true\ndefault = false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(secondaryRoot, "reader", "SKILL.md"), []byte("# Reader\n"), 0600); err != nil {
		t.Fatal(err)
	}
	packManifestPath := filepath.Join(root, "aact.toml")
	packManifest, err := os.ReadFile(packManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	packManifest = append(packManifest, []byte("\n[[imports]]\ncatalog = \"./vendor/secondary/aact.toml\"\ninclude = [\"reader\"]\n[imports.overrides.reader]\nid = \"company-reader\"\n[[imports.overrides.reader.sets]]\nname = \"default\"\nskills = [\"reader\"]\n")...)
	if err := os.WriteFile(packManifestPath, packManifest, 0600); err != nil {
		t.Fatal(err)
	}
	for _, target := range []struct{ capability, input string }{{"company-guidance", "enabled"}, {"company-reader", "switch"}} {
		dir := filepath.Join(root, "environments", target.capability)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		content := "[aact.shared_inputs]\n" + target.input + " = \"logins/ot/enabled\"\n"
		if err := os.WriteFile(filepath.Join(dir, "ota.toml"), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	svc, store, _ := openPackVaultInputsFixture(t, root)
	refs := []struct {
		capability, input string
	}{{"company-guidance", "enabled"}, {"company-reader", "switch"}}
	for i, item := range refs {
		ref := config.InstanceRef{PackID: svc.Source.ID, CapabilityID: item.capability, Name: "ota"}
		preview, err := svc.UISetupPreview(ctx, viewmodel.SetupRequest{Ref: ref})
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, input := range preview.Inputs {
			if input.Definition.Name == item.input {
				found = true
				if input.SharedPath != "shared/logins/ot/enabled" || input.SharedApproved {
					t.Fatalf("consumer %s preview = path %q approved %v; want independent unchecked approval", item.capability, input.SharedPath, input.SharedApproved)
				}
			}
		}
		if !found {
			t.Fatalf("preview omitted %s input %s", item.capability, item.input)
		}
		if i == 0 {
			if err := svc.UISaveInputs(ctx, viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref}, Inputs: map[string]any{"enabled": true}, SharedApprovals: map[string]viewmodel.SharedInputApproval{"enabled": {Path: "shared/logins/ot/enabled", Allowed: true}}}); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := svc.UISaveInputs(ctx, viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref}, Inputs: map[string]any{"switch": false}}); err != nil {
				t.Fatal(err)
			}
			key, err := store.ResolveInstanceKey(svc.Source.ID, item.capability, "ota")
			if err != nil {
				t.Fatal(err)
			}
			bindings, err := store.VaultInputBindings(key)
			if err != nil || bindings["switch"].SharedApproved {
				t.Fatalf("second consumer inherited first consumer approval: %+v %v", bindings["switch"], err)
			}
			if err := svc.UISaveInputs(ctx, viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref}, SharedApprovals: map[string]viewmodel.SharedInputApproval{"switch": {Path: "shared/logins/ot/enabled", Allowed: true}}}); err != nil {
				t.Fatal(err)
			}
		}
		key, err := store.ResolveInstanceKey(svc.Source.ID, item.capability, "ota")
		if err != nil {
			t.Fatal(err)
		}
		bindings, err := store.VaultInputBindings(key)
		if err != nil || !bindings[item.input].SharedApproved || bindings[item.input].Path != "shared/logins/ot/enabled" {
			t.Fatalf("consumer %s approval not independently saved: %+v %v", item.capability, bindings[item.input], err)
		}
		preview, err = svc.UISetupPreview(ctx, viewmodel.SetupRequest{Ref: ref})
		if err != nil {
			t.Fatal(err)
		}
		index := slices.IndexFunc(preview.Inputs, func(input viewmodel.SetupInput) bool { return input.Definition.Name == item.input })
		if index < 0 || preview.Inputs[index].Value != true {
			t.Fatalf("consumer %s did not read the mapped shared value after approval", item.capability)
		}
	}
}

func openPackVaultInputsFixture(t *testing.T, root string) (*app.Service, *state.Store, *vault.Store) {
	t.Helper()
	store, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	secrets, err := vaultfixture.Open(filepath.Join(t.TempDir(), "credentials.kdbx"), []byte("fixture-vault-password"))
	if err != nil {
		t.Fatal(err)
	}
	store.SetSecretBackend(secrets)
	pack, err := config.DiscoverPack(root, filepath.Join(root, "aact.toml"), "", store.Root())
	if err != nil {
		t.Fatal(err)
	}
	svc := app.New(pack.LegacySource(), store, app.Options{Runtime: &integratedRuntime{store: store}})
	return svc, store, secrets
}
