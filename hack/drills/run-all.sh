#!/usr/bin/env bash
# Runs all four fault drills sequentially (each drill resets the compose
# stack with `down -v` and `up --build -d`, so they cannot run in parallel).
#
# Usage: hack/drills/run-all.sh
# Exit code: 0 only when every drill exits 0.
set -uo pipefail
HERE="$(cd "$(dirname "$0")" && pwd)"
DRILLS=(
  "01-scheduler-leader-failover.sh"
  "02-worker-kill.sh"
  "03-etcd-raft-leader-failure.sh"
  "04-postgres-primary-switch.sh"
)
LOG_DIR="$HERE/evidence/run-all-$(date -u +%Y%m%dT%H%M%SZ)"
mkdir -p "$LOG_DIR"

RESULTS=()
FAILED=0
for d in "${DRILLS[@]}"; do
  name="${d%.sh}"
  echo "=== [$name] starting ==="
  START=$(date +%s)
  bash "$HERE/$d" 2>&1 | tee "$LOG_DIR/$name.log"
  RC=${PIPESTATUS[0]}
  DUR=$(( $(date +%s) - START ))
  if [ "$RC" -eq 0 ]; then
    STATUS="PASS"
    echo "=== [$name] PASS (${DUR}s) ==="
  else
    STATUS="FAIL (exit $RC)"
    FAILED=1
    echo "=== [$name] FAIL (exit $RC, ${DUR}s) ==="
  fi
  RESULTS+=("$name|$STATUS|${DUR}s")
done

{
  echo "# drill run-all summary"
  echo
  echo "- Date (UTC): $(date -u +"%Y-%m-%dT%H:%M:%SZ")"
  echo "- Logs: \`$LOG_DIR\`"
  echo
  echo "| Drill | Result | Duration |"
  echo "|---|---|---|"
  for r in "${RESULTS[@]}"; do
    IFS='|' read -r n s t <<< "$r"
    echo "| $n | $s | $t |"
  done
} > "$LOG_DIR/summary.md"
echo
cat "$LOG_DIR/summary.md"
exit "$FAILED"
