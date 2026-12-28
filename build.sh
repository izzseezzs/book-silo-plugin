#!/bin/bash
# Tests and builds the plugin in the Go image, since Go is not on the server.
# Usage: ./build.sh [version]
set -euo pipefail
cd "$(dirname "$0")"
version="${1:-0.4.2}"
docker run --rm -v "$PWD:/src" -v silo-plugin-gocache:/go -w /src -e GOCACHE=/go/build -e CGO_ENABLED=0 \
  golang:1.26-alpine sh -c "go vet ./... && go test ./... && go build -trimpath -ldflags '-s -w -X main.version=$version' -o dist/silo-chaptarr-linux-amd64 ."
sha256sum dist/silo-chaptarr-linux-amd64
