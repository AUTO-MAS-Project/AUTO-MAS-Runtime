#!/usr/bin/env bash
set -euo pipefail

if [[ $# -ne 2 ]]; then
  echo 'usage: verify-macos-binary.sh binary amd64|arm64' >&2
  exit 2
fi

binary=$1
case "$2" in
  amd64) expected_arch=x86_64 ;;
  arm64) expected_arch=arm64 ;;
  *) echo "unexpected macOS architecture $2" >&2; exit 2 ;;
esac

architecture="$(xcrun lipo -archs "$binary")"
if [[ "$architecture" != "$expected_arch" ]]; then
  echo "expected $expected_arch Mach-O, got $architecture" >&2
  exit 1
fi

header="$(xcrun otool -hv "$binary")"
if ! awk '$1 == "MH_MAGIC_64" && $5 == "EXECUTE" { executable++ } END { exit !(executable == 1) }' <<< "$header"; then
  echo 'expected a 64-bit Mach-O executable' >&2
  exit 1
fi

build_info="$(xcrun vtool -show-build "$binary")"
if ! awk '
  $1 == "platform" { platforms++; if ($2 == "MACOS") macos++ }
  $1 == "minos" && $2 ~ /^[0-9]+\.[0-9]+(\.[0-9]+)?$/ {
    versions++
    split($2, components, ".")
    if (components[1] < 15 || (components[1] == 15 && components[2] == 0 && components[3] == 0)) supported++
  }
  END { exit !(platforms == 1 && macos == 1 && versions == 1 && supported == 1) }
' <<< "$build_info"; then
  echo 'expected a single macOS deployment target no newer than 15.0' >&2
  printf '%s\n' "$build_info" >&2
  exit 1
fi

dependencies="$(xcrun otool -L "$binary")"
if ! awk 'NR > 1 && $1 !~ /^\/(usr\/lib|System\/Library)\// { exit 1 }' <<< "$dependencies"; then
  echo 'Mach-O has a dynamic library dependency outside macOS system paths' >&2
  printf '%s\n' "$dependencies" >&2
  exit 1
fi
printf '%s\n%s\n' "$build_info" "$dependencies"
