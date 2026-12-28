#!/usr/bin/env bash
# Validate Grafana dashboards against the exported metric catalog.
set -euo pipefail
cd "$(dirname "$0")/../.."
PY=""
for cand in python python3; do
  if command -v "$cand" >/dev/null 2>&1 && "$cand" -c 'import sys' >/dev/null 2>&1; then
    PY="$cand"
    break
  fi
done
if [ -z "$PY" ]; then
  echo "validate-dashboards: no working python interpreter found" >&2
  exit 1
fi
exec "$PY" scripts/ci/validate_dashboards.py
