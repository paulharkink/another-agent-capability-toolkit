# Upgrading AACT

## Migrating Capability Instance identities

When upgrading from 0.9.3, the new release migrates saved instance identities
automatically. It retains configured targets, inputs, resolved Vault references
and existing agent registrations. Existing instances have runtime sharing
enabled to preserve their previous accessibility. Use the instance settings to
disable sharing for a gateway such as Polyrepo whose local configuration must
remain specific to its owning AACT installation.

Windows and WSL installations using the same Docker engine can upgrade
individually. AACT records the exact existing containers during migration and
continues to recognize their owners until each owner replaces its own
containers. Migration creates a recovery journal before modifying the state;
if interrupted, the next invocation resumes it. A migration failure leaves
the error visible and requires resolving the reported conflict before using the
new state format.

## Migrating Vault-backed inputs

AACT stores configured inputs in native KeePass entries. For the upgrade that
introduces this layout, stop the AACT daemon and containers using its Vault
before running the installer. Use the standalone `aact-vault-migrate`
executable from the new release archive to convert the former private-input
records, then install the new AACT build:

```sh
path/to/aact-vault-migrate --state-root /path/to/aact-state --vault /path/to/aact-state/credentials.kdbx
```

It prompts for the Vault master password. Each converted input goes into its
capability's private entry and its configured reference is recorded with that
target. Migration does not create shared entries or approve shared access. If
the tool finds conflicting or unidentifiable old records, it reports the
problem and leaves those records in place.

For Cluster Inspector, the tool also moves the saved `managed-kubeconfig`
record into the `kubeconfig` field on its target entry. The existing
credential is carried over. If you are upgrading from a version that kept
the kubeconfig on disk, Cluster Inspector imports it on the next start.

After upgrading, restart the AACT daemon and the affected containers. Tokens
issued to containers before this change use the previous private-input access
format and cannot read the new entry-backed inputs; restarting the containers
issues replacement tokens with the configured entry access.

## Updating running MCP containers

The current upgrade controller records the locally owned MCP instances that
are running, installs the release, restarts the daemon, and replaces those
instances using the new release and their saved inputs. It leaves stopped,
external and other installations' containers alone. Each result is reported;
if an instance cannot be replaced, AACT reports a failure even though the new
AACT release may already be installed. If the replacement cannot start, AACT
retains and attempts to restore the previous container. If the replacement is
running but a later authentication check or agent-registration refresh fails,
AACT reports that it needs attention. Restore an unavailable Capability Pack
or resolve the reported error, then start the affected instance.
Images are not automatically deleted, because stopped containers or other
applications may still depend on them.

An older installed `aact version upgrade` cannot run the container-update
behavior that is introduced in a later release. For the first update from such
an older controller, use the new release's installer from the install section
of the README; it can delegate lifecycle work to the staged new release. Once
the new version is installed, its `aact version upgrade` includes the container
update. If the Pack location was never saved and cannot be found, AACT reports
the affected instance without stopping it; start that instance from its Pack
directory to make its location available for future updates.
If the installation predates the shared vault, open AACT to create the vault
before starting the affected instances. Installing a historical version that
does not support automatic MCP updates also requires starting them manually.

## Before upgrading from the legacy generic MCP adapter

Older AACT builds could create generic manual MCP registration records. The
current generic adapter installs skills only, so it cannot remove those older
records. Remove them with the older AACT build **before** upgrading:

1. Start the older build using the same AACT state directory.
2. Open **F9 → Agents**, select each generic MCP registration, and choose
   **Remove**. Confirm that the saved URL is the registration you intend to
   remove.
3. Upgrade AACT after the old registrations have been removed.

If you already upgraded, retrieve the previous AACT build for the version you
were running from its official release archive. If that build was a snapshot,
use the CI artifact for the commit that built it. Do not use the current build
for this cleanup. Reinstall the previous build, point it at the same state
directory (use `--state-dir PATH` if needed), remove each generic registration
as above, then upgrade again. Do not edit AACT's state files or replace whole
configuration files manually.

The old remover checks that the saved registration still matches the artifact
it created. If it reports that the artifact changed or belongs to something
else, stop and leave it untouched; do not force removal or overwrite it.

AACT's generic records were manual configuration artifacts under its state
directory; AACT did not add them to an agent's own configuration. If you
separately copied a generated MCP entry into an agent's configuration, remove
that copy through the agent's own settings.
