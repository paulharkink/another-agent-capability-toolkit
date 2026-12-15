# Capability manifest version 2

The [version 2 JSON Schema](../schemas/capability-v2.schema.json) describes the structure and fields of `package.toml`. This reference explains how AACT interprets the version 2 additions. The [version 1 reference](capability-manifest-v1.md) covers common fields, generators, installation and the Pack configuration flow. The Pack's own `aact.toml` is a separate format. AACT checks relationships and resolved values in addition to the structural schema.

## Instance and target inputs

Declare instance inputs under `[[instance.inputs]]`, target inputs under `[[target.inputs]]`, and requested shared target inputs under `[[target.shared.inputs]]`. A capability defaults to one instance per target, with an explicit shared-instance mapping available for capabilities such as Polyrepo. A profile selects targets. For a shared-instance capability, the user explicitly creates its instance; its name is the capability ID.

The interpreter also accepts root-level `[[inputs]]` and `[[shared.inputs]]`; these are unscoped declarations. The explicit sections above distinguish instance and target settings.

For example, the following complete manifest declares one skill and one instance shared by multiple targets. Place a `SKILL.md` beside the manifest. The instance is explicitly created and is named `example`, the capability ID. A Pack can predefine targets, and users can add targets themselves.

```toml
schema_version = 2
id = "example"
name = "Example service"

[instances]
mapping = "shared"

[targets]
reserved_names = ["local"]

[skill]
name = "example"

[[instance.inputs]]
name = "port"
type = "integer"
label = "Local port"
default = 8765

[[instance.inputs]]
name = "local_token"
type = "secret"
label = "Local token"

[[target.inputs]]
name = "address"
type = "string"
label = "Remote address"

[[target.inputs]]
name = "personal_token"
type = "secret"
label = "Personal token"

[[target.shared.inputs]]
name = "cluster_username"
type = "string"
label = "Cluster username"
vault_path = "clusters/${target}/username"

[[target.shared.inputs]]
name = "cluster_password"
type = "secret"
label = "Cluster password"
vault_path = "clusters/${target}/password"
```

For an instance `example` and target `ota`, the ordinary `port` and `address` values use ordinary configuration storage. The secrets without explicit paths default to `example/instance/example/local_token` and `example/target/ota/personal_token` respectively. The two requested shared paths are `shared/clusters/ota/username` and `shared/clusters/ota/password`: they refer to fields `username` and `password` of the same entry `shared/clusters/ota`. If access is denied, the respective private paths are `example/clusters/ota/username` and `example/clusters/ota/password`.

`[targets] reserved_names` optionally reserves exact target names for this Capability. AACT rejects a reserved name when a user creates a target and reports an error if a Pack-defined or existing target has that name when starting a shared runtime. It does not reserve the name for other Capabilities.

## Vault-backed inputs

Paths declared by a Capability are relative to the capability-private namespace or the shared namespace selected by the declaration; a Capability cannot choose another Capability's private namespace. The last component of a path names a KeePass field, with preceding components naming the entry. Secret inputs without explicit paths default to `<capability>/instance/<instance>/<input>` or `<capability>/target/<target>/<input>` according to their scope. Ordinary non-secret inputs without an explicit Vault path retain ordinary configuration storage.

Shared inputs request access; the user can approve or deny the requested shared entry. Denied inputs resolve to the capability-private location. Approval is per KeePass entry, so choices for fields in the same entry are linked. If the requested shared path changes, access returns to the disabled default. Actual paths and approval are recorded in instance configuration; the Capability TOML is a template, not the runtime grant.

The `vault_path` value omits the capability or `shared` namespace. It contains slash-separated entry components followed by a field name; for a target input, `${target}` resolves to that target's name. At least an entry and a field are required. Empty components, `.` and `..`, backslashes, NUL characters, and the field name `Title` are rejected. Two capabilities can request the same shared entry and field by declaring the same relative shared path. A Capability cannot declare another Capability's private namespace: AACT supplies the private namespace itself. Shared access is disabled until the user enables it; its approval grants the entry, including its fields, rather than only an individual field.

A [Capability Pack](capability-packs.md#vault-paths-for-pack-targets) can
request sharing or choose a private Vault path for a declared input on one
of its targets. This uses the same approval and resolved references as a
shared request in the Capability manifest.

## Generator-backed tables

The agreed behavior is an explicit scan action using the existing generator and current form inputs; a table combines discovered rows with saved editable values; and Save persists changes and updates the skill using the scan result already shown. A hidden repository remains configurable in AACT but is omitted from the generated map. Notes and Hide choices survive rediscovery and are associated with the repository on that machine, not a particular worktree.

The schema declares `[[ui.actions]]`, `[[ui.tables]]`, and
`[[ui.tables.columns]]`. A section references its tables and actions by ID.
An action of type `run_generator` runs the capability's generator. An action of
type `save` with `publish_skill = true` and `generator_result = "current"`
saves the current edits and updates the skill from the displayed result.

For example, the following declarations attach the existing generator and a
repository table to a section. The generator returns a `repositories` array in
its JSON result; each row needs the `host` and `name` key fields. AACT uses
those fields together to match the user's edits after another scan.

```toml
[[ui.actions]]
id = "scan"
label = "Scan repositories"
type = "run_generator"
# skill = "repo-map" # Required when the capability declares multiple skills.

[[ui.actions]]
id = "save"
label = "Save"
type = "save"
# skill = "repo-map" # The same skill as the scan action.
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
fields = ["scan_roots", "hosts"]
tables = ["repositories"]
actions = ["scan", "save"]
```

`fields` references inputs declared elsewhere in the capability manifest. Scan
uses the current form draft and does not save it. Each row key must be present
and unique; editable columns may not also be key fields. AACT stores editable
values in the instance configuration, including values for rows absent from a
later scan. Open the row editor to change a value; its Done action changes the
draft, while the section's Save action persists it. The displayed scan result
is retained while the workspace is open; after reopening, scan again to
populate the table before saving it.

A section with tables or actions and no fields appears as its own section in
the instance workspace. When a capability declares multiple skills, the Scan
and Save actions must name the skill using `skill`. The two actions must name
the same skill so Save can publish the result shown by that section's scan.
For a single skill, the name may be omitted.

Templates receive the scanned rows, including their editable values, as
`generated`. A template can use Mustache's inverted section `{{^hidden}}` to
omit hidden rows. For text displayed in a Markdown table cell, version 2
provides a renderer helper:

```mustache
{{#context.markdown_table_cell}}{{{note}}}{{/context.markdown_table_cell}}
```

The helper HTML-escapes text, replaces `|` with `&#124;`, and renders line
breaks as `<br>`. It affects the generated output, not the saved input value.
It is a section helper; use the raw Mustache tag `{{{note}}}` inside it to avoid
escaping the value twice.

## Skill readers

An MCP can read a skill produced by another capability in the same Pack:

```toml
[[mcp.skill_readers]]
capability = "git-repo-map"
skill = "git-repo-map"
destination = "/run/aact-readers/git-repo-map"
```

`capability` is the Pack-local capability ID, `skill` is the name declared by
that capability, and `destination` is an absolute container directory. AACT
mounts the saved skill there read-only, including `SKILL.md` and any other skill
files. The producer must have exactly one configured instance and a saved skill
artifact. For a shared instance, its targets remain part of the one instance.

Save the producing capability before starting the reader. A generator-backed
skill uses the displayed scan result saved by the producer; starting the reader
does not run a generator. The saved artifact is independent of agent access,
so the producer need not be installed into an agent. Saving an updated producer
updates its reader directory without restarting the consumer. Removing or
resetting the producer clears its saved reader contents. If the producer is
missing, ambiguous, or has not been saved, starting the consumer reports an
error rather than choosing an instance or producing new data.

## Version 1 compatibility

Version 1 manifests must retain their version 1 interpretation where version 2 changes existing behavior. The schemas describe structure; version-specific runtime behavior and its verification remain the interpreter's responsibility.
