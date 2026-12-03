#!/usr/bin/env bash
set -euo pipefail
gh release download "$RELEASE_TAG" --repo "$GITHUB_REPOSITORY" --dir "$RUNNER_TEMP/download"
(
  cd "$RUNNER_TEMP/download"
  sha256sum --strict --check SHA256SUMS.txt
)
binary="$RUNNER_TEMP/download/auto-mas-runtime_${RELEASE_TAG}_linux_${TARGET_ARCH}"
chmod 0700 "$binary"
go run ./scripts/release-smoke "$binary" "$RELEASE_TAG" "$SOURCE_COMMIT" "$BUILD_DATE"
