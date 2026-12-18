#!/usr/bin/env bash
set -euo pipefail

request_pr="${1:?release PR number is required}"
script_dir=$(CDPATH= cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
tag=$("$script_dir/release-request-version.sh" "$request_pr")
if [[ -z "$tag" ]]; then
  echo new
  exit 0
fi
remote_tag=$(git ls-remote --refs origin "refs/tags/$tag")
request_commit=$(git log --first-parent --format='%H' --grep="^Release-Request: $request_pr$" -n 1 -- README.md)
if [[ -z "$remote_tag" ]]; then
  printf 'pending %s %s\n' "$tag" "$request_commit"
  exit 0
fi
# Never treat an unrelated or unpublished tag as this PR's completed release.
git fetch --quiet origin "refs/tags/$tag:refs/tags/$tag"
if ! git merge-base --is-ancestor "$request_commit" "refs/tags/$tag^{commit}"; then
  echo "Release tag $tag does not include the preparation for PR $request_pr." >&2
  exit 1
fi
published=$(gh release view "$tag" --repo "${GITHUB_REPOSITORY:?GITHUB_REPOSITORY is required}" --json isDraft,isPrerelease --jq '.isDraft == false and .isPrerelease == false')
if [[ "$published" != true ]]; then
  echo "Release $tag is not published; inspect it before retrying." >&2
  exit 1
fi
printf 'published %s\n' "$tag"
