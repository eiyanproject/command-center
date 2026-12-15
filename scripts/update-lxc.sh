#!/usr/bin/env bash
# Updates this node's command-center instance to the binary GitHub built for
# the "latest" release:
#   1. pulls this checkout (the host-side scripts) and re-runs the new copy
#   2. downloads the release and checks its checksum (stops here if bad)
#   3. optional snapshot of the CT
#   4. swaps the binary (keeping cc.prev), restarts, waits for /readyz
#   5. if it does not come up: puts cc.prev back, restarts, exits non-zero
# Never touches /etc/cc/env, actions.yaml, secret.key or the database. New
# settings in deploy/env.example are listed, not added.
#
# RUN THIS ON THE PROXMOX HOST, on each node. Standalone works too - it makes
# /home/scripts/command-center a checkout of the repo (in place):
#
#   mkdir -p /home/scripts/command-center && cd /home/scripts/command-center
#   curl -fsSLO https://raw.githubusercontent.com/eiyanproject/command-center/main/scripts/update-lxc.sh
#   bash update-lxc.sh                       # plan only
#   bash update-lxc.sh --snapshot --yes      # rollback point, then update
#
# After that: /home/scripts/command-center/scripts/update-lxc.sh --yes
# The CT is found by its /etc/cc/env; pass --ctid if this node has more than one.
set -euo pipefail

main() {
SCRIPT_PATH=$0
ORIG_ARGS=("$@")
HERE=$(cd "$(dirname "$0")" && pwd)
if [[ -f "$HERE/lib.sh" ]]; then
  # shellcheck source=lib.sh
  source "$HERE/lib.sh"
else
  # Downloaded on its own: borrow lib.sh from GitHub just long enough to make
  # the checkout (ensure_checkout below), then the checkout's copy takes over.
  LIB=$(mktemp)
  curl -fsSL -o "$LIB" "${CC_RAW_BASE:-https://raw.githubusercontent.com/eiyanproject/command-center/${CC_BRANCH:-main}/scripts}/lib.sh"     || { echo "error: could not download lib.sh from GitHub" >&2; rm -f "$LIB"; exit 1; }
  # shellcheck source=lib.sh
  source "$LIB"; rm -f "$LIB"
fi

report_failures
CTID=""; SNAPSHOT="no"; CONFIRM="no"; SELF_PULL="yes"
while [[ $# -gt 0 ]]; do
  case "$1" in
    --ctid)     CTID="$2"; shift 2 ;;
    --snapshot) SNAPSHOT="yes"; shift ;;
    --yes)      CONFIRM="yes"; shift ;;
    --no-self-pull) SELF_PULL="no"; shift ;;
    -h|--help)  sed -n '2,21p' "$SCRIPT_PATH"; exit 0 ;;
    *) die "unknown argument: $1" ;;
  esac
done

ensure_checkout "$SCRIPT_PATH" "${ORIG_ARGS[@]}"
ROOT=$(cd "$(dirname "$SCRIPT_PATH")/.." && pwd)
command -v pct >/dev/null || die "pct not found - run this on the Proxmox host"

if [[ "$CONFIRM" == yes && "$SELF_PULL" == yes ]]; then
  self_pull "$ROOT" "$ROOT/scripts/update-lxc.sh" "${ORIG_ARGS[@]}"
fi

# ---- find the instance -----------------------------------------------------
if [[ -z "$CTID" ]]; then
  found=()
  while read -r id; do
    pct exec "$id" -- test -f /etc/cc/env 2>/dev/null && found+=("$id")
  done < <(pct list 2>/dev/null | awk 'NR > 1 && $2 == "running" {print $1}')
  [[ ${#found[@]} -eq 1 ]] || die "found ${#found[@]} command-center CTs on this node (${found[*]:-none}) - pass --ctid"
  CTID=${found[0]}
fi
[[ "$(pct status "$CTID" 2>/dev/null)" == "status: running" ]] || die "CT $CTID is not running"
pct exec "$CTID" -- test -f /etc/cc/env || die "CT $CTID has no /etc/cc/env - set it up with create-lxc.sh"

H=$(pct config "$CTID" | awk '/^hostname:/ {print $2}')
CURRENT=$(pct exec "$CTID" -- /opt/cc/cc version 2>/dev/null || echo "?")
DL=$(mktemp -d); trap 'rm -rf "$DL"' EXIT
LATEST=$(curl -fsSL "$CC_RELEASE_BASE/version.txt" 2>/dev/null | tr -d '[:space:]' || true)
pct exec "$CTID" -- cat /etc/cc/env > "$DL/env.ct"
MISSING=$(env_missing_keys "$ROOT/deploy/env.example" "$DL/env.ct" | tr '\n' ' ')
SNAPNAME="pre_cc_update_$(date +%Y%m%d_%H%M)"

cat <<PLAN

  Plan
  ----
  instance      CT $CTID ($H)
  version       $CURRENT -> ${LATEST:-? (release not reachable)}$( [[ -n "$LATEST" && "$CURRENT" == "$LATEST" ]] && echo "  (up to date - --yes re-installs it)" )
  snapshot      $( [[ "$SNAPSHOT" == yes ]] && echo "$SNAPNAME" || echo "none (pass --snapshot for a rollback point)" )
  config        not touched$( [[ -n "$MISSING" ]] && echo "; new settings you may want in /etc/cc/env: $MISSING(see deploy/env.example)" )

PLAN
if [[ "$CONFIRM" != yes ]]; then
  echo "  Dry run. Nothing was changed. Re-run with --yes to apply."
  exit 0
fi

# ---- download first: a bad release stops before anything is touched -------
say "Downloading the release"
VERSION=$(fetch_release "$DL") || die "could not get a verified release - nothing was changed"
echo "  $VERSION, checksum ok"

if [[ "$SNAPSHOT" == yes ]]; then
  say "Snapshot $SNAPNAME"
  pct snapshot "$CTID" "$SNAPNAME" --description "before command-center update ($CURRENT -> $VERSION)"
fi

# ---- swap ------------------------------------------------------------------
say "Installing $VERSION in CT $CTID"
pct push "$CTID" "$DL/cc-linux-amd64" /opt/cc/cc.new
pct push "$CTID" "$ROOT/deploy/cc.openrc" /etc/init.d/cc
pct exec "$CTID" -- sh -c 'chmod 0755 /opt/cc/cc.new /etc/init.d/cc && cp -f /opt/cc/cc /opt/cc/cc.prev && mv -f /opt/cc/cc.new /opt/cc/cc'
pct exec "$CTID" -- rc-service cc restart >/dev/null
if ! wait_ready "$CTID"; then
  pct exec "$CTID" -- sh -c 'cp -f /opt/cc/cc.prev /opt/cc/cc'
  pct exec "$CTID" -- rc-service cc restart >/dev/null || true
  die "$VERSION did not answer /readyz - rolled back to $CURRENT. Logs: pct exec $CTID -- tail -50 /var/log/messages"
fi
echo "  ready: $CURRENT -> $VERSION"

# ---- after-update check ----------------------------------------------------
# Read-only, from this host (the CT has no curl). It never rolls back by
# itself: a failure here leaves $VERSION running and says how to go back.
say "After-update check"
CT_IP=$(pct config "$CTID" | sed -nE 's/^net0:.*ip=([0-9.]+)\/.*/\1/p')
if ! "${CC_SMOKE:-$ROOT/scripts/smoke.sh}" "http://${CT_IP}:$CC_PORT"; then
  if [[ "$SNAPSHOT" == yes ]]; then
    back="pct rollback $CTID $SNAPNAME"
  else
    back="pct exec $CTID -- sh -c 'cp -f /opt/cc/cc.prev /opt/cc/cc && rc-service cc restart'"
  fi
  die "the after-update check failed (the FAIL line above); $VERSION is still running. To go back: $back"
fi

if [[ "$SNAPSHOT" == yes ]]; then
  cat <<SNAP

  Roll back:         pct rollback $CTID $SNAPNAME
  Delete when happy: pct delsnapshot $CTID $SNAPNAME
  (snapshots older than 14 days raise a monitoring alert)
SNAP
fi
}

main "$@"
