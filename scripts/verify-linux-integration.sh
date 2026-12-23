#!/usr/bin/env bash
set -euo pipefail
export GOTOOLCHAIN=go1.26.12 AUTO_MAS_TELEMETRY=disabled
: "${AUTO_MAS_UV_INTEGRATION_ARCHIVE:?set to the official uv archive for this architecture}"
cd "$(git rev-parse --show-toplevel)"
source scripts/linux-integration-gate.sh

phases=()
case "${1:-snapshot}" in
  snapshot)
    : "${AUTO_MAS_LINUX_BACKEND_SOURCE:?set to an authoritative AUTO-MAS checkout}"
    test_case=TestIntegration_LinuxRuntimeLifecycle
    ;;
  release-round-trip)
    test_case=TestIntegration_LinuxReleaseRoundTrip
    phases=(first-install upgrade downgrade)
    ;;
  package-layouts)
    : "${AUTO_MAS_LINUX_BACKEND_SOURCE:?set to an authoritative AUTO-MAS checkout}"
    test_case=TestIntegration_LinuxPackageLayouts
    phases=(lite full-preinstalled full-version-mismatch)
    ;;
  *)
    echo "usage: $0 [snapshot|release-round-trip|package-layouts]" >&2
    exit 2
    ;;
esac
required=("./internal/backend:$test_case" ./internal/uv:TestIntegration_OfficialUVArtifact)
for phase in "${phases[@]}"; do
  required+=("./internal/backend:$test_case/$phase")
done
verify_integration_cases 60m "${required[@]}"
