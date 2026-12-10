# Approving managed MCP operations

AACT can ask you to verify an MCP operation using macOS LocalAuthentication, the Windows credential dialog, or a supported Linux desktop authentication agent. On Windows and macOS, AACT launches or reuses the native helper and asks you to verify its pairing the first time. Windows and WSL can share the same Windows helper with separate daemon pairings. WSL uses a matching Windows release executable, installing the helper executable from the release archive and checking its SHA-256 if necessary. A manually selected native build can be specified with `AACT_APPROVAL_WINDOWS_HELPER` for development.

Use `aact approval status` to see which helpers are paired and reachable. `aact approval local` retries local bootstrap. AACT runs approval on its existing daemon endpoint and uses the existing per-container credential handoff. MCPs with no vault entitlement get no access to vault entries. A helper reports a decision and never returns credentials.

## Use a helper on another machine

On the machine where you want the prompt, start the helper in pairing mode on a reachable address:

```sh
aact approval helper --listen 192.0.2.20:32843 --pair
```

On the machine running AACT, add that address:

```sh
aact approval pair --address http://192.0.2.20:32843
```

Compare the two codes before confirming on both machines. The helper accepts one pairing attempt in pairing mode. Restart it in pairing mode for another daemon or a fresh attempt. Keep the same helper state directory to preserve its identity and existing pairings. If the automatic local helper is already running on that machine, use an unused port and a separate `--helper-state` directory for a standalone helper. Pass `--helper-state DIRECTORY` to `status` or `unpair` to manage that helper's pairings.

Helpers use signed messages over HTTP or HTTPS and can be reached directly over an ordinary IP address or through a configured HTTP proxy. HTTP exposes the operation description to the network. For HTTPS, the helper accepts `--tls-cert` and `--tls-key`, and the daemon validates the certificate normally. With WSL NAT networking, the Windows listener must be reachable over the virtual NIC and allowed by Windows Firewall.

Change a helper address while keeping the existing key with `aact approval address --address URL FINGERPRINT`. Remove a pairing from the daemon with `aact approval unpair FINGERPRINT`. A changed key requires a new pairing.

Linux desktop verification is best effort. See [the polkit configuration](../scripts/approval/README.md).

## Use approval from an MCP

An AACT-managed MCP can use its existing `/run/aact/vault.json` handoff to call the daemon's versioned approval API. For a container program that only needs the outcome, use the matching `dist/helpers/approval-linux-ARCH` from an AACT archive. Include it or mount it at `/usr/bin/approval`:

```sh
/usr/bin/approval "Deploy the queued report to the staging environment"
```

Only exit status 0 permits the operation. Status 2 means the user declined. Statuses 3 through 7 indicate failed verification, unavailability, cancellation, timeout, or identity mismatch, respectively. Status 1 reports a client or protocol error.

The daemon accepts `POST /v1/approvals` with `id`, `description`, and optionally a SHA-256 `digest` of the exact operation. The ID is unpadded base64url for 24 bytes containing the Unix time in seconds as an unsigned, big-endian eight-byte integer followed by 16 random bytes. Reuse that ID if a submission's response is lost. Resume with `GET /v1/approvals/{id}?after=N`, where N is the most recently received revision, and use `DELETE /v1/approvals/{id}` for explicit withdrawal. Only an authenticated ACK bound to the operation permits execution.

## Cluster Inspector

Use dedicated read-only tools for routine inspection. If they cannot complete the task, `run_command` accepts a CLI name, canonical subcommand, and an argument array. It waits for approval before every invocation. It refuses to run when approval cannot be obtained. Commands whose full description does not fit the prompt are rejected before submission. AACT handles login and logout separately. Interactive terminal input is unimplemented. MCP clients that display log notifications can show live output.

AACT-managed kubeconfigs are encrypted in the vault and supplied to each CLI process through a read-only in-memory file. After upgrade, start Cluster Inspector to replace the old container. AACT saves the managed credential in the vault and removes the old plaintext file after the replacement starts successfully. Kubernetes permissions still govern what an approved command can do.
