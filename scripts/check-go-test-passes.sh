#!/usr/bin/env bash
set -euo pipefail

if [[ $# -lt 3 || ! "$2" =~ ^[1-9][0-9]*$ ]]; then
  echo 'usage: check-go-test-passes.sh transcript count TestName [TestName ...]' >&2
  exit 2
fi

transcript=$1
expected=$2
shift 2

# 只计顶层 PASS，避免子测试或同名前缀掩盖整组执行不足。
awk -v expected="$expected" -v names="$*" '
  /^--- PASS: / { passes[$3]++ }
  END {
    size = split(names, required, " ")
    for (i = 1; i <= size; i++) {
      name = required[i]
      count = passes[name] + 0
      if (count != expected) {
        printf "%s: got %d top-level PASS, want %d\n", name, count, expected
        failed = 1
      }
    }
    exit failed
  }
' < "$transcript"
