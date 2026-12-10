"""Target-scoped Kubernetes authentication helpers.

JWT claim decoding supplies renewal metadata only; Kubernetes remains the authority
for whether a credential is currently authenticated.
"""
from __future__ import annotations

import base64
import json
import math
import os
import re
import ssl
import subprocess
import tempfile
import threading
import time
import urllib.error
import urllib.request
from dataclasses import dataclass
from pathlib import Path
from typing import Literal
from urllib.parse import urlparse

from kube_credentials import no_redirect_opener, sealed_kubeconfig, temporary_login_directory



@dataclass(frozen=True)
class ServiceAccountIdentity:
    username: str
    namespace: str
    name: str
    expires_at: float


@dataclass(frozen=True)
class AuthCheck:
    status: Literal["valid", "invalid", "unknown", "inconclusive"]
    username: str | None
    diagnostic: str | None = None
    credential: dict | None = None


def decode_service_account_token(token: str, now: float | None = None) -> ServiceAccountIdentity:
    """Decode identity metadata from a JWT without claiming signature verification."""
    try:
        parts = token.split(".")
        if len(parts) != 3:
            raise ValueError
        payload = parts[1] + "=" * (-len(parts[1]) % 4)
        claims = json.loads(base64.urlsafe_b64decode(payload.encode("ascii")))
        subject = claims.get("sub")
        prefix = "system:serviceaccount:"
        if not isinstance(subject, str) or not subject.startswith(prefix):
            raise ValueError
        fields = subject[len(prefix):].split(":")
        if len(fields) != 2 or not re.fullmatch(r"[a-z0-9](?:[-a-z0-9]*[a-z0-9])?", fields[0]) or not all(
                re.fullmatch(r"[a-z0-9](?:[-a-z0-9]*[a-z0-9])?", label) for label in fields[1].split(".")):
            raise ValueError
        expiry = claims.get("exp")
        if isinstance(expiry, bool) or not isinstance(expiry, (int, float)) or not math.isfinite(expiry):
            raise ValueError("exp must be a numeric timestamp")
        if expiry <= (time.time() if now is None else now):
            raise ValueError("service account token is expired")
        return ServiceAccountIdentity(subject, fields[0], fields[1], float(expiry))
    except (ValueError, TypeError, KeyError, AttributeError, OverflowError) as error:
        if isinstance(error, ValueError) and str(error) in {"service account token is expired", "exp must be a numeric timestamp"}:
            raise
        raise ValueError("malformed or non-service-account token") from None


def _validate_api(api_server: str) -> str:
    parsed = urlparse(api_server)
    if parsed.scheme != "https" or not parsed.hostname or parsed.username or parsed.password or parsed.query or parsed.fragment:
        raise ValueError("Kubernetes API server must be an HTTPS URL without credentials, query, or fragment")
    return api_server.rstrip("/")


def _ssl_context(ca_data: str | None, verify_x509_strict: bool = True) -> ssl.SSLContext:
    if not ca_data:
        context = ssl.create_default_context()
    else:
        try:
            raw = base64.b64decode(ca_data, validate=True)
            pem = raw.decode("ascii")
            context = ssl.create_default_context(cadata=pem)
        except (ValueError, UnicodeError) as error:
            raise ValueError("Invalid certificate authority data") from error
    if not verify_x509_strict:
        context.verify_flags &= ~getattr(ssl, "VERIFY_X509_STRICT", 0)
    return context


def _authenticated_username(info: dict) -> str | None:
    username = info.get("username")
    groups = info.get("groups", [])
    if not isinstance(username, str) or not username.strip() or username.strip() == "system:anonymous":
        return None
    if not isinstance(groups, list) or any(not isinstance(group, str) or group.strip() == "system:unauthenticated" for group in groups):
        return None
    return username.strip()


def _open(request: urllib.request.Request, *, timeout: float, context: ssl.SSLContext):
    return no_redirect_opener(context).open(request, timeout=timeout)


def check_token(api_server: str, ca_data: str | None, token: str, timeout: float = 5.0, verify_x509_strict: bool = True) -> AuthCheck:
    api = _validate_api(api_server)
    body = json.dumps({"apiVersion": "authentication.k8s.io/v1", "kind": "SelfSubjectReview"}).encode()
    request = urllib.request.Request(api + "/apis/authentication.k8s.io/v1/selfsubjectreviews", data=body, headers={"Authorization": "Bearer " + token, "Content-Type": "application/json"}, method="POST")
    try:
        context = _ssl_context(ca_data, verify_x509_strict)
    except (ValueError, UnicodeError, ssl.SSLError) as error:
        return AuthCheck("unknown", None, f"Kubernetes CA certificate configuration is invalid: {_safe_exception(error)}")
    try:
        with _open(request, timeout=timeout, context=context) as response:
            data = json.loads(response.read())
        username = _authenticated_username(data.get("status", {}).get("userInfo", {}))
        if username is None:
            return AuthCheck("invalid", None, "Kubernetes API did not confirm an authenticated identity.")
        return AuthCheck("valid", username)
    except urllib.error.HTTPError as error:
        if error.code == 401:
            return AuthCheck("invalid", None, "Kubernetes API rejected credentials (HTTP 401).")
        if error.code == 403:
            return AuthCheck("inconclusive", None, "Secondary: SelfSubjectReview was denied (HTTP 403); authentication could not be confirmed by this probe.")
        return AuthCheck("unknown", None, f"Kubernetes API authentication probe failed (HTTP {error.code}).")
    except InterruptedError:
        return AuthCheck("unknown", None, "Kubernetes API authentication probe was interrupted.")
    except (urllib.error.URLError, TimeoutError, OSError) as error:
        if isinstance(error, ssl.SSLError):
            return AuthCheck("unknown", None, f"Kubernetes API TLS validation failed: {_safe_exception(error, token)}")
        if isinstance(error, TimeoutError):
            return AuthCheck("unknown", None, "Kubernetes API authentication probe timed out.")
        if isinstance(error, urllib.error.URLError):
            reason = error.reason
            if isinstance(reason, ssl.SSLError):
                return AuthCheck("unknown", None, f"Kubernetes API TLS validation failed: {_safe_exception(reason, token)}")
            return AuthCheck("unknown", None, f"Kubernetes API is unreachable: {_safe_exception(reason, token)}")
        return AuthCheck("unknown", None, f"Kubernetes API request failed: {_safe_exception(error, token)}")
    except (ValueError, json.JSONDecodeError, TypeError, AttributeError):
        return AuthCheck("unknown", None, "Kubernetes API returned a malformed authentication response.")


def _safe_exception(error: object, *secrets: str) -> str:
    detail = str(error).strip() or type(error).__name__
    for secret in secrets:
        if secret:
            detail = detail.replace(secret, "[redacted]")
    return detail[:500]


def _private_write(destination: Path, content: bytes, *, private_parent: bool = True) -> Path:
    destination = Path(destination)
    destination.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    if private_parent:
        os.chmod(destination.parent, 0o700)
    fd, temp_name = tempfile.mkstemp(prefix="." + destination.name + ".", dir=destination.parent)
    try:
        os.fchmod(fd, 0o600)
        with os.fdopen(fd, "wb") as stream:
            stream.write(content)
            stream.flush()
            os.fsync(stream.fileno())
        os.replace(temp_name, destination)
        os.chmod(destination, 0o600)
    except BaseException:
        try: os.unlink(temp_name)
        except OSError: pass
        raise
    return destination


def _load_kubeconfig(path: Path, *, normalize: bool = False) -> dict:
    """Load or normalize kubeconfig without dereferencing any external files."""
    if not normalize:
        try:
            value = json.loads(Path(path).read_text())
            if isinstance(value, dict):
                return value
        except (OSError, json.JSONDecodeError):
            pass
    try:
        result = subprocess.run(
            ["kubectl", "config", "view", "--raw", "--minify", "--kubeconfig", str(path), "-o", "json"],
            check=True, capture_output=True, text=True, timeout=15,
        )
        value = json.loads(result.stdout)
        if not isinstance(value, dict):
            raise ValueError
        return value
    except (OSError, subprocess.SubprocessError, json.JSONDecodeError, ValueError) as error:
        if isinstance(error, subprocess.CalledProcessError):
            raise ValueError(f"Could not parse explicit kubeconfig: kubectl config view failed (exit {error.returncode}).") from error
        raise ValueError("Could not parse explicit kubeconfig: invalid or unreadable kubeconfig data.") from error


def token_kubeconfig(api_server: str, ca_data: str | None, token: str) -> dict:
    api = _validate_api(api_server)
    cluster = {"server": api}
    if ca_data:
        cluster["certificate-authority-data"] = ca_data
    return {
        "apiVersion": "v1", "kind": "Config",
        "clusters": [{"name": "selected", "cluster": cluster}],
        "users": [{"name": "selected", "user": {"token": token}}],
        "contexts": [{"name": "selected", "context": {"cluster": "selected", "user": "selected"}}],
        "current-context": "selected",
    }


def resolve_runtime_kubeconfig(api_server: str) -> Path | None:
    """Resolve explicitly selected pod credentials without consulting host kubeconfig state."""
    mode = os.environ.get("MCP_KUBERNETES_AUTH_MODE", "").strip()
    if not mode:
        return None
    api = _validate_api(api_server)
    if mode == "service_account":
        token_value = os.environ.get("MCP_KUBERNETES_TOKEN_FILE", "").strip()
        ca_value = os.environ.get("MCP_KUBERNETES_CA_FILE", "").strip()
        if not token_value or not ca_value:
            raise ValueError("service_account mode requires MCP_KUBERNETES_TOKEN_FILE and MCP_KUBERNETES_CA_FILE")
        token_file, ca_file = Path(token_value), Path(ca_value)
        if not token_file.is_absolute() or not ca_file.is_absolute():
            raise ValueError("Projected service-account token and CA paths must be absolute")
        if not token_file.is_file() or not ca_file.is_file():
            raise ValueError("Projected service-account token and CA files must be readable")
        destination = Path(os.environ.get("MCP_KUBERNETES_GENERATED_KUBECONFIG", "/tmp/mcp-kubernetes-auth/kubeconfig"))
        document = {
            "apiVersion": "v1", "kind": "Config",
            "clusters": [{"name": "selected", "cluster": {"server": api, "certificate-authority": str(ca_file)}}],
            "users": [{"name": "selected", "user": {"tokenFile": str(token_file)}}],
            "contexts": [{"name": "selected", "context": {"cluster": "selected", "user": "selected"}}],
            "current-context": "selected",
        }
        return _private_write(destination, (json.dumps(document, sort_keys=True) + "\n").encode(), private_parent=False)
    if mode == "kubeconfig":
        source_value = os.environ.get("MCP_KUBERNETES_KUBECONFIG", "").strip()
        if not source_value:
            raise ValueError("kubeconfig mode requires MCP_KUBERNETES_KUBECONFIG")
        source = Path(source_value).resolve()
        if not source.is_file():
            raise ValueError("Explicit mounted kubeconfig does not exist")
        config = _load_kubeconfig(source)
        current = config.get("current-context")
        try:
            context = next(item["context"] for item in config["contexts"] if item["name"] == current)
            cluster = next(item["cluster"] for item in config["clusters"] if item["name"] == context["cluster"])
            next(item["user"] for item in config["users"] if item["name"] == context["user"])
        except (KeyError, StopIteration, TypeError) as error:
            raise ValueError("Explicit mounted kubeconfig has no complete current context") from error
        if cluster.get("server", "").rstrip("/") != api:
            raise ValueError("Explicit mounted kubeconfig targets a different API server")
        return source
    raise ValueError("MCP_KUBERNETES_AUTH_MODE must be service_account or kubeconfig")


def _selected_config(config: dict) -> tuple[dict, dict]:
    try:
        context, = config["contexts"]
        cluster, = config["clusters"]
        user, = config["users"]
        if (set(config) - {"apiVersion", "kind", "preferences", "current-context", "contexts", "clusters", "users", "extensions"}
                or set(context) - {"name", "context"} or set(cluster) - {"name", "cluster"} or set(user) - {"name", "user"}
                or set(context["context"]) - {"namespace", "cluster", "user", "extensions"}
                or context["name"] != config["current-context"] or context["context"]["cluster"] != cluster["name"]
                or context["context"]["user"] != user["name"]):
            raise ValueError
        cluster_data, user_data = cluster["cluster"], user["user"]
        if isinstance(cluster_data, dict) and isinstance(user_data, dict):
            return cluster_data, user_data
    except (ValueError, KeyError, TypeError):
        pass
    raise ValueError("Managed kubeconfig must contain exactly one complete selected context.")


def validate_managed_credential(credential: dict, api_server: str) -> tuple[dict, dict]:
    if not isinstance(credential, dict) or credential.get("mode") not in ("token", "openshift", "kubeconfig"):
        raise ValueError("Unknown managed Kubernetes credential mode.")
    cluster, user = _selected_config(credential.get("kubeconfig"))
    if not isinstance(cluster.get("server"), str) or cluster["server"].rstrip("/") != _validate_api(api_server):
        raise ValueError("Selected kubeconfig does not target the configured API server.")
    if {"exec", "auth-provider"}.intersection(user):
        raise ValueError("Exec and auth-provider kubeconfig credentials are unsupported.")
    if "certificate-authority" in cluster or {"client-certificate", "client-key", "tokenFile"}.intersection(user):
        raise ValueError("Selected kubeconfig contains an unflattened external credential file.")
    # The CLI accepts case-insensitive field names. Allow only the canonical fields
    # that cannot cause a trusted subprocess to open an external credential or exec.
    if (set(cluster) - {"server", "tls-server-name", "insecure-skip-tls-verify", "certificate-authority-data",
                        "proxy-url", "disable-compression", "extensions"}
            or set(user) - {"token", "client-certificate-data", "client-key-data", "username", "password",
                            "as", "as-uid", "as-groups", "as-user-extra", "extensions"}):
        raise ValueError("Selected kubeconfig contains an unsupported cluster or user field.")
    if not (isinstance(user.get("token"), str) and user["token"]):
        if credential["mode"] != "kubeconfig" or not all(isinstance(user.get(key), str) and user[key]
                for key in ("client-certificate-data", "client-key-data")):
            raise ValueError("Selected kubeconfig has no supported credentials.")
    return cluster, user


def _whoami(config: dict) -> str:
    with sealed_kubeconfig(config) as (path, fds):
        try:
            result = subprocess.run(["kubectl", "auth", "whoami", "--kubeconfig", path, "-o", "json"],
                                    check=True, capture_output=True, text=True, timeout=15, pass_fds=fds)
        except subprocess.CalledProcessError as error:
            raise ValueError(f"kubectl auth whoami failed (exit {error.returncode}).") from None
        except (OSError, subprocess.SubprocessError):
            raise ValueError("kubectl could not check the selected Kubernetes identity.") from None
    try:
        username = _authenticated_username(json.loads(result.stdout).get("status", {}).get("userInfo", {}))
    except (ValueError, AttributeError):
        username = None
    if username is None:
        raise ValueError("Could not determine an authenticated Kubernetes username.")
    return username


def prepare_token_auth(api_server: str, ca_data: str | None, token: str, verify_x509_strict: bool = True) -> AuthCheck:
    check = check_token(api_server, ca_data, token, verify_x509_strict=verify_x509_strict)
    if check.status != "valid":
        return check
    return AuthCheck(check.status, check.username, check.diagnostic, {
        "mode": "token", "kubeconfig": token_kubeconfig(api_server, ca_data, token),
    })


def prepare_openshift_auth(api_server: str, ca_data: str | None, username: str, password: str, verify_x509_strict: bool = True) -> AuthCheck:
    api_server = _validate_api(api_server)
    if not isinstance(username, str) or not username.strip() or not isinstance(password, str) or not password or "\n" in password or "\r" in password:
        raise ValueError("OpenShift username and password are required.")
    try:
        with temporary_login_directory() as temporary:
            candidate = temporary / "kubeconfig"
            command = ["oc", "login", api_server, "--username", username, "--kubeconfig", str(candidate)]
            if ca_data:
                ca_file = temporary / "ca.crt"
                try:
                    ca_file.write_bytes(base64.b64decode(ca_data, validate=True))
                except ValueError:
                    raise ValueError("Invalid certificate authority data") from None
                command += ["--certificate-authority", str(ca_file)]
            env = dict(os.environ, HOME=str(temporary), XDG_CACHE_HOME=str(temporary), KUBECONFIG=str(candidate))
            result = subprocess.run(command, input=password + "\n", capture_output=True, text=True, timeout=60, env=env)
            if result.returncode:
                return AuthCheck("invalid", None, "OpenShift login failed; check the username, password, and cluster access.")
            cluster, user = _selected_config(_load_kubeconfig(candidate))
            if cluster.get("server", "").rstrip("/") != api_server or not isinstance(user.get("token"), str) or not user["token"]:
                raise ValueError("OpenShift login returned an invalid target credential.")
            check = prepare_token_auth(api_server, ca_data, user["token"], verify_x509_strict)
            if check.credential:
                check.credential["mode"] = "openshift"
            return check
    except (OSError, subprocess.SubprocessError, KeyError, TypeError):
        return AuthCheck("unknown", None, "OpenShift login could not be completed.")


def prepare_kubeconfig_auth(source: Path, api_server: str) -> AuthCheck:
    if not source.is_file():
        raise ValueError("Selected kubeconfig does not exist.")
    config = _load_kubeconfig(source, normalize=True)
    credential = {"mode": "kubeconfig", "kubeconfig": config}
    validate_managed_credential(credential, api_server)
    return AuthCheck("valid", _whoami(config), credential=credential)


def check_managed_auth(credential: dict, api_server: str, ca_data: str | None, verify_x509_strict: bool = True) -> AuthCheck:
    try:
        _, user = validate_managed_credential(credential, api_server)
        if credential["mode"] != "kubeconfig":
            return check_token(api_server, ca_data, user["token"], verify_x509_strict=verify_x509_strict)
        return AuthCheck("valid", _whoami(credential["kubeconfig"]))
    except ValueError as error:
        return AuthCheck("invalid", None, str(error))


def load_legacy_credential(state: Path) -> dict | None:
    """Read an old managed cache only. The caller removes it after vault persistence."""
    source = state / "kubeconfig"
    if source.is_symlink() or not source.is_file():
        return None
    try:
        document = json.loads(source.read_text())
        _, user = _selected_config(document)
        try:
            mode = json.loads((state / "auth.json").read_text()).get("mode")
        except (OSError, ValueError, AttributeError):
            mode = None
        if mode not in ("token", "openshift", "kubeconfig"):
            mode = "token" if "token" in user else "kubeconfig"
        return {"mode": mode, "kubeconfig": document}
    except (OSError, ValueError):
        return None


def start_token_renewal(read_credential, replace_credential, api_server: str, ca_data: str | None, verify_x509_strict: bool = True) -> threading.Thread:
    """Renew a managed service-account token without writing a kubeconfig file."""
    api = _validate_api(api_server)

    def worker() -> None:
        while True:
            try:
                previous, credential = read_credential()
                if credential["mode"] != "token":
                    return
                _, user = validate_managed_credential(credential, api)
                current_token = user["token"]
                identity = decode_service_account_token(current_token)
                time.sleep(max(0.0, identity.expires_at - time.time() - 300.0))
                latest, _ = read_credential()
                if latest != previous:
                    continue
                payload = {"apiVersion": "authentication.k8s.io/v1", "kind": "TokenRequest", "spec": {"expirationSeconds": 3600}}
                url = f"{api}/api/v1/namespaces/{identity.namespace}/serviceaccounts/{identity.name}/token"
                request = urllib.request.Request(url, data=json.dumps(payload).encode(), headers={"Authorization": "Bearer " + current_token, "Content-Type": "application/json"}, method="POST")
                with _open(request, timeout=5.0, context=_ssl_context(ca_data, verify_x509_strict)) as response:
                    replacement = json.loads(response.read())["status"]["token"]
                renewed = decode_service_account_token(replacement)
                if renewed.username != identity.username or renewed.expires_at <= identity.expires_at:
                    return
                user["token"] = replacement
                replace_credential(previous, credential)
            except (OSError, ValueError, KeyError, TypeError):
                return

    thread = threading.Thread(target=worker, name="kube-token-renewal", daemon=True)
    thread.start()
    return thread
