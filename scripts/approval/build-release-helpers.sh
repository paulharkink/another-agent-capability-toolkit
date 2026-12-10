#!/bin/sh
set -eu

prompt=build/approval/darwin/aact-approval-prompt
if [ "$(uname -s)" = Darwin ]; then
    ./scripts/approval/build-macos-prompt.sh "$prompt"
else
    if [ ! -s "${AACT_MACOS_PROMPT:-}" ]; then
        echo 'Set AACT_MACOS_PROMPT to the universal macOS prompt built from the same source revision.' >&2
        exit 1
    fi
    mkdir -p "$(dirname "$prompt")"
    install -m 0755 "$AACT_MACOS_PROMPT" "$prompt"
fi

for arch in amd64 arm64; do
    GOOS=linux GOARCH="$arch" CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o "build/approval/approval-linux-$arch" ./main/cmd/approval
done
