#!/usr/bin/env bash
set -euo pipefail

version="${1:?release version is required}"
repository="${GITHUB_REPOSITORY:?GITHUB_REPOSITORY is required}"
if [[ ! "$version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "Invalid release version: $version" >&2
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
git commit -m "docs: prepare release $tag"
git tag -a "$tag" -m "Release $tag"
# Updating both refs atomically leaves neither on the remote if main moved or
# another release already published this tag.
git push --atomic origin HEAD:refs/heads/main "refs/tags/$tag"
if ! run_id=$(gh api --method POST "repos/$repository/actions/workflows/release.yml/dispatches" \
  -f "ref=$tag" -F return_run_details=true --jq '.workflow_run_id'); then
  echo "Could not confirm publication dispatch for $tag; inspect GitHub Actions before retrying the existing tag using docs/releasing.md." >&2
  exit 1
fi
if [[ ! "$run_id" =~ ^[0-9]+$ ]]; then
  echo "Publication was dispatched for $tag but its run ID was not returned; inspect GitHub Actions before retrying." >&2
  exit 1
fi
if ! gh run watch "$run_id" --repo "$repository" --exit-status; then
  echo "Publication for $tag failed or could not be monitored; inspect run $run_id and the recovery procedure in docs/releasing.md." >&2
  exit 1
fi
