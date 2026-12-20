#!/usr/bin/env bash
# Run the tests, then build a static linux/amd64 binary at bin/ovlfwd.
set -euo pipefail
cd "$(dirname "$0")"
go test -count=1 ./...
mkdir -p bin
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath \
  -ldflags "-s -w -X main.version=$(date +%Y%m%d.%H%M)" -o bin/ovlfwd ./cmd/ovlfwd
echo "built bin/ovlfwd ($(bin/ovlfwd version))"
