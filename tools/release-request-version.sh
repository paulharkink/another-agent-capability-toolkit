#!/usr/bin/env bash
set -euo pipefail

request_pr="${1:?release PR number is required}"
if [[ ! "$request_pr" =~ ^[1-9][0-9]*$ ]]; then
  echo "Invalid release PR number: $request_pr" >&2
  exit 1
fi
commits=$(git log --first-parent --format='%H' --grep="^Release-Request: $request_pr$" -n 2 -- README.md)
if [[ -z "$commits" ]]; then
  exit 0
fi
if [[ "$commits" == *$'\n'* ]]; then
  echo "More than one release preparation exists for PR $request_pr." >&2
  exit 1
fi
subject=$(git show -s --format=%s "$commits")
if [[ ! "$subject" =~ ^docs:\ prepare\ release\ (v[0-9]+\.[0-9]+\.[0-9]+)$ ]]; then
  echo "Cannot determine the version prepared for PR $request_pr." >&2
  exit 1
fi
printf '%s\n' "${BASH_REMATCH[1]}"
