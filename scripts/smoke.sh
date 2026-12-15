#!/usr/bin/env bash
# After-update check for Command Center: read-only, no login.
#
#   scripts/smoke.sh http://192.168.0.x:8090
#
# One line per check, "ok <check>" or "FAIL <check>: <why>"; exit 0 only if
# every check passed, 1 if one failed, 2 on bad usage. update-lxc.sh runs it
# last (its own /readyz rollback is unchanged); CI runs it against the demo
# (`cc demo`). /readyz is the real read: it answers only once a PVE node has.
# SMOKE_WAIT: seconds to wait for health (default 60).
set -uo pipefail

[[ $# -eq 1 ]] || { echo "usage: smoke.sh <base-url>" >&2; exit 2; }
BASE=${1%/}
WAIT=${SMOKE_WAIT:-60}
OK=0 FAILED=0

pass() { echo "ok $1"; OK=$((OK + 1)); }
fail() { echo "FAIL $1: $2"; FAILED=$((FAILED + 1)); }
get() { curl -fsS -m 10 "$1" 2>/dev/null; }

# check NAME URL [MARKER]: 2xx and, when given, MARKER in the body.
check() {
  local body
  if ! body=$(get "$2"); then fail "$1" "$2 did not answer 2xx"; return; fi
  if [[ -n "${3:-}" && "$body" != *"$3"* ]]; then fail "$1" "$2 has no '$3'"; return; fi
  pass "$1"
}

# wait_health URL: retry every 3 s until it answers 2xx or WAIT runs out.
wait_health() {
  local end=$((SECONDS + WAIT)) body
  while :; do
    get "$1" >/dev/null && { pass health; return; }
    if ((SECONDS >= end)); then
      body=$(curl -sS -m 10 "$1" 2>&1 | head -c 300)
      fail health "$1 not ready within ${WAIT}s: ${body:-no answer}"
      return
    fi
    sleep 3
  done
}

wait_health "$BASE/readyz"
if ((FAILED == 0)); then
  health=$(get "$BASE/healthz") || health=""
  version=$(grep -o '"version": *"[^"]*"' <<<"$health" | head -1)
  version=${version#*:}; version=${version//[\" ]/}
  if [[ -n "$version" ]]; then pass "version $version"; else fail version "$BASE/healthz has no version"; fi
  check main-page "$BASE/" "<title>Command Center"
  check metrics "$BASE/metrics" "cc_build_info{"
fi

echo "smoke: $OK ok, $FAILED failed"
((FAILED == 0))
