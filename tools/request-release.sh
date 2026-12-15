#!/usr/bin/env bash
set -euo pipefail

version="${1:?release version is required}"
request_pr="${2:?release PR number is required}"
: "${AACT_PUBLISHED_VERSION:?latest published release version is required}"
if [[ ! "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "Invalid release version: $version" >&2
  exit 1
fi
if [[ ! "$request_pr" =~ ^[1-9][0-9]*$ ]]; then
  echo "Invalid release PR number: $request_pr" >&2
  exit 1
fi
if [[ "$(git branch --show-current)" != main ]]; then
  echo 'Release requests must run from main.' >&2
  exit 1
fi
if [[ -n "$(git status --porcelain)" ]]; then
  echo 'Release requests require a clean checkout.' >&2
  exit 1
fi
tag="v$version"
request_script_dir=$(CDPATH= cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
existing_request=$("$request_script_dir/release-request-version.sh" "$request_pr")
if [[ -n "$existing_request" ]]; then
  echo "PR $request_pr already prepared $existing_request; resume that release." >&2
  exit 1
fi
existing_tag=$(git ls-remote --refs origin "refs/tags/$tag")
if [[ -n "$existing_tag" ]]; then
  echo "Release tag $tag already exists." >&2
  exit 1
fi

VERSION="$version" python3 - <<'PY'
import os
import re
from pathlib import Path

path = Path("README.md")
readme = path.read_text()
patterns = {
    "Unix shell": re.compile(r"(?m)^curl -fsSL https://raw\.githubusercontent\.com/paulharkink/another-agent-capability-toolkit/main/install\.sh \| sh -s -- -v (\d+\.\d+\.\d+)$"),
    "Windows PowerShell": re.compile(r"(?m)^& \$script -Version (\d+\.\d+\.\d+)$"),
}
found = {}
for label, pattern in patterns.items():
    matches = list(pattern.finditer(readme))
    if len(matches) != 1:
        raise SystemExit(f"Expected exactly one {label} README install command; found {len(matches)}.")
    found[label] = matches[0]
if len({match.group(1) for match in found.values()}) != 1:
    raise SystemExit("README Unix and Windows install versions differ before update.")
version = os.environ["VERSION"]
current = next(iter(found.values())).group(1)
published = os.environ["AACT_PUBLISHED_VERSION"]
if current != published:
    raise SystemExit("README version differs from the latest published release; resolve the earlier release before starting another.")
if current == version:
    raise SystemExit("The requested version is already published.")
for label, match in sorted(found.items(), key=lambda item: item[1].start(1), reverse=True):
    readme = readme[:match.start(1)] + version + readme[match.end(1):]
path.write_text(readme)
for label, pattern in patterns.items():
    matches = list(pattern.finditer(readme))
    if len(matches) != 1 or matches[0].group(1) != version:
        raise SystemExit(f"README {label} install command was not updated to {version}.")
PY

git config user.name 'github-actions[bot]'
git config user.email '41898282+github-actions[bot]@users.noreply.github.com'
git add README.md
git commit -m "docs: prepare release $tag" -m "Release-Request: $request_pr"
# The tag remains absent until the release workflow has published its assets.
git push origin HEAD:refs/heads/main
