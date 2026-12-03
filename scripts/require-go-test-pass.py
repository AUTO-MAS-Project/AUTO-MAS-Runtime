"""核对 go test -json 退出状态和指定包内用例的终态。"""

import json
import sys


def main():
    log, status, *required = sys.argv[1:]
    if status != "0":
        sys.exit(f"integration gate: go test exited {status}; log: {log}")
    terminals = {}
    try:
        with open(log, encoding="utf-8") as events:
            for line in events:
                event = json.loads(line)
                if event.get("Test") and event["Action"] in {"pass", "fail", "skip"}:
                    terminals[f"{event['Package']}:{event['Test']}"] = event["Action"]
    except (OSError, ValueError, KeyError, AttributeError) as error:
        sys.exit(f"integration gate: invalid log {log}: {error}")
    missing = [f"{case}={terminals.get(case, 'missing')}" for case in required
               if terminals.get(case) != "pass"]
    if missing:
        sys.exit(f"integration gate: expected pass for {', '.join(missing)}; log: {log}")


if __name__ == "__main__":
    main()
