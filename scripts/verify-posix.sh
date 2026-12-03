#!/usr/bin/env bash
set -euo pipefail
export GOTOOLCHAIN=go1.26.11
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
gofmt -w "${go_files[@]}"
git diff --exit-code -- '*.go'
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
if [[ "$(go env GOOS)" == "darwin" ]]; then
  go test ./internal/config ./internal/protocol ./internal/protocol/contracttest ./internal/release ./internal/version -count=1
  go test ./internal/lock -run '^TestDarwinLock_' -count=1
  go test -race ./internal/lock -run '^TestDarwinLock_' -count=1
  go test -race ./internal/filesystem -run '^(TestPOSIXState_|TestDarwinOperator_(ManagedVenvInterpreterLinks|UnsafeTreeIsPreserved))' -v -count=1
  go test -race ./internal/state ./internal/cleanup -count=1
  go test -race ./internal/uv -run '^(TestPlanLock_Darwin|TestDependencies_(DarwinUnresolvedPlanSkipsRelay|RelayComponent|SyncUsesRelayAndSingleAttempt|CheckRejectsUnsafeVenvBeforeUV|LockfileContract|InvalidLock|SyncCancellation))' -v -count=1
  go test -race ./internal/doctor ./internal/gitrepo -run '^(TestDoctor_|TestPOSIXDoctor_|TestRemoteCheck_|TestRemoteResolve_)' -v -count=1
  go test -race ./internal/gitrepo -run '^(TestComponent_(Git(Acquisition|Replacement|Recovery)Matrix|AlphaDevIdentity)|TestService_(Stage|Alpha|Staged|CancelAfterRecovery)|TestRecovery_(AlphaStaged|StagedSameVersion)SwapWindows)' -v -count=1
  if [[ "$(go env GOARCH)" == "arm64" ]]; then
    go test -race ./internal/cli -run '^(TestDoctor|TestContract_RegisterDoctor|TestWorkspace(Remote|Contract|Stage|SyncCommand)|TestDependencies(Check|Sync|Rebuild)Contract|TestBootstrap(Contract|Command|_IfNeeded|_Alpha)|TestM13Component_DependencySync|TestExecute_PlatformBoundary|TestPlatformCommand)' -v -count=1
    go test -race ./internal/cli -run '^(TestRepair(Contract|_)|TestM5Component_)' -v -count=1
    go test -race ./internal/cli -run '^(TestContract_RegisterCleanup|TestCleanupCommand_)' -v -count=1
    go test -race ./internal/cli -run '^TestBackendSupervise' -v -count=1
    go test -race ./internal/backend ./internal/process ./internal/health -run '^(TestPOSIXBackend_RealRuntimeLifecycle|TestPOSIXProcess_(HostDeath|DetachedSession|GuardianDeathFailsClosed|StartAndTerminate)|TestHealth_IdentityMismatch)' -v -count=1
  fi
else
  go test ./... -count=1
  go test -race ./... -count=1
  go test ./internal/protocol ./internal/lock ./internal/state ./internal/process -count=100
fi
git diff --check
