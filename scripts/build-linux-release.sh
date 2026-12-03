#!/usr/bin/env bash
set -euo pipefail
test "$(git rev-parse HEAD)" = "$SOURCE_COMMIT"
test "$(go env GOARCH)" = "$TARGET_ARCH"
binary="auto-mas-runtime_${RELEASE_TAG}_linux_${TARGET_ARCH}"
pkg=github.com/AUTO-MAS-Project/AUTO-MAS-Runtime/internal/version
CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="-s -w -X $pkg.Version=$RELEASE_TAG -X $pkg.Commit=$SOURCE_COMMIT -X $pkg.BuildDate=$BUILD_DATE" -o "dist/$binary" ./cmd/auto-mas-runtime
go run ./scripts/release-smoke "./dist/$binary" "$RELEASE_TAG" "$SOURCE_COMMIT" "$BUILD_DATE"
