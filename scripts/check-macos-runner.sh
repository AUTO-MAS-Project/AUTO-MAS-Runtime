#!/usr/bin/env bash
set -euo pipefail

if [[ $# -ne 2 ]]; then
  echo 'usage: check-macos-runner.sh amd64|arm64 15|26' >&2
  exit 2
fi

case "$1" in
  amd64) expected_machine=x86_64 ;;
  arm64) expected_machine=arm64 ;;
  *) echo "unexpected macOS architecture $1" >&2; exit 2 ;;
esac

system_version="$(sw_vers -productVersion)"
machine="$(uname -m)"
translated="$(sysctl -in sysctl.proc_translated)"
printf 'macOS %s (%s, translated=%s)\n' "$system_version" "$machine" "${translated:-0}"
if [[ "${system_version%%.*}" != "$2" || "$machine" != "$expected_machine" || "${translated:-0}" != 0 ]]; then
  echo "expected native $expected_machine on macOS $2" >&2
  exit 1
fi
