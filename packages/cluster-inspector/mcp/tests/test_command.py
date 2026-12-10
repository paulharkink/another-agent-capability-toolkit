"""Exercise the MCP command against an isolated daemon and native CLI fixtures."""

import asyncio
from base64 import urlsafe_b64decode
import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from pathlib import Path
import socket
import ssl
import sys
import threading
import time

from datetime import datetime, timedelta, timezone
from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec
from cryptography.x509.oid import NameOID
from fastmcp import Client, FastMCP
import pytest
import uvicorn

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))


def _tls_fixture(tmp_path):
    key = ec.generate_private_key(ec.SECP256R1())
    subject = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, "localhost")])
    now = datetime.now(timezone.utc)
    cert = (x509.CertificateBuilder().subject_name(subject).issuer_name(subject)
            .public_key(key.public_key()).serial_number(1).not_valid_before(now - timedelta(minutes=1))
            .not_valid_after(now + timedelta(minutes=10))
            .add_extension(x509.SubjectAlternativeName([x509.DNSName("localhost")]), False)
            .sign(key, hashes.SHA256()).public_bytes(serialization.Encoding.PEM))
    cert_file, key_file = tmp_path / "cert.pem", tmp_path / "key.pem"
    cert_file.write_bytes(cert)
    key_file.write_bytes(key.private_bytes(serialization.Encoding.PEM, serialization.PrivateFormat.PKCS8,
                                           serialization.NoEncryption()))
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(cert_file, key_file)
    return context, cert.decode()


@pytest.fixture
def rig(tmp_path):
    request_bodies = []
    state = {"outcome": "ack", "drop_post": False, "wrong_digest": False,
             "drop_polls": 0, "polls": 0}
    context, cert = _tls_fixture(tmp_path)

    class Approvals(BaseHTTPRequestHandler):
        def log_message(self, *_):
            pass

        def snapshot(self, body):
            payload = json.dumps(body).encode()
            self.send_response(200)
            self.send_header("Content-Length", str(len(payload)))
            self.end_headers()
            self.wfile.write(payload)

        def do_POST(self):
            assert self.path == "/v1/approvals"
            assert self.headers["Authorization"] == "Bearer synthetic-handoff-token"
            body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            request_id = urlsafe_b64decode(body["id"])
            if len(request_id) != 24 or abs(int.from_bytes(request_id[:8], "big") - time.time()) > 60:
                self.send_error(400)
                return
            request_bodies.append(body)
            if state["drop_post"] and len(request_bodies) == 1:
                self.connection.shutdown(socket.SHUT_RDWR)
                return
            self.snapshot({"id": request_bodies[-1]["id"], "digest": request_bodies[-1]["digest"],
                           "outcome": "pending", "revision": 1})

        def do_GET(self):
            request = request_bodies[-1]
            assert self.path == f"/v1/approvals/{request['id']}?after=1"
            state["polls"] += 1
            if state["polls"] <= state["drop_polls"]:
                self.connection.shutdown(socket.SHUT_RDWR)
                return
            update = {"helper": "laptop", "remaining": ["desktop"]}
            if "disconnect_reason" in state:
                update["reason"] = state["disconnect_reason"]
            self.snapshot({"id": request["id"], "digest": "0" * 64 if state["wrong_digest"] else request["digest"],
                           "outcome": state["outcome"], "revision": 3, "updates": [update]})

    daemon = ThreadingHTTPServer(("127.0.0.1", 0), Approvals)
    daemon.socket = context.wrap_socket(daemon.socket, server_side=True)
    worker = threading.Thread(target=daemon.serve_forever, daemon=True)
    worker.start()
    handoff = tmp_path / "handoff.json"
    handoff.write_text(json.dumps({"api_address": f"https://localhost:{daemon.server_port}",
                                   "token": "synthetic-handoff-token", "certificate": cert}))
    for native_cli in ("kubectl", "oc"):
        executable = tmp_path / native_cli
        executable.write_text(f"#!{sys.executable}\n" + '''
import json, os, sys, time
from pathlib import Path
root = Path(__file__).parent
(root / "launches").open("a").write(Path(__file__).name + "\\n")
print(json.dumps(sys.argv[1:]), flush=True)
if "fixture=stream" in sys.argv:
    for _ in range(300):
        if (root / "stream-received").exists():
            break
        time.sleep(0.01)
    else:
        sys.exit("live output did not arrive")
print("fixture stderr", file=sys.stderr)
sys.exit(7)
''')
        executable.chmod(0o700)
    try:
        yield state, request_bodies, handoff
    finally:
        daemon.shutdown()
        daemon.server_close()
        worker.join(timeout=5)


async def _call_tool(handoff, params, receive=None):
    from contextlib import nullcontext
    from command import register_command

    mcp = FastMCP("command-test")
    register_command(mcp, lambda *, isolated: nullcontext({}), handoff, "fixture", handoff.parent)
    # The production MCP also uses stateless streamable HTTP.
    app = mcp.http_app(path="/mcp", stateless_http=True)
    listener = socket.socket()
    listener.bind(("127.0.0.1", 0))
    port = listener.getsockname()[1]
    server = uvicorn.Server(uvicorn.Config(app, log_level="warning"))
    task = asyncio.create_task(server.serve(sockets=[listener]))
    try:
        for _ in range(300):
            if server.started:
                break
            await asyncio.sleep(.01)
        assert server.started
        async with Client(f"http://127.0.0.1:{port}/mcp", log_handler=receive) as client:
            return await client.call_tool("run_command", params)
    finally:
        server.should_exit = True
        await task
        listener.close()


def test_exact_approved_argv_reaches_native_cli_and_streams_before_exit(rig):
    state, requests, handoff = rig
    state["drop_post"] = True
    state["disconnect_reason"] = "identity_mismatch"
    received = []

    async def on_log(event):
        received.append(event.data)
        if event.data.get("stream") == "stdout":
            (handoff.parent / "stream-received").touch()

    args = ["pods", "--namespace", "fixture", "--selector", "fixture=stream", "literal ; &"]
    result = asyncio.run(_call_tool(handoff, {"cli": "kubectl", "subcommand": "get", "args": args}, on_log))
    assert result.data["exit_code"] == 7
    assert json.loads(result.data["stdout"]) == ["get", *args]
    assert result.data["stderr"] == "fixture stderr\n"
    assert (handoff.parent / "launches").read_text() == "kubectl\n"
    assert len(requests) == 2 and requests[0] == requests[1]
    argv = json.dumps(["kubectl", "get", *args], ensure_ascii=True, separators=(",", ":")).encode()
    assert requests[0]["digest"] == hashlib.sha256(argv).hexdigest()
    assert {"approval": "helper_disconnected", "helper": "laptop", "remaining": ["desktop"],
            "reason": "identity_mismatch"} in received


@pytest.mark.parametrize("outcome", ["nack", "failed", "unavailable", "cancelled", "timeout", "identity_mismatch", "unexpected"])
def test_approval_without_matching_ack_never_launches(rig, outcome):
    state, _, handoff = rig
    state["outcome"] = outcome
    result = asyncio.run(_call_tool(handoff, {"cli": "oc", "subcommand": "get", "args": ["pods"]}))
    assert "error" in result.data
    assert not (handoff.parent / "launches").exists()


def test_ack_with_wrong_digest_never_launches(rig):
    state, _, handoff = rig
    state["wrong_digest"] = True
    result = asyncio.run(_call_tool(handoff, {"cli": "oc", "subcommand": "get", "args": ["pods"]}))
    assert "error" in result.data
    assert not (handoff.parent / "launches").exists()


@pytest.mark.parametrize("subcommand", ["login", "logout", "custom-plugin", "--server", "get pods"])
def test_noncanonical_or_reserved_subcommands_never_request_approval(rig, subcommand):
    _, requests, handoff = rig
    result = asyncio.run(_call_tool(handoff, {"cli": "oc", "subcommand": subcommand, "args": []}))
    assert "error" in result.data
    if subcommand in {"login", "logout"}:
        assert "AACT" in result.data["error"]
    assert requests == []
    assert not (handoff.parent / "launches").exists()


def test_approved_oc_command_reaches_selected_native_client(rig):
    _, requests, handoff = rig
    args = ["deployment/fixture", "--replicas=2", "--namespace=fixture"]
    result = asyncio.run(_call_tool(handoff, {"cli": "oc", "subcommand": "scale", "args": args}))
    assert json.loads(result.data["stdout"]) == ["scale", *args]
    assert (handoff.parent / "launches").read_text() == "oc\n"
    assert requests[0]["description"] == '["oc","scale","deployment/fixture","--replicas=2","--namespace=fixture"] for "fixture"'


def test_missing_daemon_handoff_never_launches(rig):
    _, requests, handoff = rig
    handoff.unlink()
    result = asyncio.run(_call_tool(handoff, {"cli": "kubectl", "subcommand": "get", "args": ["pods"]}))
    assert result.data["approval"] == "unavailable"
    assert requests == []
    assert not (handoff.parent / "launches").exists()


def test_approval_resumes_after_repeated_long_poll_disconnects(rig):
    state, requests, handoff = rig
    state["drop_polls"] = 5
    result = asyncio.run(_call_tool(handoff, {"cli": "kubectl", "subcommand": "get", "args": ["pods"]}))
    assert result.data["approval"] == "ack"
    assert result.data["updates"] == [{"helper": "laptop", "remaining": ["desktop"]}]
    assert len(requests) == 1
    assert state["polls"] == 6
    assert (handoff.parent / "launches").read_text() == "kubectl\n"


@pytest.mark.parametrize("label_size", [191, 212])
def test_command_too_long_to_display_never_requests_approval(rig, label_size):
    _, requests, handoff = rig
    args = ["pods", "--selector", "label=" + "a" * label_size]
    result = asyncio.run(_call_tool(handoff, {"cli": "kubectl", "subcommand": "get", "args": args}))
    assert "shorten" in result.data["error"].lower()
    assert requests == []
    assert not (handoff.parent / "launches").exists()


@pytest.mark.parametrize(("cli", "topics"), [("kubectl", ["rollout", "status"]), ("oc", ["login"])])
def test_command_help_topics_are_passed_verbatim(rig, cli, topics):
    _, requests, handoff = rig
    result = asyncio.run(_call_tool(handoff, {"cli": cli, "subcommand": "help", "args": topics}))
    assert json.loads(result.data["stdout"]) == ["help", *topics]
    description = requests[0]["description"]
    argv, trailing = json.JSONDecoder().raw_decode(description)
    assert argv == [cli, "help", *topics]
    assert description[trailing:] == ' for "fixture"'


def test_daemon_tls_identity_mismatch_never_launches(rig):
    _, requests, handoff = rig
    config = json.loads(handoff.read_text())
    config["api_address"] = config["api_address"].replace("localhost", "127.0.0.1")
    handoff.write_text(json.dumps(config))
    result = asyncio.run(_call_tool(handoff, {"cli": "kubectl", "subcommand": "get", "args": ["pods"]}))
    assert "TLS" in result.data["error"]
    assert requests == []
    assert not (handoff.parent / "launches").exists()
