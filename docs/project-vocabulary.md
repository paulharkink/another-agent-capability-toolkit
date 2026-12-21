# Project vocabulary

Use these terms consistently in user-facing documentation, designs, and code
comments. The distinctions below reflect the agreed AACT model.

## Capability

A reusable catalog definition that AACT can install or configure. A catalog
entry identifies a Capability; it is not one configured copy of that
Capability.

## Target

A configured destination for a Capability. Each target has its own inputs and
credentials. A target can be a member of zero, one, or multiple Profiles.

## Capability Instance

A managed instance of a Capability, including its runtime where applicable.
By default, each target has its own instance. A Capability can instead declare
that all its targets share one instance. Targets do not belong to multiple
instances of the same Capability.

A Capability Instance has a stable name and identity within its owning AACT
installation. Its Docker containers carry that identity, the MCP definition
name and, where applicable, the target name. The owner can allow other AACT
installations using the same Docker engine to register the instance's MCPs with
their agents. Runtime management remains with the owner.

## Profile

A separately managed grouping of targets. A Profile can group targets from
different Capabilities. Membership refers to existing targets; it does not
copy their configuration or credentials.

Capability Packs may supply initial Profiles and memberships. Users may also
create Profiles and manage their memberships.

## Capability Pack

A project-provided catalog and configuration source for AACT. A Pack can supply
Capability definitions and initial Profile groupings.

## Environment

Environment is not the term for a grouping of targets. Do not use
it as a synonym for Profile or as a separate selectable grouping in the agreed
model. Older documentation and configuration interfaces may still use
“environment” for target configuration; make that legacy or configuration
context explicit when referring to it.

## Historical use of “Profile”

Some older AACT design documents and compatibility names use “profile” for a
single Capability's configuration. That usage predates the agreed distinction:
use **target** for one set of Capability configuration, **Capability Instance**
for its runtime, and **Profile** for a grouping of targets. When changing a legacy schema, command, or stored
field, preserve compatibility unless a separate change explicitly addresses
the migration.
