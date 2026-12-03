#!/usr/bin/env bash
set -euo pipefail
export GOTOOLCHAIN=go1.26.11 AUTO_MAS_TELEMETRY=disabled
: "${AUTO_MAS_LINUX_BACKEND_SOURCE:?set to an authoritative AUTO-MAS checkout}"
: "${AUTO_MAS_UV_INTEGRATION_ARCHIVE:?set to the official uv archive for this architecture}"
cd "$(git rev-parse --show-toplevel)"
source scripts/linux-integration-gate.sh
verify_integration_cases 60m ./internal/backend:TestIntegration_LinuxRuntimeLifecycle ./internal/uv:TestIntegration_OfficialUVArtifact
