"""Validate target credentials and return new material over AACT's private action pipe.

Invocation: python /app/auth.py prepare|authenticate < action-request.json.
An explicitly selected kubeconfig input must be mounted read-only and remapped.
"""

from __future__ import annotations

import json
from pathlib import Path
import sys

from config import load_profile, validate_selections
from kubernetes_auth import (
    AuthCheck, check_managed_auth, load_legacy_credential, prepare_kubeconfig_auth,
    prepare_openshift_auth, prepare_token_auth,
)


def prepare_auth(request: dict) -> dict:
    if request.get("protocol_version") != 1:
        raise ValueError("Unsupported action protocol version.")
    target = request.get("target", {})
    path = target.get("path")
    if not isinstance(path, str) or not path:
        raise ValueError("Selected target.path is required.")
    profile = load_profile(Path(path))
    inputs = request.get("inputs", {})
    selections = inputs.get("connections", [])
    if isinstance(selections, str):
        selections = list(filter(None, selections.split(",")))
    if not isinstance(selections, list) or any(not isinstance(item, str) for item in selections):
        raise ValueError("connections must be an array of DBMS/tenant identifiers.")
    validate_selections(profile, selections)

    saved = request.get("managed_credential")
    ca = profile.cluster.get("ca_data")
    strict = profile.cluster.get("verify_x509_strict", True)
    authenticating = request.get("action") == "authenticate"
    check = AuthCheck("invalid", None)
    replacement = None
    mode = None
    if not authenticating:
        existing = saved if saved is not None else load_legacy_credential(Path(request.get("state_dir", "/state")))
        if existing is not None:
            check = check_managed_auth(existing, profile.api_server, ca, strict)
            if isinstance(existing, dict):
                mode = existing.get("mode")
            if saved is None and check.status == "valid":
                replacement = existing

    methods = ("token", "kubeconfig", "password") if authenticating else ("password", "token", "kubeconfig")
    method = next((name for name in methods if inputs.get(name) and (
        authenticating or (name == "password" and (mode != "openshift" or check.status == "invalid"))
        or (name != "password" and mode != name)
    )), None)
    if method == "token":
        if not isinstance(inputs["token"], str):
            raise ValueError("token must be a string.")
        check = prepare_token_auth(profile.api_server, ca, inputs["token"], strict)
    elif method == "kubeconfig":
        check = prepare_kubeconfig_auth(Path(inputs["kubeconfig"]), profile.api_server)
    elif method == "password":
        check = prepare_openshift_auth(profile.api_server, ca, inputs.get("username", ""), inputs["password"], strict)
    elif authenticating:
        raise ValueError("Enter a Token or select a source kubeconfig, or provide an OpenShift username and password, before authenticating.")
    if method is not None:
        replacement = check.credential

    already_managed = not authenticating and saved is not None and method is None
    ready = check.status == "valid" or (already_managed and check.status == "inconclusive")
    result = {"auth_required": not ready}
    if replacement is not None:
        result["managed_credential"] = replacement
    if check.diagnostic:
        result["diagnostic"] = check.diagnostic
    known = sorted(f"{db}/{tenant}" for db, item in profile.dbms.items() for tenant in item.tenants)
    if known:
        result["choices"] = {"connections": [{"value": value, "label": value} for value in known]}
    return result


if __name__ == "__main__":
    try:
        if len(sys.argv) != 2 or sys.argv[1] not in {"prepare", "authenticate"}:
            raise ValueError("Expected prepare or authenticate action.")
        request = json.load(sys.stdin)
        request["action"] = sys.argv[1]
        print(json.dumps(prepare_auth(request)))
    except (ValueError, TypeError, KeyError) as error:
        print(str(error), file=sys.stderr)
        sys.exit(1)
