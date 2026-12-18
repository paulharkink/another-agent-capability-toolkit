#!/usr/bin/env bash
set -euo pipefail

# Read the merged PR's label names as JSON and select exactly one release bump.
jq -er '
  if type != "array" or any(.[]; type != "string") then
    error("expected an array of label names")
  else
    [.[] | select(startswith("release:"))] |
    if length == 0 then ""
    elif length != 1 then error("choose exactly one release label")
    elif .[0] == "release:patch" then "patch"
    elif .[0] == "release:minor" then "minor"
    elif .[0] == "release:major" then "major"
    else error("unknown release label: " + .[0]) end
  end
'
