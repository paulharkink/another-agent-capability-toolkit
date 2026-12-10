"""Run a native Kubernetes client after the AACT daemon approves its exact argv."""

from __future__ import annotations

import asyncio
from base64 import urlsafe_b64encode
import codecs
from hashlib import sha256
from http.client import HTTPException, InvalidURL
import json
import os
from pathlib import Path
import secrets
import signal
import ssl
import time
from typing import Annotated, Literal
import urllib.error
import urllib.request

from anyio import CancelScope, to_thread
from fastmcp import Context, FastMCP
from pydantic import Field, StrictStr

from kube_credentials import VaultInputs


# Canonical public top-level commands of the clients pinned in the Dockerfile.
COMMON = frozenset("""
    annotate api-resources api-versions apply attach auth autoscale cluster-info
    completion config cp create debug delete describe diff edit events exec
    explain expose get help kustomize label logs options patch plugin port-forward
    proxy replace rollout run scale set version wait
""".split())
BUILT_INS = {
    "kubectl": COMMON | frozenset("certificate cordon drain taint top uncordon".split()),
    "oc": COMMON | frozenset("""
        adm cancel-build extract get-token idle image import-image new-app new-build
        new-project observe policy process project projects registry rollback rsh rsync
        secrets start-build status tag whoami
    """.split()),
}
APPROVAL_PATH = "/v1/approvals"
MAX_DESCRIPTION = 240
MAX_SNAPSHOT_BYTES = 1024 * 1024
DENIALS = {
    "nack": "The user declined the approval request.",
    "failed": "The verification helper could not verify the user.",
    "unavailable": "No verification helper is available.",
    "cancelled": "The approval request was cancelled.",
    "timeout": "The approval request timed out.",
    "identity_mismatch": "A verification helper did not match its paired identity.",
}


def _daemon_request(daemon: VaultInputs, method: str, path: str, body: bytes | None = None):
    headers = {"Authorization": "Bearer " + daemon.token}
    if body is not None:
        headers["Content-Type"] = "application/json"
    request = urllib.request.Request(daemon.address + path, data=body, headers=headers, method=method)
    with daemon.opener.open(request, timeout=5) as response:
        if method == "DELETE":
            return None
        data = response.read(MAX_SNAPSHOT_BYTES + 1)
    if len(data) > MAX_SNAPSHOT_BYTES:
        raise ValueError("Invalid approval response from AACT.")
    return json.loads(data)


async def _notify(ctx: Context, data: dict) -> None:
    await ctx.session.send_log_message("info", data, "cluster-inspector.command", ctx.origin_request_id)


async def _approve(ctx: Context, handoff: Path, target: str, invocation: tuple[str, ...]) -> dict:
    argv = json.dumps(invocation, ensure_ascii=True, separators=(",", ":"))
    description = argv + " for " + json.dumps(target, ensure_ascii=True)
    if len(description) > MAX_DESCRIPTION:
        return {"approval": "unavailable", "error": "Shorten the command so AACT can display it in full for approval."}

    try:
        daemon = VaultInputs(handoff)
    except ValueError:
        return {"approval": "unavailable", "error": "The authenticated AACT daemon handoff is unavailable."}

    digest = sha256(argv.encode()).hexdigest()
    # The daemon uses the issuance time to reject stale request IDs after eviction.
    issued = int(time.time()).to_bytes(8, "big")
    request_id = urlsafe_b64encode(issued + secrets.token_bytes(16)).decode()
    body = json.dumps({"id": request_id, "description": description, "digest": digest}).encode()
    request_path = f"{APPROVAL_PATH}/{request_id}"
    revision = 0
    updates = []
    retry_delay = .2
    try:
        while True:
            try:
                if revision:
                    snapshot = await asyncio.to_thread(_daemon_request, daemon, "GET", f"{request_path}?after={revision}")
                else:
                    snapshot = await to_thread.run_sync(_daemon_request, daemon, "POST", APPROVAL_PATH, body)
            except urllib.error.HTTPError as error:
                error.close()
                return {"approval": "unavailable", "error": f"The AACT daemon refused the approval request (HTTP {error.code})."}
            except InvalidURL:
                return {"approval": "unavailable", "error": "The AACT daemon address in the authenticated handoff is invalid."}
            except (OSError, HTTPException) as error:
                if isinstance(getattr(error, "reason", error), ssl.SSLError):
                    return {"approval": "unavailable", "error": "TLS validation of the AACT daemon connection failed."}
                await asyncio.sleep(retry_delay)
                retry_delay = min(2, 2 * retry_delay)
                continue

            retry_delay = .2
            if not isinstance(snapshot, dict) or snapshot.get("id") != request_id or snapshot.get("digest") != digest:
                raise ValueError
            outcome = snapshot.get("outcome")
            next_revision = snapshot.get("revision")
            if (not isinstance(outcome, str) or outcome not in {"pending", "ack", *DENIALS}
                    or type(next_revision) is not int or next_revision < max(1, revision)
                    or (outcome != "pending" and next_revision == revision)):
                raise ValueError
            history = snapshot.get("updates", [])
            if not isinstance(history, list) or history[:len(updates)] != updates:
                raise ValueError
            for update in history[len(updates):]:
                if not isinstance(update, dict) or not isinstance(update.get("helper"), str):
                    raise ValueError
                remaining = update.get("remaining")
                if not isinstance(remaining, list) or not all(isinstance(helper, str) for helper in remaining):
                    raise ValueError
                notice = {"approval": "helper_disconnected", "helper": update["helper"], "remaining": remaining}
                if "reason" in update:
                    if not isinstance(update["reason"], str):
                        raise ValueError
                    notice["reason"] = update["reason"]
                await _notify(ctx, notice)
            updates = history
            revision = next_revision
            if outcome == "ack":
                return {"approval": outcome, "updates": updates}
            if outcome != "pending":
                return {"approval": outcome, "updates": updates, "error": DENIALS[outcome]}
    except ValueError:
        return {"approval": "unavailable", "error": "The AACT daemon returned an invalid approval response."}
    except asyncio.CancelledError:
        with CancelScope(shield=True):
            try:
                await asyncio.to_thread(_daemon_request, daemon, "DELETE", request_path)
            except (OSError, HTTPException, ValueError):
                pass
        raise


async def _read_output(ctx: Context, reader: asyncio.StreamReader, stream: str) -> str:
    decoder = codecs.getincrementaldecoder("utf-8")(errors="replace")
    output = []
    while True:
        chunk = await reader.read(4096)
        content = decoder.decode(chunk, final=not chunk)
        if content:
            output.append(content)
            await _notify(ctx, {"stream": stream, "text": content})
        if not chunk:
            return "".join(output)


async def _run(ctx: Context, binary: Path, args: tuple[str, ...], subprocess_options) -> dict:
    process_options = subprocess_options(isolated=True)
    with CancelScope(shield=True):
        options = await to_thread.run_sync(process_options.__enter__)
    try:
        with CancelScope(shield=True):
            process = await asyncio.create_subprocess_exec(
                str(binary), *args, stdin=asyncio.subprocess.DEVNULL,
                stdout=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.PIPE,
                start_new_session=True, **options,
            )
        readers = [asyncio.create_task(_read_output(ctx, process.stdout, "stdout")),
                   asyncio.create_task(_read_output(ctx, process.stderr, "stderr"))]
        try:
            stdout, stderr = await asyncio.gather(*readers)
            return {"stdout": stdout, "stderr": stderr, "exit_code": await process.wait()}
        except BaseException:
            with CancelScope(shield=True):
                try:
                    os.killpg(process.pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
                for reader in readers:
                    reader.cancel()
                await asyncio.gather(*readers, return_exceptions=True)
                await process.communicate()
            raise
    finally:
        with CancelScope(shield=True):
            await to_thread.run_sync(process_options.__exit__, None, None, None)


def register_command(mcp: FastMCP, subprocess_options, handoff: Path, target: str,
                     binary_directory: Path = Path("/usr/local/bin")) -> None:
    @mcp.tool()
    async def run_command(
        cli: Annotated[Literal["kubectl", "oc"], Field(description="Native Kubernetes or OpenShift client.")],
        subcommand: Annotated[str, Field(description="Canonical built-in top-level command name, such as get or apply.")],
        args: Annotated[list[StrictStr], Field(description="Exact arguments in order. Include all flags here, even global flags.")],
        ctx: Context,
    ) -> dict:
        """Escalate to a native Kubernetes or OpenShift command when a dedicated read-only tool cannot complete the task.

        Every invocation, including reads, prompts the user for approval. Interactive terminal input is unimplemented.
        Returns stdout, stderr, and the exit code after approval. Supporting clients receive live output via MCP log notifications.
        """
        if subcommand in {"login", "logout"}:
            return {"error": "Manage Kubernetes login and logout through AACT."}
        if subcommand not in BUILT_INS[cli]:
            return {"error": f"Select a canonical built-in {cli} subcommand."}
        if any("\0" in arg for arg in args):
            return {"error": "Command arguments cannot contain NUL bytes."}
        try:
            for arg in args:
                arg.encode("utf-8")
        except UnicodeError:
            return {"error": "Command arguments must be valid Unicode strings."}

        invocation = (cli, subcommand, *args)
        approval = await _approve(ctx, handoff, target, invocation)
        if approval["approval"] != "ack":
            return approval
        try:
            result = await _run(ctx, binary_directory / cli, invocation[1:], subprocess_options)
        except (OSError, ValueError):
            return {**approval, "error": "Cluster Inspector could not start the approved command in its isolated runtime."}
        return {**approval, **result}
