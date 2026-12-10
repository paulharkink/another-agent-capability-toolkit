package integration_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/pelletier/go-toml/v2"
)

func TestCapabilityManifestSchemas(t *testing.T) {
	root := filepath.Join("..", "..")
	loadSchema := func(name string) *jsonschema.Resolved {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(root, "schemas", name))
		if err != nil {
			t.Fatal(err)
		}
		var schema jsonschema.Schema
		if err := json.Unmarshal(data, &schema); err != nil {
			t.Fatal(err)
		}
		resolved, err := schema.Resolve(nil)
		if err != nil {
			t.Fatal(err)
		}
		return resolved
	}
	parse := func(data []byte) any {
		t.Helper()
		var value map[string]any
		if err := toml.Unmarshal(data, &value); err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		var normalized any
		if err := json.Unmarshal(b, &normalized); err != nil {
			t.Fatal(err)
		}
		return normalized
	}
	v1 := loadSchema("capability-v1.schema.json")
	v2 := loadSchema("capability-v2.schema.json")
	files, err := filepath.Glob(filepath.Join(root, "packages", "*", "package.toml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("find bundled manifests: %v", err)
	}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var version struct {
			SchemaVersion int `toml:"schema_version"`
		}
		if err := toml.Unmarshal(data, &version); err != nil {
			t.Fatal(err)
		}
		var schema *jsonschema.Resolved
		switch version.SchemaVersion {
		case 1:
			schema = v1
		case 2:
			schema = v2
		default:
			t.Errorf("%s has unsupported schema version %d", file, version.SchemaVersion)
			continue
		}
		if err := schema.Validate(parse(data)); err != nil {
			t.Errorf("%s: %v", file, err)
		}
	}
	fixture := `schema_version = 2
id = "example"
[targets]
reserved_names = ["local"]
[skill]
name = "example"
[[instance.inputs]]
name = "port"
type = "integer"
default = 8765
[[target.inputs]]
name = "address"
type = "string"
[[target.shared.inputs]]
name = "password"
type = "secret"
vault_path = "hosts/${target}/password"
[[ui.actions]]
id = "scan"
label = "Scan repositories"
type = "run_generator"
skill = "example"
[[ui.actions]]
id = "save"
label = "Save"
type = "save"
skill = "example"
publish_skill = true
generator_result = "current"
[[ui.tables]]
id = "repositories"
rows_from = "generated.repositories"
row_key = ["host", "name"]
[[ui.tables.columns]]
field = "name"
label = "Repository"
editable = false
[[ui.tables.columns]]
field = "note"
label = "Notes"
type = "string"
editable = true
[[ui.tables.columns]]
field = "hidden"
label = "Hide"
type = "boolean"
editable = true
[[ui.sections]]
id = "repositories"
title = "Repositories"
fields = ["address"]
tables = ["repositories"]
actions = ["scan", "save"]
`
	if err := v2.Validate(parse([]byte(fixture))); err != nil {
		t.Fatalf("version 2 fixture: %v", err)
	}
	readerFixture := "schema_version=2\nid='reader'\n[mcp]\nname='reader'\n[[mcp.skill_readers]]\ncapability='producer'\nskill='map'\ndestination='/run/maps/local'\n"
	if err := v2.Validate(parse([]byte(readerFixture))); err != nil {
		t.Fatalf("version 2 skill reader: %v", err)
	}
	for _, tc := range []struct {
		name, document string
		schema         *jsonschema.Resolved
	}{
		{"version 2 is not version 1", fixture, v1},
		{"version 1 rejects unknown fields", "schema_version=1\nid='x'\nunknown=1\n[skill]\nname='x'\n", v1},
		{"version 1 rejects scoped inputs", "schema_version=1\nid='x'\n[skill]\nname='x'\n[[instance.inputs]]\nname='port'\ntype='integer'\n", v1},
		{"version 1 rejects reserved names", "schema_version=1\nid='x'\n[skill]\nname='x'\n[targets]\nreserved_names=['local']\n", v1},
		{"version 2 rejects unknown fields", "schema_version=2\nid='x'\nunknown=1\n[skill]\nname='x'\n", v2},
		{"version 1 rejects skill readers", strings.Replace(readerFixture, "schema_version=2", "schema_version=1", 1), v1},
		{"skill reader requires destination", strings.Replace(readerFixture, "destination='/run/maps/local'\n", "", 1), v2},
		{"version 2 rejects duplicate reserved names", "schema_version=2\nid='x'\n[skill]\nname='x'\n[targets]\nreserved_names=['local','local']\n", v2},
		{"version 2 rejects invalid reserved names", "schema_version=2\nid='x'\n[skill]\nname='x'\n[targets]\nreserved_names=['../local']\n", v2},
		{"version 2 rejects unknown action types", "schema_version=2\nid='x'\n[skill]\nname='x'\n[[ui.actions]]\nid='run'\nlabel='Run'\ntype='unknown'\n", v2},
		{"version 2 rejects unknown editable value types", "schema_version=2\nid='x'\n[skill]\nname='x'\n[[ui.tables]]\nid='items'\nrows_from='generated.items'\nrow_key=['id']\n[[ui.tables.columns]]\nfield='note'\nlabel='Note'\neditable=true\ntype='unknown'\n", v2},
		{"version 2 requires row keys", "schema_version=2\nid='x'\n[skill]\nname='x'\n[[ui.tables]]\nid='items'\nrows_from='generated.items'\nrow_key=[]\n[[ui.tables.columns]]\nfield='note'\nlabel='Note'\neditable=true\ntype='string'\n", v2},
		{"version 2 requires an editable value type", "schema_version=2\nid='x'\n[skill]\nname='x'\n[[ui.tables]]\nid='items'\nrows_from='generated.items'\nrow_key=['id']\n[[ui.tables.columns]]\nfield='note'\nlabel='Note'\neditable=true\n", v2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.schema.Validate(parse([]byte(tc.document))); err == nil {
				t.Fatal("invalid manifest accepted")
			}
		})
	}
}
