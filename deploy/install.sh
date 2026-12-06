#!/bin/sh
# Run INSIDE the Alpine CT. scripts/create-lxc.sh pushes and runs it for you. Idempotent. Prints the plan; changes
# nothing without --yes (same convention as the monitoring scripts).
#
#   ./install.sh [--yes]        expects ./cc, ./cc.openrc, ./env.example, ./actions.yaml next to it
set -eu
YES=no; [ "${1:-}" = "--yes" ] && YES=yes
here=$(cd "$(dirname "$0")" && pwd)

say() { printf '%s\n' "$*"; }
run() { if [ "$YES" = yes ]; then "$@"; else say "  would run: $*"; fi; }

for f in cc cc.openrc env.example actions.yaml; do
  [ -f "$here/$f" ] || { say "install: missing $here/$f" >&2; exit 1; }
done
say "Plan:"
run apk add --no-cache ca-certificates tzdata openssh-client openssh-keygen
id cc >/dev/null 2>&1 || run adduser -D -H -s /sbin/nologin cc
run mkdir -p /opt/cc /var/lib/cc/backup /etc/cc
run install -m 0755 "$here/cc" /opt/cc/cc
run install -m 0755 "$here/cc.openrc" /etc/init.d/cc
# config files are only created if missing: an update must never overwrite your secrets
[ -f /etc/cc/env ] || run install -m 0600 -o cc -g cc "$here/env.example" /etc/cc/env
[ -f /etc/cc/actions.yaml ] || run install -m 0644 "$here/actions.yaml" /etc/cc/actions.yaml
run chown -R cc:cc /var/lib/cc
run chmod 0750 /var/lib/cc /var/lib/cc/backup
run rc-update add cc default
if [ "$YES" = yes ]; then
  say "Done. Next (once):"
  say "  1. edit /etc/cc/env (node IPs, token), put id_ed25519 + known_hosts + pve-ca.pem in /etc/cc (chmod 0600 the key, owner cc)"
  say "  2. su -s /bin/sh cc -c 'set -a; . /etc/cc/env; /opt/cc/cc adduser <name>'   (prints the TOTP URI once)"
  say "  3. rc-service cc restart && wget -qO- http://127.0.0.1:8090/readyz"
else
  say "Re-run with --yes to apply."
fi
