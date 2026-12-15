#!/usr/bin/env bash
set -euo pipefail

request_pr="${1:?release PR number is required}"
if [[ ! "$request_pr" =~ ^[1-9][0-9]*$ ]]; then
  echo "Invalid release PR number: $request_pr" >&2
  exit 1
fi
script_dir=$(CDPATH= cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
bump=$("$script_dir/release-label.sh")
if [[ -z "$bump" ]]; then
  exit 0
fi
repository="${GITHUB_REPOSITORY:?GITHUB_REPOSITORY is required}"
payload=$(jq -cn --arg bump "$bump" --arg pr "$request_pr" '{ref:"main",return_run_details:true,inputs:{bump:$bump,request_pr:$pr}}')
if ! run_id=$(printf '%s' "$payload" | gh api --method POST "repos/$repository/actions/workflows/release.yml/dispatches" --input - --jq '.workflow_run_id'); then
  echo 'Could not confirm publication dispatch; inspect GitHub Actions before retrying.' >&2
  exit 1
fi
if [[ ! "$run_id" =~ ^[0-9]+$ ]]; then
  echo 'Publication was dispatched but no run ID was returned; inspect GitHub Actions before retrying.' >&2
  exit 1
fi
if ! gh run watch "$run_id" --repo "$repository" --exit-status; then
  echo "Publication failed or could not be monitored; inspect run $run_id before retrying." >&2
  exit 1
fi
