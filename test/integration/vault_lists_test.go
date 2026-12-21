package integration_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/app"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/catalog"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/config"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/state"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/vault"
	"github.com/paulharkink/another-agent-capability-toolkit/main/internal/viewmodel"
)

func TestVaultListsSaveAndReload(t *testing.T) {
	for _, version := range []string{"1", "2"} {
		t.Run(version, func(t *testing.T) {
			root := t.TempDir()
			section := "[[inputs]]"
			if version == "2" {
				section = "[[target.inputs]]"
			}
			manifest := "schema_version = " + version + "\nid = \"eve\"\nname = \"Eve\"\n[skill]\nname = \"eve\"\n" + section + "\nname = \"passwords\"\ntype = \"secret\"\nmultiple = true\n" + section + "\nname = \"scalar\"\ntype = \"secret\"\n"
			if version == "2" {
				manifest += section + "\nname = \"numbers\"\ntype = \"integer\"\nmultiple = true\nvault_path = \"target/${target}/numbers\"\n" + section + "\nname = \"flags\"\ntype = \"boolean\"\nmultiple = true\nvault_path = \"target/${target}/flags\"\n" + section + "\nname = \"text\"\ntype = \"string\"\nvault_path = \"target/${target}/text\"\n"
			}
			if err := os.WriteFile(filepath.Join(root, "package.toml"), []byte(manifest), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "SKILL.md"), []byte("# Eve\n"), 0600); err != nil {
				t.Fatal(err)
			}
			p, err := catalog.Load(root)
			if err != nil {
				t.Fatal(err)
			}
			st, err := state.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			v, err := vault.Open(filepath.Join(t.TempDir(), "db.kdbx"), []byte("test master"))
			if err != nil {
				t.Fatal(err)
			}
			st.SetSecretBackend(v)
			svc := app.New(config.Pack{ID: "fixture", Root: root, ProfileRoot: filepath.Join(root, "environments"), Catalog: []catalog.Package{p}}.LegacySource(), st, app.Options{Runtime: &integratedRuntime{store: st}})
			ref := config.InstanceRef{PackID: "fixture", CapabilityID: "eve", Name: "ota"}
			ctx := context.Background()
			if err := svc.CreateInstance(ctx, ref); err != nil {
				t.Fatal(err)
			}
			want := []string{"alpha", "a\"b", `c\d`, "line\nbreak", "こんにちは 🌍", "", "alpha"}
			scalar := `["literal"]`
			inputs := map[string]any{"passwords": want, "scalar": scalar}
			if version == "2" {
				inputs["numbers"] = []int64{7, 9007199254740993, 7}
				inputs["flags"] = []bool{true, false, true}
				inputs["text"] = scalar
			}
			if err := svc.UISaveInputs(ctx, viewmodel.SetupInstallRequest{SetupRequest: viewmodel.SetupRequest{Ref: ref}, Inputs: inputs}); err != nil {
				t.Fatalf("save: %v", err)
			}
			fields, err := v.EntryFields([]string{"eve", "target", "ota"})
			if err != nil {
				t.Fatal(err)
			}
			if fields["passwords"] != `["alpha","a\"b","c\\d","line\nbreak","こんにちは 🌍","","alpha"]` || fields["scalar"] != scalar {
				t.Fatalf("wrong fields: %#v", fields)
			}
			preview, err := svc.UISetupPreview(ctx, viewmodel.SetupRequest{Ref: ref})
			if err != nil {
				t.Fatalf("reload: %v", err)
			}
			for _, input := range preview.Inputs {
				if input.Definition.Name == "passwords" && (!input.SecretSaved || !reflect.DeepEqual(input.Value, want)) {
					t.Fatalf("secret list did not round-trip: %#v", input.Value)
				}
				if input.Definition.Name == "scalar" && input.Value != scalar {
					t.Fatalf("scalar did not round-trip: %#v", input.Value)
				}
			}
			if version == "2" {
				got := map[string]any{}
				for _, input := range preview.Inputs {
					got[input.Definition.Name] = input.Value
				}
				for _, name := range []string{"numbers", "flags", "text"} {
					if !reflect.DeepEqual(got[name], inputs[name]) {
						t.Fatalf("%s did not round-trip: %#v", name, got[name])
					}
				}
			}
		})
	}
}

func TestVaultMigrationLists(t *testing.T) {
	root := t.TempDir()
	capabilityDir := t.TempDir()
	manifest := `schema_version = 1
id = "eve"
name = "Eve"
[skill]
name = "eve"
[[inputs]]
name = "list"
type = "secret"
multiple = true
[[inputs]]
name = "scalar"
type = "secret"
`
	if err := os.WriteFile(filepath.Join(capabilityDir, "package.toml"), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(capabilityDir, "SKILL.md"), []byte("# Eve\n"), 0600); err != nil {
		t.Fatal(err)
	}
	pkg, err := catalog.Load(capabilityDir)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "db.kdbx")
	master := "isolated fixture"
	v, err := vault.Open(path, []byte(master))
	if err != nil {
		t.Fatal(err)
	}
	st, err := state.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	key := state.LegacyIdentityKey{Source: "fixture", Package: "eve", Target: "ota"}
	writeLegacyVaultInstances(t, root, key)
	old, _ := json.Marshal(map[string]any{"version": 1, "values": map[string]any{"list": []string{"a", "a\"b", `c\d`, "line\nbreak", "こんにちは 🌍", "", "a"}, "numbers": []int64{9007199254740993, 7}, "flags": []bool{true, false}, "scalar": `["literal"]`}})
	if err := v.Put(key.ID(), "aact-private-inputs-v1", old); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "run", "./main/cmd/aact-vault-migrate", "--state-root", root, "--vault", path)
	cmd.Dir, _ = filepath.Abs("../..")
	cmd.Stdin = strings.NewReader(master + "\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("migration: %v: %s", err, out)
	}
	fields, err := v.EntryFields([]string{"eve", "target", "ota"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(fields, map[string]any{"list": `["a","a\"b","c\\d","line\nbreak","こんにちは 🌍","","a"]`, "numbers": `[9007199254740993,7]`, "flags": `[true,false]`, "scalar": `["literal"]`}) {
		t.Fatalf("fields: %#v", fields)
	}
	if _, found, err := v.Get(key.ID(), "aact-private-inputs-v1"); err != nil || found {
		t.Fatalf("old record remains after migration: found=%v err=%v", found, err)
	}
	if err := st.MigrateIdentities(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	st.SetSecretBackend(v)
	svc := app.New(config.Pack{ID: "fixture", Root: capabilityDir, ProfileRoot: filepath.Join(capabilityDir, "environments"), Catalog: []catalog.Package{pkg}}.LegacySource(), st, app.Options{Runtime: &integratedRuntime{store: st}})
	ref := config.InstanceRef{PackID: "fixture", CapabilityID: "eve", Name: "ota"}
	preview, err := svc.UISetupPreview(context.Background(), viewmodel.SetupRequest{Ref: ref})
	if err != nil {
		t.Fatalf("reload migrated inputs: %v", err)
	}
	want := []string{"a", "a\"b", `c\d`, "line\nbreak", "こんにちは 🌍", "", "a"}
	got := map[string]any{}
	for _, input := range preview.Inputs {
		got[input.Definition.Name] = input.Value
	}
	if !reflect.DeepEqual(got["list"], want) || got["scalar"] != `["literal"]` {
		t.Fatalf("migrated inputs did not reload with their declared types: %#v", got)
	}
}
