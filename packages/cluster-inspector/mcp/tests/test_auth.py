import importlib.util
import json
import os
from pathlib import Path
from unittest.mock import patch
import pytest
import kubernetes_auth

ROOT=Path(__file__).resolve().parents[1]

def load_action():
    assert (ROOT/"auth.py").is_file(), "cluster container auth action missing"
    spec=importlib.util.spec_from_file_location("cluster_action",ROOT/"auth.py")
    module=importlib.util.module_from_spec(spec); spec.loader.exec_module(module)
    return module

def request(tmp_path, inputs=None):
    cfg=tmp_path/"config"; cfg.mkdir(exist_ok=True)
    target=cfg/"target.toml"
    target.write_text('[mcp]\nlocal_port=8765\n[cluster]\napi_server="https://cluster.example.test"\n')
    return {"protocol_version":1, "action":"prepare", "target":{"path":str(target),"environment":"lab","name":"sample"}, "inputs":inputs or {}, "state_dir":str(tmp_path/"state"), "interactive":False}

class Response:
    def __init__(self,username="synthetic-user"): self.username=username
    def __enter__(self): return self
    def __exit__(self,*args): pass
    def read(self): return json.dumps({"status":{"userInfo":{"username":self.username}}}).encode()

def fixture_oc(tmp_path, monkeypatch):
    bindir = tmp_path / "bin"
    bindir.mkdir()
    oc = bindir / "oc"
    oc.write_text('''#!/usr/bin/env python3
import json, os, sys
if input("Password: ") != "synthetic-password": sys.exit(1)
path = sys.argv[sys.argv.index("--kubeconfig") + 1]
assert path.startswith("/dev/shm/")
assert os.environ["HOME"] == os.path.dirname(path)
json.dump({"current-context":"c","clusters":[{"name":"c","cluster":{"server":"https://cluster.example.test"}}],"contexts":[{"name":"c","context":{"cluster":"c","user":"u"}}],"users":[{"name":"u","user":{"token":"fresh-token"}}]}, open(path, "w"))
''')
    oc.chmod(0o755)
    monkeypatch.setenv("PATH", str(bindir) + os.pathsep + os.environ["PATH"])


def test_openshift_login_and_prepare_refresh_return_new_managed_credential(tmp_path, monkeypatch):
    from urllib.error import HTTPError

    fixture_oc(tmp_path, monkeypatch)
    req = request(tmp_path, {"username": "fixture-user", "password": "synthetic-password"})
    req["action"] = "authenticate"
    with patch.object(kubernetes_auth, "_open", return_value=Response("canonical-user")):
        result = load_action().prepare_auth(req)
    assert result["auth_required"] is False
    assert result["managed_credential"]["mode"] == "openshift"
    assert result["managed_credential"]["kubeconfig"]["users"][0]["user"]["token"] == "fresh-token"
    assert "synthetic-password" not in json.dumps(result)
    assert not Path(req["state_dir"]).exists()

    req.update(action="prepare", managed_credential={
        "mode": "openshift", "kubeconfig": kubernetes_auth.token_kubeconfig("https://cluster.example.test", None, "expired-token"),
    })

    def probe(query, **kwargs):
        if query.get_header("Authorization") == "Bearer expired-token":
            raise HTTPError(query.full_url, 401, "expired", {}, None)
        return Response("canonical-user")

    with patch.object(kubernetes_auth, "_open", side_effect=probe):
        assert load_action().prepare_auth(req) == result
    assert not Path(req["state_dir"]).exists()


def test_failed_openshift_login_preserves_legacy_migration_source_and_hides_password(tmp_path, monkeypatch):
    bindir = tmp_path / "bin"
    bindir.mkdir()
    oc = bindir / "oc"
    oc.write_text('#!/bin/sh\nread password\necho "$password" >&2\nexit 1\n')
    oc.chmod(0o755)
    monkeypatch.setenv("PATH", str(bindir) + os.pathsep + os.environ["PATH"])
    req = request(tmp_path, {"username": "fixture-user", "password": "synthetic-password"})
    req["action"] = "authenticate"
    state = Path(req["state_dir"])
    state.mkdir()
    cache = state / "kubeconfig"
    previous = json.dumps(kubernetes_auth.token_kubeconfig("https://cluster.example.test", None, "existing-token"))
    cache.write_text(previous)
    result = load_action().prepare_auth(req)
    assert result["auth_required"] is True
    assert "synthetic-password" not in json.dumps(result)
    assert "managed_credential" not in result
    assert cache.read_text() == previous


def test_prepare_switches_token_and_openshift_modes(tmp_path, monkeypatch):
    fixture_oc(tmp_path, monkeypatch)
    req = request(tmp_path, {"token": "old-token"})
    req["action"] = "authenticate"
    module = load_action()
    with patch.object(kubernetes_auth, "_open", return_value=Response()):
        result = module.prepare_auth(req)
        req.update(action="prepare", inputs={"username": "fixture-user", "password": "synthetic-password"},
                   managed_credential=result["managed_credential"])
        password_auth = module.prepare_auth(req)
        assert password_auth["managed_credential"]["mode"] == "openshift"
        req.update(inputs={"token": "direct-token"}, managed_credential=password_auth["managed_credential"])
        token_auth = module.prepare_auth(req)
        assert token_auth["managed_credential"]["mode"] == "token"
        assert token_auth["managed_credential"]["kubeconfig"]["users"][0]["user"]["token"] == "direct-token"


def test_prepare_switches_between_token_and_kubeconfig(tmp_path, monkeypatch):
    from types import SimpleNamespace

    req = request(tmp_path, {"token": "direct-token"})
    req["action"] = "authenticate"
    source = tmp_path / "source"
    source.write_text(json.dumps(kubernetes_auth.token_kubeconfig("https://cluster.example.test", None, "imported-token")))

    def kubectl(args, **kwargs):
        if "view" in args:
            return SimpleNamespace(stdout=source.read_text())
        return SimpleNamespace(stdout=json.dumps({"status": {"userInfo": {"username": "synthetic-user"}}}))

    monkeypatch.setattr(kubernetes_auth.subprocess, "run", kubectl)
    module = load_action()
    with patch.object(kubernetes_auth, "_open", return_value=Response()):
        result = module.prepare_auth(req)
        req.update(action="prepare", inputs={"kubeconfig": str(source)}, managed_credential=result["managed_credential"])
        imported = module.prepare_auth(req)
        assert imported["managed_credential"]["mode"] == "kubeconfig"
        assert imported["managed_credential"]["kubeconfig"]["users"][0]["user"]["token"] == "imported-token"
        req.update(inputs={"token": "direct-token"}, managed_credential=imported["managed_credential"])
        token = module.prepare_auth(req)
        assert token["managed_credential"]["kubeconfig"]["users"][0]["user"]["token"] == "direct-token"
    assert not Path(req["state_dir"]).exists()


def test_prepare_returns_safe_legacy_cache_for_vault_migration(tmp_path):
    req = request(tmp_path)
    state = Path(req["state_dir"])
    state.mkdir()
    config = kubernetes_auth.token_kubeconfig("https://cluster.example.test", None, "legacy-token")
    cache = state / "kubeconfig"
    cache.write_text(json.dumps(config))
    with patch.object(kubernetes_auth, "_open", return_value=Response()):
        result = load_action().prepare_auth(req)
    assert result == {"auth_required": False, "managed_credential": {"mode": "token", "kubeconfig": config}}
    assert json.loads(cache.read_text()) == config


@pytest.mark.parametrize("field", ["exec", "Exec", "TokenFile"])
def test_prepare_rejects_legacy_cache_with_external_credential(field, tmp_path):
    req = request(tmp_path)
    state = Path(req["state_dir"])
    state.mkdir()
    config = kubernetes_auth.token_kubeconfig("https://cluster.example.test", None, "legacy-token")
    config["users"][0]["user"][field] = {"command": "do-not-run"}
    (state / "kubeconfig").write_text(json.dumps(config))
    with patch.object(kubernetes_auth, "_open") as network:
        result = load_action().prepare_auth(req)
    network.assert_not_called()
    assert result["auth_required"]
    assert "managed_credential" not in result

def test_prepare_without_cache_requires_auth_and_ignores_host_default(tmp_path,monkeypatch):
    host=tmp_path/"home/.kube"; host.mkdir(parents=True); (host/"config").write_text("must never read")
    monkeypatch.setenv("HOME",str(host.parent))
    module=load_action()
    with patch.object(kubernetes_auth, "_open") as network:
        assert module.prepare_auth(request(tmp_path)) == {"auth_required":True}
        network.assert_not_called()

def test_authenticate_without_explicit_credential_returns_actionable_error(tmp_path):
    req=request(tmp_path);req["action"]="authenticate"
    with pytest.raises(ValueError,match="Enter a Token or select a source kubeconfig"):
        load_action().prepare_auth(req)

def test_explicit_token_auth_returns_private_handoff_and_prepares_again(tmp_path):
    module = load_action()
    req = request(tmp_path, {"token": "synthetic-token"})
    req["action"] = "authenticate"
    with patch.object(kubernetes_auth, "_open", return_value=Response()):
        result = module.prepare_auth(req)
        assert result["auth_required"] is False
        managed = result["managed_credential"]
        assert managed["mode"] == "token"
        assert managed["kubeconfig"]["clusters"][0]["cluster"]["server"] == "https://cluster.example.test"
        assert managed["kubeconfig"]["users"][0]["user"]["token"] == "synthetic-token"
        assert not (Path(req["state_dir"]) / "kubeconfig").exists()
        req.update(inputs={}, action="prepare", managed_credential=managed)
        assert module.prepare_auth(req) == {"auth_required": False}


def test_invalid_replacement_token_returns_no_new_managed_credential(tmp_path):
    from urllib.error import HTTPError

    module = load_action()
    req = request(tmp_path, {"token": "good"})
    req["action"] = "authenticate"
    with patch.object(kubernetes_auth, "_open", return_value=Response()):
        req["managed_credential"] = module.prepare_auth(req)["managed_credential"]
    req["inputs"]["token"] = "bad"
    with patch.object(kubernetes_auth, "_open", side_effect=HTTPError("https://cluster.example.test", 401, "invalid", {}, None)):
        assert module.prepare_auth(req) == {"auth_required": True, "diagnostic": "Kubernetes API rejected credentials (HTTP 401)."}

def test_explicit_kubeconfig_requires_selected_api_match(tmp_path):
    module=load_action(); req=request(tmp_path)
    source=tmp_path/"source-kubeconfig"
    source.write_text(json.dumps(kubernetes_auth.token_kubeconfig("https://another.example.test", None, "synthetic-token")))
    req["inputs"]={"kubeconfig":str(source)};req["action"]="authenticate"
    with pytest.raises(ValueError,match="configured API"):
        module.prepare_auth(req)
    assert not (Path(req["state_dir"])/"kubeconfig").exists()

def test_explicit_default_kubeconfig_is_returned_for_vault_storage(tmp_path, monkeypatch):
    import subprocess
    from types import SimpleNamespace

    home = tmp_path / "home"
    default = home / ".kube" / "config"
    default.parent.mkdir(parents=True)
    contents = """apiVersion: v1
kind: Config
clusters:
- name: c
  cluster:
    server: https://cluster.example.test
users:
- name: u
  user:
    token: synthetic
contexts:
- name: x
  context:
    cluster: c
    user: u
current-context: x
"""
    default.write_text(contents)
    alias = tmp_path / "selected"
    alias.symlink_to(default)
    run = subprocess.run

    def kubectl(args, **options):
        if "whoami" in args:
            return SimpleNamespace(stdout=json.dumps({"status": {"userInfo": {"username": "explicit-user"}}}))
        return run(args, **options)

    monkeypatch.setattr(kubernetes_auth.subprocess, "run", kubectl)
    req = request(tmp_path, {"kubeconfig": str(alias)})
    req["action"] = "authenticate"
    result = load_action().prepare_auth(req)
    assert result["auth_required"] is False
    managed = result["managed_credential"]
    assert managed["mode"] == "kubeconfig"
    assert managed["kubeconfig"]["users"][0]["user"]["token"] == "synthetic"
    assert managed["kubeconfig"]["clusters"][0]["cluster"]["server"] == "https://cluster.example.test"
    assert not (Path(req["state_dir"]) / "kubeconfig").exists()
    assert default.read_text() == contents


def test_unknown_database_selection_rejected_without_auth_lookup(tmp_path):
    module=load_action();req=request(tmp_path,{"connections":["unknown/tenant"]})
    with pytest.raises(ValueError,match="Unknown database tenant"):
        module.prepare_auth(req)


def test_rejected_token_reports_http_cause_without_echoing_token():
    from urllib.error import HTTPError

    token = "synthetic-secret-token"
    with patch.object(kubernetes_auth, "_open", side_effect=HTTPError(
        "https://cluster.example.test", 401, "Unauthorized", {}, None
    )):
        result = kubernetes_auth.check_token("https://cluster.example.test", None, token)

    assert result.status == "invalid"
    assert result.diagnostic == "Kubernetes API rejected credentials (HTTP 401)."
    assert token not in result.diagnostic


def test_unreachable_kubernetes_api_reports_network_cause():
    from urllib.error import URLError

    with patch.object(kubernetes_auth, "_open", side_effect=URLError("connection refused")):
        result = kubernetes_auth.check_token("https://cluster.example.test", None, "synthetic-token")

    assert result.status == "unknown"
    assert "Kubernetes API is unreachable" in result.diagnostic
    assert "connection refused" in result.diagnostic


def test_malformed_kubernetes_auth_response_reports_parse_cause():
    class MalformedResponse(Response):
        def read(self):
            return b"not-json"

    with patch.object(kubernetes_auth, "_open", return_value=MalformedResponse()):
        result = kubernetes_auth.check_token("https://cluster.example.test", None, "synthetic-token")

    assert result.status == "unknown"
    assert result.diagnostic == "Kubernetes API returned a malformed authentication response."


def test_auth_action_includes_primary_auth_diagnostic(tmp_path):
    from urllib.error import HTTPError
    import io

    req = request(tmp_path, {"token": "synthetic-secret-token"})
    req["action"] = "authenticate"
    with patch.object(kubernetes_auth, "_open", side_effect=HTTPError(
        "https://cluster.example.test", 401, "Unauthorized", {}, io.BytesIO(b"synthetic-secret-token\ninjected control text")
    )):
        result = load_action().prepare_auth(req)

    assert result["auth_required"] is True
    assert result["diagnostic"] == "Kubernetes API rejected credentials (HTTP 401)."
    assert "synthetic-secret-token" not in json.dumps(result)


def test_forbidden_optional_identity_probe_is_labeled_secondary():
    from urllib.error import HTTPError

    with patch.object(kubernetes_auth, "_open", side_effect=HTTPError(
        "https://cluster.example.test", 403, "Forbidden", {}, None
    )):
        result = kubernetes_auth.check_token("https://cluster.example.test", None, "synthetic-token")

    assert result.status == "inconclusive"
    assert result.diagnostic.startswith("Secondary:")
    assert "HTTP 403" in result.diagnostic


def test_invalid_kubernetes_response_shape_keeps_malformed_response_cause():
    class WrongShapeResponse(Response):
        def read(self):
            return b'{"status": null}'

    with patch.object(kubernetes_auth, "_open", return_value=WrongShapeResponse()):
        result = kubernetes_auth.check_token("https://cluster.example.test", None, "synthetic-token")

    assert result.status == "unknown"
    assert "malformed authentication response" in result.diagnostic


def test_kubeconfig_validation_error_retains_kubectl_exit_status_without_secret(tmp_path, monkeypatch):
    import subprocess

    source = tmp_path / "kubeconfig"
    source.write_text("synthetic")
    secret = "synthetic-secret-token"

    def fail_whoami(args, **kwargs):
        if "view" in args:
            from types import SimpleNamespace
            return SimpleNamespace(stdout=json.dumps({
                "clusters": [{"name": "c", "cluster": {"server": "https://cluster.example.test"}}],
                "users": [{"name": "u", "user": {"token": secret}}],
                "contexts": [{"name": "x", "context": {"cluster": "c", "user": "u"}}],
                "current-context": "x",
            }))
        raise subprocess.CalledProcessError(7, args, stderr=f"unauthorized {secret}")

    monkeypatch.setattr(kubernetes_auth.subprocess, "run", fail_whoami)
    with pytest.raises(ValueError) as exc:
        kubernetes_auth.prepare_kubeconfig_auth(source, "https://cluster.example.test")

    assert "kubectl auth whoami" in str(exc.value)
    assert "exit 7" in str(exc.value)
    assert secret not in str(exc.value)


def test_tls_failure_reports_validation_cause_without_token():
    import ssl

    secret = "synthetic-secret-token"
    with patch.object(kubernetes_auth, "_open", side_effect=ssl.SSLCertVerificationError("certificate verify failed")):
        result = kubernetes_auth.check_token("https://cluster.example.test", None, secret)

    assert result.status == "unknown"
    assert "TLS validation failed" in result.diagnostic
    assert secret not in result.diagnostic


def test_cancelled_kubernetes_probe_keeps_interruption_cause():
    with patch.object(kubernetes_auth, "_open", side_effect=InterruptedError()):
        result = kubernetes_auth.check_token("https://cluster.example.test", None, "synthetic-token")

    assert result.status == "unknown"
    assert result.diagnostic == "Kubernetes API authentication probe was interrupted."


def test_expired_local_claim_does_not_turn_server_401_into_expiry_claim():
    import base64
    from urllib.error import HTTPError

    claims = {"sub": "system:serviceaccount:sample:agent", "exp": 1}
    payload = base64.urlsafe_b64encode(json.dumps(claims).encode()).decode().rstrip("=")
    token = f"header.{payload}.signature"
    with patch.object(kubernetes_auth, "_open", side_effect=HTTPError(
        "https://cluster.example.test", 401, "Unauthorized", {}, None
    )):
        result = kubernetes_auth.check_token("https://cluster.example.test", None, token)

    assert result.status == "invalid"
    assert result.diagnostic == "Kubernetes API rejected credentials (HTTP 401)."
    assert "expired" not in result.diagnostic.lower()


def test_malformed_explicit_kubeconfig_reports_kubectl_failure_without_secret(tmp_path, monkeypatch):
    import subprocess

    source = tmp_path / "malformed-kubeconfig"
    source.write_text("not a kubeconfig")
    secret = "synthetic-secret-token"

    def fail_view(args, **kwargs):
        raise subprocess.CalledProcessError(9, args, stderr=f"parse error {secret}")

    monkeypatch.setattr(kubernetes_auth.subprocess, "run", fail_view)
    with pytest.raises(ValueError) as exc:
        kubernetes_auth._load_kubeconfig(source)

    assert "kubectl config view failed (exit 9)" in str(exc.value)
    assert secret not in str(exc.value)


@pytest.mark.parametrize("ca_data", ["%%%", "bm90IGEgcGVt"])
def test_invalid_local_ca_is_not_reported_as_server_response_error(ca_data):
    with patch.object(kubernetes_auth, "_open") as network:
        result = kubernetes_auth.check_token("https://cluster.example.test", ca_data, "synthetic-token")

    assert result.status == "unknown"
    assert result.diagnostic.startswith("Kubernetes CA certificate configuration is invalid:")
    assert "certificate authority data" in result.diagnostic.lower() or "certificate" in result.diagnostic.lower()
    network.assert_not_called()


def test_forbidden_self_subject_review_does_not_claim_authentication():
    from urllib.error import HTTPError
    import io

    with patch.object(kubernetes_auth, "_open", side_effect=HTTPError(
        "https://cluster.example.test", 403, "Forbidden", {}, io.BytesIO(b"untrusted body with synthetic-token")
    )):
        result = kubernetes_auth.check_token("https://cluster.example.test", None, "synthetic-token")

    assert result.status == "inconclusive"
    assert result.diagnostic == "Secondary: SelfSubjectReview was denied (HTTP 403); authentication could not be confirmed by this probe."
    assert "authenticated" not in result.diagnostic.lower()
    assert "synthetic-token" not in result.diagnostic


def test_http_error_body_is_not_trusted_as_authentication_diagnostic():
    from urllib.error import HTTPError
    import io

    body = b"synthetic-token, malformed server detail, injected control text"
    with patch.object(kubernetes_auth, "_open", side_effect=HTTPError(
        "https://cluster.example.test", 401, "Unauthorized", {}, io.BytesIO(body)
    )):
        result = kubernetes_auth.check_token("https://cluster.example.test", None, "synthetic-token")

    assert result.diagnostic == "Kubernetes API rejected credentials (HTTP 401)."
    assert "synthetic-token" not in result.diagnostic
    assert "injected control text" not in result.diagnostic


def test_auth_action_preserves_local_ca_configuration_diagnostic(tmp_path):
    req = request(tmp_path, {"token": "synthetic-token"})
    target = Path(req["target"]["path"])
    target.write_text('[mcp]\nlocal_port=8765\n[cluster]\napi_server="https://cluster.example.test"\nca_data="%%%"\n')
    req["action"] = "authenticate"

    with patch.object(kubernetes_auth, "_open") as network:
        result = load_action().prepare_auth(req)

    assert result == {
        "auth_required": True,
        "diagnostic": "Kubernetes CA certificate configuration is invalid: Invalid certificate authority data",
    }
    network.assert_not_called()


@pytest.mark.parametrize("replacement_name", ["agent", "different-user"])
def test_managed_service_account_renewal_only_replaces_the_token_for_same_identity(replacement_name):
    import base64
    import time

    def token(name, lifetime):
        claims = {"sub": f"system:serviceaccount:example:{name}", "exp": int(time.time()) + lifetime}
        claims64 = base64.urlsafe_b64encode(json.dumps(claims).encode()).decode().rstrip("=")
        return f"header.{claims64}.signature"

    api = "https://cluster.example.test"
    previous_token = token("agent", 60)
    replacement = token(replacement_name, 180)
    document = kubernetes_auth.token_kubeconfig(api, None, previous_token)
    original = {"mode": "token", "kubeconfig": document}
    saved = [original]

    def retrieve():
        value = json.dumps(saved[-1])
        return value, json.loads(value)

    def replace(previous, credential):
        assert previous == json.dumps(saved[-1])
        saved.append(credential)
        return True

    class TokenResponse(Response):
        def read(self):
            return json.dumps({"status": {"token": replacement}}).encode()

    def request_token(query, **kwargs):
        assert query.full_url == f"{api}/api/v1/namespaces/example/serviceaccounts/agent/token"
        assert query.get_header("Authorization") == "Bearer " + saved[-1]["kubeconfig"]["users"][0]["user"]["token"]
        return TokenResponse()

    with patch.object(kubernetes_auth, "_open", side_effect=request_token):
        worker = kubernetes_auth.start_token_renewal(retrieve, replace, api, None)
        worker.join(timeout=3)
    assert not worker.is_alive()
    if replacement_name == "agent":
        assert saved == [original, {"mode": "token", "kubeconfig": kubernetes_auth.token_kubeconfig(api, None, replacement)}]
    else:
        assert saved == [original]


@pytest.mark.parametrize("username, groups", [("system:anonymous", []), (None, []), ("other", ["system:unauthenticated"])])
def test_explicit_token_is_not_saved_without_a_confirmed_identity(tmp_path, username, groups):
    class IdentityResponse(Response):
        def read(self):
            info = {"username": username, "groups": groups}
            return json.dumps({"status": {"userInfo": info}}).encode()

    req = request(tmp_path, {"token": "synthetic-token"})
    req["action"] = "authenticate"
    with patch.object(kubernetes_auth, "_open", return_value=IdentityResponse()):
        result = load_action().prepare_auth(req)
    assert result["auth_required"] is True
    assert "managed_credential" not in result


def test_forbidden_identity_probe_allows_existing_vault_credential_only(tmp_path):
    from urllib.error import HTTPError

    token = "fixture-token"
    config = kubernetes_auth.token_kubeconfig("https://cluster.example.test", None, token)
    req = request(tmp_path, {"token": token})
    req["action"] = "authenticate"
    with patch.object(kubernetes_auth, "_open", side_effect=HTTPError(
            "https://cluster.example.test", 403, "Forbidden", {}, None)):
        result = load_action().prepare_auth(req)
        assert result["auth_required"] is True
        assert "managed_credential" not in result
        req.update(action="prepare", inputs={})
        state = Path(req["state_dir"])
        state.mkdir()
        (state / "kubeconfig").write_text(json.dumps(config))
        result = load_action().prepare_auth(req)
        assert result["auth_required"] is True
        assert "managed_credential" not in result
        req["managed_credential"] = {"mode": "token", "kubeconfig": config}
        result = load_action().prepare_auth(req)
        assert result["auth_required"] is False
        assert "managed_credential" not in result


def test_import_rejects_external_file_before_authenticating(tmp_path, monkeypatch):
    import subprocess

    external = tmp_path / "other-file"
    external.write_text("must not be imported")
    source = tmp_path / "source"
    config = kubernetes_auth.token_kubeconfig("https://cluster.example.test", None, "fixture-token")
    config["clusters"][0]["cluster"]["certificate-authority"] = str(external)
    source.write_text(json.dumps(config))
    run = subprocess.run

    def cli(args, **options):
        if "whoami" in args:
            pytest.fail("external kubeconfig reached the identity probe")
        return run(args, **options)

    monkeypatch.setattr(kubernetes_auth.subprocess, "run", cli)
    req = request(tmp_path, {"kubeconfig": str(source)})
    req["action"] = "authenticate"
    with pytest.raises(ValueError, match="external credential file"):
        load_action().prepare_auth(req)


def test_kubernetes_credentials_are_not_forwarded_on_redirect(monkeypatch):
    import base64
    from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
    from threading import Thread
    import time

    api_requests = []
    destination_requests = []

    class Destination(BaseHTTPRequestHandler):
        def do_GET(self):
            destination_requests.append(self.headers.get("Authorization"))
            self.send_response(200)
            self.end_headers()
            self.wfile.write(Response().read())

    class Redirect(BaseHTTPRequestHandler):
        def do_POST(self):
            api_requests.append(self.path)
            self.send_response(302)
            self.send_header("Location", f"http://127.0.0.1:{destination.server_port}/")
            self.end_headers()

    with ThreadingHTTPServer(("127.0.0.1", 0), Destination) as destination, \
            ThreadingHTTPServer(("127.0.0.1", 0), Redirect) as api:
        servers = (destination, api)
        threads = [Thread(target=server.serve_forever, daemon=True) for server in servers]
        for thread in threads:
            thread.start()
        try:
            # Exercise the real HTTP transport with two loopback origins.
            monkeypatch.setattr(kubernetes_auth, "_validate_api", lambda address: address)
            address = f"http://127.0.0.1:{api.server_port}"
            result = kubernetes_auth.check_token(address, None, "synthetic-token")
            claims = {"sub": "system:serviceaccount:example:agent", "exp": int(time.time()) + 60}
            claims64 = base64.urlsafe_b64encode(json.dumps(claims).encode()).decode().rstrip("=")
            token = f"header.{claims64}.signature"
            credential = {"mode": "token", "kubeconfig": kubernetes_auth.token_kubeconfig(address, None, token)}
            saved = []
            worker = kubernetes_auth.start_token_renewal(
                lambda: (json.dumps(credential), json.loads(json.dumps(credential))),
                lambda _, value: saved.append(value),
                address,
                None,
            )
            worker.join(timeout=3)
            assert not worker.is_alive()
        finally:
            for server in servers:
                server.shutdown()
            for thread in threads:
                thread.join()

    assert api_requests == [
        "/apis/authentication.k8s.io/v1/selfsubjectreviews",
        "/api/v1/namespaces/example/serviceaccounts/agent/token",
    ]
    assert destination_requests == []
    assert result.status == "unknown"
    assert "HTTP 302" in result.diagnostic
    assert saved == []
