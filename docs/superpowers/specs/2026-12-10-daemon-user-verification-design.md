# AACT daemon-mediated user verification

**Status:** Draft for maintainer review. No implementation or protocol is approved by this document alone.

## Purpose

Let participating MCP servers require the user to verify an individual operation through the operating system on a machine they use. Verification is enforced by MCP and AACT code, rather than relying on an agent to follow instructions. A verification request includes a description of the operation the user is being asked to approve.

Cluster Inspector is the first integration and a requirement of the initial delivery. Its wrapper invokes native `oc` for OpenShift and native `kubectl` for Kubernetes, including write operations. Every invocation through the wrapper requires approval for that invocation. The dedicated read-only tools remain available without approval. Kubernetes RBAC continues to govern what the configured cluster identity can do.

Cluster Inspector launches the command only after its authenticated AACT daemon returns a valid ACK for that exact invocation. A pending request keeps the command waiting. If approval ends or cannot be obtained, Cluster Inspector refuses the invocation and returns the reason. This includes no configured helper, all helpers unavailable, explicit denial, cancellation, and errors that leave the MCP without a valid approval.

The wrapper rejects commands whose full arguments and target cannot fit in the approval description. It returns the command output and exit status. Live output from a running command is in scope, with delivery through the MCP client to be verified. Interactive terminal input is unimplemented in the first version. Interactive flags and commands go through the ordinary invocation path without a special filter.

The MCP tool descriptions must direct agents to use a dedicated read-only tool whenever it can complete the task. The native command wrapper's description must identify it as an escalation that prompts the user for approval on every call, including reads, and say that interactive terminal input is unimplemented.

Each AACT installation manages its own pairings and can use multiple helpers. A helper can pair independently with multiple daemons. AACT installations do not need to know about one another.

## Cluster Inspector command input and credentials

The command wrapper accepts `cli` (`oc` or `kubectl`), a canonical built-in `subcommand`, and an array of string `args`. The wrapper validates the subcommand separately from the arguments and launches the chosen binary directly with `[subcommand, ...args]`, without a shell. Callers put flags, including global flags, in `args` after the subcommand. The approval binds the selected binary, subcommand, and exact arguments. The wrapper rejects `login` and `logout` before launch and directs callers to AACT for session management.

For AACT-managed instances, the vault holds the managed kubeconfig. The trusted authentication path validates imported material and writes or refreshes the managed kubeconfig in the vault after successful authentication. Any temporary writable kubeconfig needed during login lives in memory and is available only to the authentication path. Inspector supplies both its read-only tools and the approved command wrapper with a read-only, memory-backed runtime kubeconfig sourced from the vault. The plaintext managed kubeconfig does not persist in `/state` or another disk-backed directory. The CLI has no vault access for the kubeconfig or login secrets.

The read-only runtime file protects Inspector's configuration from changes made through the command wrapper. Rejecting the login and logout subcommands reserves those entry points for AACT. Cluster permissions still govern server-side operations, including token revocation, and credentials readable by the CLI remain usable for the lifetime and scope granted by the cluster.

## Agreed direction

- AACT's daemon owns helper configuration, pairing and trust, request coordination, and result verification. The MCP talks to its AACT daemon; it does not manage helper endpoints or keys.
- Reuse the existing authenticated MCP-to-AACT handoff and daemon infrastructure. The MCP requests verification through the daemon API, and the MCP's own code enforces the decision.
- Every AACT-managed MCP receives a daemon token through the existing handoff. Any authenticated managed MCP can request verification. Its vault access remains governed by the existing scopes.
- AACT can launch the local native helper automatically. Users can also launch a helper independently for remote pairing. Each helper uses the OS verification mechanism available on its machine.
- AACT uses the native OS prompt for verification. A user can use Immurok's password-entry feature when that prompt asks for a password. Immurok handles password entry independently of AACT. On macOS, the helper requests `deviceOwnerAuthentication` and macOS selects the available method, including Touch ID or password.
- Helpers communicate with the daemon using HTTP; HTTPS may be used. The application protocol signs messages so helper identity and message integrity do not depend on transport encryption. Standard proxy configuration must be possible. Plain HTTP does not keep request descriptions private from the network or proxy.
- Establish trust through a one-time user-confirmed pairing, without requiring the user to paste keys into Capability Instance inputs. Each participant uses its own software-generated key pair, stored in user-protected local storage. Pairing is independent for every daemon–helper combination.
- A daemon sends a request to all its configured paired helpers concurrently. The first valid affirmative or explicit negative decision wins. It cancels the other pending prompts and ignores late answers.
- Helpers and addresses can come online or change while an MCP is running. The daemon resolves its current configuration for each new request; clients do not need to be rebuilt or restarted merely because a helper or its address changes.

## Components and trust

```text
MCP server ── authenticated AACT handoff ──> AACT daemon
                                                │
                                    signed HTTP requests
                                   ┌────────────┴────────────┐
                                   ▼                         ▼
                          local helper: Mac         local helper: Windows
                          OS verification           OS verification
```

A helper's identity and pairings persist across helper restarts. The helper keeps a separately revocable authorization for each daemon. The daemon stores its own helper identities, addresses and trust. AACT installations never exchange configuration directly as part of this design.

The helper signs responses with its own private key; the daemon verifies them against its paired public key before accepting a decision. Daemon requests and cancellations are likewise signed and checked against a paired daemon identity. Keys are not baked into MCP images, and the project's release-signing private key is not embedded in a helper. Signing makes messages tamper-evident and authenticates a paired key; it does not make HTTP confidential.

The project can sign or attest its distributed helper binaries so users can verify where they came from. A signed binary alone does not establish a remote instance's identity. Pairing establishes which running helper a particular daemon trusts.

Protect pairing and private-key storage from unauthorized modification using appropriate existing platform and AACT facilities. This design does not require Secure Enclave, TPM, OS code attestation, a public-key infrastructure, or a shared secret embedded in a release. Exact storage and distribution mechanisms remain implementation decisions subject to review.

## Pairing and management

### Local pairing

Each local daemon prompts for OS authentication once, at first startup, to authorize its pairing. Subsequent daemon starts reuse the pairing. Windows AACT and WSL AACT reuse the same Windows helper when it is running and pair their daemon identities independently. The local bootstrap uses the installed Windows executable to authenticate the running helper and exchange public keys. The daemon uses the paired key to verify later replies.

The Linux AACT build detects WSL at runtime. In WSL it reuses an existing Windows helper or installs and launches it if needed. Installing AACT in WSL is sufficient. Native Linux desktop authentication is best-effort. Report the helper as unavailable when the desktop has no usable authentication mechanism.

### Remote pairing

For a remote helper:

1. Start the helper on the user's machine and make its HTTP address reachable from the AACT daemon.
2. In that AACT installation, add the helper's address and initiate pairing.
3. Display a short confirmation code on both sides, derived from the same pairing exchange and the identities being paired. The user confirms they match before either participant persists trust.
4. Store the daemon and helper public identities and a user-friendly label. No private key leaves the participant that generated it.
5. The user can later update an address without silently replacing the paired identity, and can remove a pairing independently from either side. An unexpected changed key is an identity mismatch, not a successful reconnection.

The pairing exchange must bind both identities, be time-limited, resist replay, and limit attempts at guessing or substituting the displayed confirmation code. The exact code format, validity period and user interface are to be designed and security-reviewed, not inferred from this sketch. A user's confirmation is not inferred from a timeout.

AACT configuration and status should distinguish not configured, reachable, unreachable, and identity mismatch. The helper must be startable independently of any one daemon. A daemon can retain a pairing while its helper is offline. The helper maintains its own list of authorized daemon identities and labels so pairing with a second daemon neither overwrites nor grants access to the first.

## Verification lifecycle

1. A participating MCP submits a request to the daemon with a concise, accurate description of the operation, and waits for a decision. The daemon derives the requesting Capability Instance identity from the authenticated handoff rather than trusting a caller-supplied identity.
2. The daemon snapshots the current configured helper targets and creates a unique request ID and request digest. It sends the same authenticated request concurrently to the paired helpers.
3. Each reachable helper verifies the request and adds it to its own queue. It displays one OS prompt at a time across all paired daemons and MCPs. Each prompt identifies the requesting daemon, the requesting MCP or Capability Instance, and the operation. The OS may select an available method such as a password or biometrics.
4. Successful OS authentication yields **ACK**. Explicit user cancellation in the native prompt yields **NACK**. Failed credentials, OS or helper errors, and retractions are separate outcomes. On a valid signed ACK or NACK, the daemon atomically settles the request and retracts the other prompts for the same request. ACK permits the waiting MCP to proceed. NACK tells it to stop. The daemon ignores later or duplicate decisions.
5. If some paired helpers are offline, reachable helpers can still answer. If no helper is configured, or if all paired helpers are unreachable, the daemon returns `unavailable` once it establishes that result. This ends the request. The MCP owns enforcement and should treat `unavailable` as denied for the protected operation. It can submit a fresh request after a helper comes online. A user’s explicit NACK, a failed credential check, and a request timeout remain distinguishable outcomes.
6. During a pending request, the daemon reports each participating helper disconnect to the requesting MCP. The update identifies the disconnected helper and any remaining connected helpers so the MCP can tell the user where to look. The request stays pending while another participating helper remains connected. If the last participating helper disconnects, the daemon reports the disconnect and settles the request as cancelled.
7. An MCP-to-AACT connection failure leaves the approval request resumable. The request can settle while the MCP is disconnected. The same authenticated caller can resume waiting or retrieve the settled result when it reconnects, and gets any missed helper-disconnect updates. Resuming uses the original request identity and keeps existing prompts and queue entries. If a daemon restart loses the request or its result, the MCP can ask for approval again with a fresh request.
8. If the MCP explicitly withdraws its request, the daemon ends it and cancels it at every helper. Each helper removes a queued request before display or retracts its active prompt, then continues with the next pending request. The same rule applies when another helper settles the request.

For simultaneous ACK and NACK, the first valid decision committed by the daemon wins; network arrival order, rather than wall-clock ordering across machines, defines this. A helper that has completed a request must not accept later cancellation as a new decision. Concurrent requests from different daemons or MCPs need distinct request identities and isolated cancellation.

An unavailable helper must not be interpreted as a negative decision, and an invalid signature, request mismatch, stale result or unknown identity must never become an ACK. Repeated or replayed requests and decisions must not produce new approvals. The daemon imposes no deadline on a pending native prompt while helpers remain connected. Signed messages and connectivity leases have finite lifetimes independent of the prompt. Individual OS backends can impose their own limits.

## Protocol requirements

The precise endpoints, serialization, signature scheme and version negotiation are not yet selected. A standard, reviewed message-signing format and existing libraries should be preferred over a bespoke cryptographic scheme. The protocol must allow:

- A versioned request containing request ID, authenticated daemon identity, authenticated MCP/Capability Instance identity, operation description, creation/expiry information and a digest over the operation to be approved.
- A signed response binding the helper identity, request ID, request digest, decision and expiry. Verification must use the key paired to that helper; a self-declared key is insufficient.
- An authenticated, request-specific cancellation that cannot cancel a different daemon's or MCP's request.
- Explicit ACK and NACK, plus distinguishable local failures, cancellation, timeout, unavailability and identity errors. A rejection of OS credentials is distinguishable from deliberate denial.
- HTTP transport compatible with explicitly configured proxies and bounded requests, including cancellation independent of a long-poll connection. HTTPS remains optional for the helper transport, although ordinary TLS validation applies when used.
- Runtime discovery of the daemon's current helper configuration; no per-helper trust data or key changes need to be pushed into a running MCP container.

MCPs call the AACT daemon's versioned HTTP approval API directly using the token from the existing handoff. The API supports submitting a request, receiving status updates, resuming a request, retrieving the decision, and explicitly cancelling. Exact API paths remain open. MCPs can start while helpers are offline and submit a fresh request after a paired helper comes online.

AACT also supplies an optional `/usr/bin/approval "Description of the operation"` command that an MCP author can include in an image or mount into a container. It reads the existing handoff, calls the same daemon API, resumes the request after a connection drop, and returns the decision to the MCP. The argument is display text. AACT leaves execution of the protected operation to the MCP. To support different Linux base images, use the existing handoff binary's static build approach for the supported container architectures. The command should run without a shell, a shared C library, or a separately installed HTTP client.

## OS interaction and evidence

The helper displays the operation supplied by the MCP. The short native macOS and Windows dialogs accept caller-supplied reason text; their rendering and length limits need testing before assuming a complete long description will be visible. It may be necessary to show more detail in the helper's own window. The user has accepted native prompt text as sufficient for the present discussion; a richer interface is not yet a requirement.

- **macOS:** A local Swift proof of concept called `LocalAuthentication` and received a successful verification. An HTTP helper was called from a local Docker container, from work WSL through an SSH reverse forward, and directly over TLS/TCP from work WSL. The direct test used SSH to launch/configure the WSL test, not to carry the authentication request. `LAContext.invalidate()` produced the app-cancel result, and the user confirmed the prompt disappeared.
- **Windows:** A Windows-side proof of concept used the native credential dialog and local security authority to validate the credential and compare the resulting account to the current user. A Docker client received a denial for an incorrect password and verified for a correct one. The credential buffer was not sent to the container. A separate prompt process was terminated; the user confirmed its dialog disappeared. This does not yet verify cancellation during credential validation, and killing a process is not a documented cancellation API for the dialog.
- **Explicit cancellation:** The user cancelled the macOS password and Touch ID prompts, both returning `userCancel`. The user cancelled the Windows credentials prompt, which returned `ERROR_CANCELLED`.
- **Local Windows/WSL pairing:** A test build of the WSL daemon paired to an already-running Windows helper after one native credential prompt. The restarted WSL daemon reused that pairing and verified a signed reply over HTTP. The launcher rejected an unrelated process occupying the test pipe. The test did not cover a Windows helper restart or simultaneous startup.
- These were throwaway experiments. Native Linux desktop authentication has no live test environment for the initial delivery. Document which backends were verified.

## Existing AACT integration

The daemon already has a service host and authenticated client identity. AACT uses the same container handoff to supply the daemon address, certificate, and per-container token through a private tmpfs file for every MCP it manages. The verification endpoint accepts these authenticated callers without a Capability opt-in. The vault applies its existing access rules. Containers with no vault entitlement receive no vault access.

The existing handoff and some APIs are vault-specific. Any changes to those contracts or Capability Pack declarations require design review and compatibility analysis. The owning AACT installation manages the helper list and signing keys.

## Alternatives considered

1. **Each MCP client connects to helpers itself.** This makes every MCP responsible for helper addresses, trust, retries and multi-helper cancellation. The discussed direction instead centralizes those concerns in AACT's daemon.
2. **Signed project helper with a shared embedded private key.** Project signing can establish release provenance, but a private key embedded in a distributed binary can be extracted and used by another program. It cannot provide the requested helper identity guarantee.
3. **Per-instance pairing through the daemon.** The agreed direction uses independently generated keys, one-time confirmation and signed application messages over HTTP(S). It keeps helper configuration out of MCPs and supports multiple daemons and helpers without sharing AACT state. Platform hardware-backed keys or remote attestation are not prerequisites.

## Verification before implementation is considered complete

- Exercise successful verification and explicit denial through observable MCP/daemon/helper boundaries, including incorrect credentials and cancellation without treating them as ACK.
- Verify both helpers receive a request and the first signed ACK or NACK cancels the other prompt; exercise races, late and duplicate responses, timeout and disconnect.
- Submit overlapping requests from two daemons to one helper. Verify only one prompt is visible at a time and that a queued request settled elsewhere is removed before display.
- Verify that an all-offline request returns `unavailable`. Starting a helper afterward should produce no prompt until a fresh request arrives. Also exercise partially reachable helpers and address updates while the MCP is running.
- Disconnect one of two helpers during a pending request. Verify the MCP receives a status update identifying the remaining helper and that the remaining helper can still answer. In a separate request, disconnect both and verify the MCP receives the final disconnect and cancellation.
- Drop the MCP connection during a pending request. Verify the same caller can resume without a duplicate prompt and gets any missed helper-disconnect updates. Settle a request while the MCP is disconnected and verify the caller can retrieve its result on reconnect.
- Exercise pairing, confirmation mismatch and timeout, two independent daemons paired to one helper, revocation of one pairing, identity replacement, replay and invalid signatures. Verify the helper identifies the requesting daemon and requests do not cancel each other.
- Verify local pairing from Windows and WSL, including first startup from WSL with the helper absent, reuse of a running helper, and no new prompt when the same daemon restarts.
- Verify that managed MCPs with and without existing vault access receive daemon tokens and can request verification. Verify each retains its existing vault access. Use isolated state and synthetic identities. Test an HTTP proxy and optional HTTPS.
- Verify the optional approval command against the daemon from glibc-based, musl-based, and shell-free Linux images on the supported container architectures.
- Verify through Cluster Inspector's MCP interface on isolated OpenShift and Kubernetes targets that every invocation through the command wrapper requires approval, including reads, and that dedicated read-only tools work without a prompt. Verify that an approved write reaches the target and that Kubernetes can still reject it under RBAC. Verify that the command never starts when no helper is configured, all helpers are offline, or the approval ends without a valid ACK.
- Verify through the same interface that arguments and global flags reach the chosen CLI, and that `login` and `logout` are rejected before launch. Verify that login and import store managed credentials in the vault, leave no plaintext kubeconfig in persistent state, and expose a read-only runtime file. Verify that an approved invocation cannot modify the kubeconfig later used by a prompt-free read, and that trusted credential refresh still works.
- Verify that the MCP client can receive output from a long-running command before it exits.
- Validate real OS interactions on macOS and Windows, including actual displayed text and retraction, and document platform/session limitations. Do not treat simulated OS verification as proof of a real prompt.

## Questions for review

What pairing and key-recovery UX should replace a lost device or key? The first version uses explicit removal and re-pairing when a key changes.
