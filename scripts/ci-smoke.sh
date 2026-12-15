#!/usr/bin/env bash
# Builds cc, starts the demo (a fake cluster: no Proxmox, no SSH) and runs
# scripts/smoke.sh against it. For CI (the smoke job in ci.yml) and locally:
#
#   docker run --rm -v "$PWD:/w" -w /w golang:latest bash scripts/ci-smoke.sh
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d)
(cd "$root" && go build -o "$work/cc" ./cmd/cc)
"$work/cc" demo >"$work/cc.log" 2>&1 &
pid=$!
trap 'kill $pid 2>/dev/null || true' EXIT
if ! "$root/scripts/smoke.sh" http://127.0.0.1:8090; then
  echo "--- cc log (last 20 lines)"
  tail -20 "$work/cc.log"
  exit 1
fi
