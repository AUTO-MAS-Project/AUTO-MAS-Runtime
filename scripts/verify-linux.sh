#!/usr/bin/env bash
set -euo pipefail
export GOTOOLCHAIN=go1.26.11 AUTO_MAS_TELEMETRY=disabled CGO_ENABLED=1
cd "$(git rev-parse --show-toplevel)"
scratch="$(mktemp -d)"
trap 'rm -rf -- "$scratch"' EXIT

git ls-files -z -- '*.go' | xargs -0 -r gofmt -l > "$scratch/format"
if [[ -s "$scratch/format" ]]; then
  cat "$scratch/format"
  exit 1
fi
go vet ./...
go build -buildvcs=false ./...
go test ./... -count=1
go test -race ./... -count=1
go test ./internal/protocol ./internal/lock ./internal/state ./internal/process -count=100
go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 ./...
go build -buildvcs=false -o "$scratch/auto-mas-runtime" ./cmd/auto-mas-runtime
go run ./scripts/release-smoke "$scratch/auto-mas-runtime" dev
git diff --check
git diff --cached --check
