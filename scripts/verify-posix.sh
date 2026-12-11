#!/usr/bin/env bash
set -euo pipefail
export GOTOOLCHAIN=go1.26.12
export GOCACHE="${TMPDIR:-/tmp}/auto-mas-runtime-verify"
export AUTO_MAS_TELEMETRY=disabled
go_files=()
while IFS= read -r -d '' go_file; do
  go_files+=("$go_file")
done < <(git ls-files -z -- '*.go')
if ((${#go_files[@]} == 0)); then
  echo "no Go files found" >&2
  exit 1
fi
unformatted="$(gofmt -l "${go_files[@]}")"
if [[ -n "$unformatted" ]]; then
  printf 'unformatted Go files:\n%s\n' "$unformatted" >&2
  exit 1
fi
go version
go vet ./...
go build -buildvcs=false ./...
smoke_binary="$(mktemp "${TMPDIR:-/tmp}/auto-mas-smoke.XXXXXX")"
trap 'rm -f "$smoke_binary"' EXIT
go build -buildvcs=false -o "$smoke_binary" ./cmd/auto-mas-runtime
go run ./scripts/release-smoke "$smoke_binary" dev
if [[ "${GITHUB_ACTIONS:-}" == "true" ]]; then
  : "${AUTO_MAS_UV_INTEGRATION_ARCHIVE:?official uv archive is required in hosted CI}"
fi
if [[ -n "${AUTO_MAS_UV_INTEGRATION_ARCHIVE:-}" ]]; then
  go test -tags=integration ./internal/uv -run '^TestIntegration_OfficialUVArtifact$' -v -count=1
fi
go test ./... -count=1
go test -race ./... -count=1
go test ./internal/protocol ./internal/lock ./internal/state ./internal/process -count=100
if [[ "${AUTO_MAS_SKIP_GOVULNCHECK:-}" != "1" ]]; then
  go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 ./...
fi
git diff --check
