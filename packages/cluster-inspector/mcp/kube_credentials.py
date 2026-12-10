"""Private vault transport and immutable kubeconfig snapshots for Cluster Inspector."""

from __future__ import annotations

from contextlib import contextmanager
import fcntl
import json
import os
from pathlib import Path
import ssl
import tempfile
import time
import urllib.error
import urllib.request
from urllib.parse import urlparse


MANAGED_INPUT = "managed-kubeconfig"
MAX_VAULT_RESPONSE_BYTES = 16 * 1024 * 1024


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


def no_redirect_opener(context: ssl.SSLContext):
    return urllib.request.build_opener(urllib.request.HTTPSHandler(context=context), _NoRedirect())


class VaultInputs:
    def __init__(self, path: Path):
        try:
            handoff = json.loads(path.read_text())
            address = handoff["api_address"].rstrip("/")
            parsed = urlparse(address)
            if (parsed.scheme != "https" or not parsed.hostname or parsed.username or parsed.password
                    or parsed.path or parsed.params or parsed.query or parsed.fragment):
                raise ValueError
            self.address = address
            self.token = handoff["token"]
            if not isinstance(self.token, str) or not self.token:
                raise ValueError
            context = ssl.create_default_context(cadata=handoff["certificate"])
            self.opener = no_redirect_opener(context)
        except (OSError, ValueError, KeyError, TypeError, AttributeError):
            raise ValueError("Cluster Inspector could not load its AACT vault handoff.") from None

    @classmethod
    def wait_for_handoff(cls, path: Path, timeout: float = 15) -> VaultInputs:
        """The manager's handoff arrives after Docker starts the server process."""
        deadline = time.monotonic() + timeout
        while True:
            try:
                return cls(path)
            except ValueError:
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise
                time.sleep(min(0.1, remaining))

    def _open(self, path: str, *, data: bytes | None = None):
        headers = {"Authorization": "Bearer " + self.token}
        if data is not None:
            headers["Content-Type"] = "application/json"
        request = urllib.request.Request(self.address + path, data=data, headers=headers,
                                         method="GET" if data is None else "PUT")
        return self.opener.open(request, timeout=10)

    def read(self, name: str) -> str:
        try:
            with self._open("/v1/private-inputs/" + name) as response:
                body = response.read(MAX_VAULT_RESPONSE_BYTES + 1)
            if len(body) > MAX_VAULT_RESPONSE_BYTES:
                raise ValueError
            value = json.loads(body)["value"]
            if isinstance(value, str) and value:
                return value
        except (OSError, ValueError, KeyError, TypeError):
            pass
        raise ValueError("Cluster Inspector credential is unavailable from the AACT vault.") from None

    def replace_managed(self, previous: str, credential: dict) -> bool:
        payload = json.dumps({"previous_value": previous, "value": json.dumps(credential)}).encode()
        try:
            with self._open("/v1/cluster-inspector/credential", data=payload):
                return True
        except urllib.error.HTTPError as error:
            if error.code == 409:
                return False
        except (OSError, ValueError):
            pass
        raise ValueError("Cluster Inspector could not update its AACT vault credential.") from None


@contextmanager
def sealed_kubeconfig(document: dict):
    """Give a child a kernel-sealed file via an inherited descriptor."""
    fd = os.memfd_create("cluster-inspector-kubeconfig", os.MFD_CLOEXEC | os.MFD_ALLOW_SEALING)
    try:
        with os.fdopen(os.dup(fd), "wb") as stream:
            stream.write(json.dumps(document).encode())
        os.fchmod(fd, 0o444)
        os.lseek(fd, 0, os.SEEK_SET)
        fcntl.fcntl(fd, fcntl.F_ADD_SEALS,
                    fcntl.F_SEAL_WRITE | fcntl.F_SEAL_GROW | fcntl.F_SEAL_SHRINK | fcntl.F_SEAL_SEAL)
        yield f"/proc/self/fd/{fd}", (fd,)
    finally:
        os.close(fd)


@contextmanager
def temporary_login_directory():
    """oc login needs a writable path and a sibling lock file. Require tmpfs."""
    root = Path("/dev/shm")
    fd = os.open(root, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        fd_info = Path(f"/proc/self/fdinfo/{fd}").read_text().splitlines()
    finally:
        os.close(fd)
    mount_id = next((line.split()[1] for line in fd_info if line.startswith("mnt_id:")), None)
    mounts = Path("/proc/self/mountinfo").read_text().splitlines()
    if not any(left.split()[0] == mount_id and left.split()[4] == str(root) and right.split()[0] == "tmpfs"
               for left, right in (line.split(" - ", 1) for line in mounts)):
        raise ValueError("OpenShift login requires a private temporary directory on /dev/shm tmpfs.")
    with tempfile.TemporaryDirectory(prefix="cluster-inspector-login-", dir=root) as directory:
        yield Path(directory)
