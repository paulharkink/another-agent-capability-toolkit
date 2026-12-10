#!/bin/sh
set -eu

output_dir=${1:-build/polyrepo-helpers}
release_version=${2:-dev}
mkdir -p "$output_dir"
for arch in amd64 arm64; do
	GOOS=linux GOARCH="$arch" CGO_ENABLED=0 go build -trimpath \
		-ldflags="-s -w -X=github.com/paulharkink/another-agent-capability-toolkit/main/internal/versioninfo.Version=$release_version" \
		-o "$output_dir/aact-polyrepo-linux-$arch" ./main/cmd/aact-polyrepo
done
