#!/usr/bin/env bash
set -euo pipefail
export GOTOOLCHAIN=go1.26.11 AUTO_MAS_TELEMETRY=disabled
cd "$(git rev-parse --show-toplevel)"
case "$(go env GOARCH)" in
  amd64) arch=x86_64 ;;
  arm64) arch=aarch64 ;;
  *) exit 1 ;;
esac
scratch="$(mktemp -d)"
trap 'rm -rf -- "$scratch"' EXIT
archive="$scratch/uv-${arch}-unknown-linux-gnu.tar.gz"
version="$(sed -nE 's/^[[:space:]]*FixedVersion = "([0-9]+\.[0-9]+\.[0-9]+)"$/\1/p' internal/uv/constants.go)"
test -n "$version"
curl --fail --silent --show-error --location --retry 3 --output "$archive" \
  "https://github.com/astral-sh/uv/releases/download/$version/${archive##*/}"
export AUTO_MAS_UV_INTEGRATION_ARCHIVE="$archive"
source scripts/linux-integration-gate.sh
verify_integration_cases 10m ./internal/uv:TestIntegration_OfficialUVArtifact
