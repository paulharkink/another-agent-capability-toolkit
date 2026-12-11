# Restart Running MCP Instances on Upgrade Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Replace locally owned MCP instances that were running before an AACT upgrade with instances using the updated release, retaining their saved configuration and state.

**Architecture:** Snapshot owned running runtime identities before installation; after the installed executable and daemon are available, use the new release's existing AACT instance operations and Pack discovery to replace those identities. Transfer the unlock already obtained by the upgrade through a private stream and report each replacement's outcome.

**Tech Stack:** Go, AACT lifecycle, Docker, cross-platform shell and PowerShell installers.

**Spec:** `docs/superpowers/specs/2026-12-10-restart-running-mcps-on-upgrade.md`

## Global Constraints

- Never alter existing user instances during tests; use isolated AACT state, agent homes, packs, and Docker resources.
- Preserve stopped, externally owned and unobserved instances and persistent state.
- Do not expose vault credentials in command arguments, environment variables, logs, or persistent files.
- Never run a global Docker prune.

## Review Focus

- Multiple Capability Packs and multiple named MCPs: update only the original locally owned running identities.
- Manual vault unlock with no stored OS credential: restart without a second prompt or credential exposure.
- A Pack disappears, is renamed, or is foreign: do not take over a container; report the affected instance and continue others.
- A replacement fails: show both the successful AACT installation and each failed instance; avoid silent loss or success.
- An installer upgrades an old controller: verify the staged controller path and explicitly document the first `aact version upgrade` bootstrap limitation.

## Task 1: Upgrade running MCP instances

**Files:** `main/internal/cli/version_command.go`, `main/internal/cli/installer_lifecycle.go`, supporting app/runtime code as needed, and `test/integration/` public-boundary tests.

- [x] Write a failing isolated upgrade test with at least two Packs, locally owned running and stopped MCPs, and an external or foreign runtime; assert container images and persisted state after upgrade.
- [x] Add failing coverage for a replacement error, inaccessible Pack, and manual vault unlock.
- [x] Capture the running locally owned instances before installation and preserve their identities without changing live runtime state.
- [x] After a successful install and daemon restart, invoke the new release's existing instance operations with an ephemeral private credential handoff; ensure the daemon-manager lock is released before operations.
- [x] Verify each captured runtime is still locally owned and running before replacement; continue independent instances after an error and summarize the result.
- [x] Run focused tests and check the same lifecycle for direct installer invocation, including the first-upgrade limitation.

## Task 2: Documentation and validation

**Files:** `README.md`, relevant installer documentation and tests.

- [x] Document upgrade behavior, failures, the first-upgrade limitation and the intentionally omitted image cleanup.
- [x] Run Go formatting, focused integration tests, the full Go test suite and vet; run race and Docker checks as applicable.
- [x] Review the final diff and prepare the PR title and description around the new implementation.

## Task 3: TUI version and initial loading state

**Files:** `main/internal/tui/`, `test/integration/version_notice_test.go`.

- [x] Add an integration test that checks the rendered version and loading state before the initial load completes and the ordinary empty state afterward.
- [x] Show the running version in the main title and management screens.
- [x] Show an explicit initial capability loading state until the initial load result arrives.
- [x] Verify the focused TUI tests and full suite.
