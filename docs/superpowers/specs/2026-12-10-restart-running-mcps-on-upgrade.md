# Restart running MCP instances on upgrade

## Goal

When AACT is upgraded, update every locally owned MCP instance that was running before the upgrade to the installed release's container image. Preserve saved configuration, secrets, registrations, and persistent state. Leave stopped, foreign, and externally hosted instances untouched.

## Approaches

1. Restart Docker containers directly. This preserves their old image and settings, so it cannot deliver the requested update.
2. Reuse AACT's existing instance stop and start operations after installation. These resolve the updated Capability Pack and image while reusing saved inputs and ownership safeguards. This is the proposed approach.

## Behavior

Capture the locally owned running MCP instances before changing the installation. After the new release and its daemon are running, use the new release's AACT runtime to replace each captured instance, using its saved Capability Pack, instance and MCP definition. Retain the previous container until the replacement starts, and restore it if replacement fails. Reuse the vault unlock already obtained for the upgrade without placing credentials in arguments, environment variables, or persistent files. Process all captured instances, report successes and failures individually, and signal incomplete upgrades without hiding that the AACT installation succeeded. Instances that are stopped, externally hosted, no longer locally owned, or not present at replacement time must not be started or taken over. Serialize concurrent upgrades through the runtime-replacement stage.

Cover both the version command and the supported shell and PowerShell installer lifecycle; do not make a Docker restart masquerade as an image update. Where the old installed version controls its own upgrade, it cannot execute code it does not yet have; document and test the first-upgrade limitation and the installer path that can use the staged new release's lifecycle controller.

## Image cleanup

Do not prune Docker globally. Removing an image is optional and may affect stopped containers, retained release rollback paths, or images shared by other applications. Leave cleanup out unless it can be scoped to superseded AACT image references with Docker confirming that no containers use them.

## Verification

Exercise the public upgrade boundary with isolated installations, separate Capability Packs and a mix of running, stopped and foreign instances. Verify actual post-upgrade image and instance state, persisted inputs and credentials, failure reporting, vault handling, and cleanup of test resources. Include no-daemon and inaccessible-Pack failure cases and both installer entry points where supported.

## TUI

Show the running AACT version on the top title line. Indicate loading during pre-TUI startup as well as while the initial capability and instance information is loading, rather than suggesting that the catalog is empty. Once loading finishes, show the normal populated or empty state.
