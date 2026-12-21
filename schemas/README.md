# Capability manifest schemas

These JSON Schemas describe the structure of Capability `package.toml` files.
They are separate from the Capability Pack `aact.toml` format.

- `capability-v1.schema.json` describes the existing version 1 capability manifest.
- `capability-v2.schema.json` describes the version 2 instance/target and Vault
  declarations and the generator-backed table UI.

The [version 1 author reference](../docs/capability-manifest-v1.md) explains
the manifest fields and the surrounding configuration and generator behavior.
The [version 2 working reference](../docs/capability-manifest-v2.md) records the
decisions and identifies functionality that still needs a finished contract.

A TOML editor or validator that supports JSON Schema Draft 7 can use the
appropriate file to check manifest fields and types. Each AACT release publishes
both schema files as individual GitHub Release assets, separately from the AACT
archives. A pipeline can download the desired file by a pinned AACT release tag:

```sh
curl -fL -o capability-v1.schema.json \
  "https://github.com/paulharkink/another-agent-capability-toolkit/releases/download/${AACT_RELEASE_TAG}/capability-v1.schema.json"
```

For example, Tombi can associate the downloaded schema with capability files in
its configuration and validate them with `tombi lint packages/*/package.toml`.
Choose the v1 or v2 schema matching each manifest's `schema_version`.

The schemas allow expression strings where a manifest value may be evaluated by
AACT. They validate structure, not the result of evaluating an expression or all
cross-field requirements: AACT still performs semantic validation, including
input references, path safety and runtime-specific constraints. A successful
schema check therefore does not guarantee that AACT will accept or execute a
manifest. Version 1 behavior and version-specific interpretation remain AACT's
responsibility; these files alone do not implement a compatibility mode.
