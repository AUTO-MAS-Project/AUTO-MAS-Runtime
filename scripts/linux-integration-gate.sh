# 供 Linux 集成入口共用。保留原始 JSON 日志与测试进程退出状态。
verify_integration_cases() {
  local timeout="$1" log status=0
  shift
  local module=github.com/AUTO-MAS-Project/AUTO-MAS-Runtime
  local package test
  local -a packages=() tests=() required=()
  for case in "$@"; do
    package="${case%:*}"
    test="${case##*:}"
    if [[ " ${packages[*]} " != *" $package "* ]]; then
      packages+=("$package")
    fi
    tests+=("$test")
    required+=("$module/${package#./}:$test")
  done
  local pattern
  pattern="$(IFS='|'; echo "${tests[*]}")"
  log="$(mktemp "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/auto-mas-integration.XXXXXX.jsonl")"
  echo "Integration log: $log"
  go test -json -tags integration "${packages[@]}" -run "^($pattern)$" -count=1 -timeout "$timeout" > "$log" 2>&1 || status=$?
  cat "$log"
  echo "go test exit status: $status"
  python3 scripts/require-go-test-pass.py "$log" "$status" "${required[@]}"
}
