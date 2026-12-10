#!/bin/sh
set -eu

script_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
output=${1:-build/approval/aact-approval-prompt}

mkdir -p "$(dirname -- "$output")"
xcrun --sdk macosx clang -arch arm64 -arch x86_64 -mmacosx-version-min=11.0 \
    -Wall -Wextra -Werror -fobjc-arc -framework Foundation -framework LocalAuthentication \
    "$script_dir/macos-prompt.m" -o "$output"
codesign --force --sign - "$output"
