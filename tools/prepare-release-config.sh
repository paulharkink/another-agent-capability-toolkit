#!/usr/bin/env bash
set -euo pipefail

tag=${1:?release tag required}
source_commit=${2:?source commit required}
new_release=${3:?release mode required}
output=${4:?output path required}
[[ "$tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ && "$source_commit" =~ ^[0-9a-f]{40}$ ]] || { echo 'Invalid release tag or source commit.' >&2; exit 1; }
case "$new_release" in true|false) ;; *) echo 'Invalid release mode.' >&2; exit 1 ;; esac

if [[ "$new_release" == true ]]; then
  drafts=$(gh api --paginate "/repos/${GITHUB_REPOSITORY:?}/releases?per_page=100" | jq -sc --arg tag "$tag" '[.[][] | select(.draft == true and (.name == $tag or .tag_name == $tag)) | {name, tag_name, target_commitish}]')
  if ! jq -e --arg tag "$tag" --arg commit "$source_commit" 'length == 0 or (length == 1 and .[0].name == $tag and .[0].tag_name == $tag and .[0].target_commitish == $commit)' <<<"$drafts" >/dev/null; then
    echo "Existing draft for $tag does not uniquely match its release name, tag and source commit." >&2
    exit 1
  fi
fi

python3 - "$output" "$new_release" <<'PY'
from pathlib import Path
import sys

config = Path('.goreleaser.yaml').read_text()
if sys.argv[2] == 'true':
    marker = '\nrelease:\n'
    if config.count(marker) != 1:
        raise SystemExit('Expected exactly one top-level release configuration.')
    config = config.replace(marker, marker + '  use_existing_draft: true\n', 1)
Path(sys.argv[1]).write_text(config)
PY
