#!/usr/bin/env bash
set -euo pipefail

tag="${1:?release tag is required}"
if [[ ! "$tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "Invalid release tag: $tag" >&2
  exit 1
fi
if git show-ref --verify --quiet "refs/tags/$tag"; then
  if [[ "$(git rev-parse "refs/tags/$tag^{commit}")" != "$(git rev-parse HEAD)" ]]; then
    echo "Existing tag $tag does not point to the checked-out release source." >&2
    exit 1
  fi
else
  git tag "$tag" HEAD
fi
