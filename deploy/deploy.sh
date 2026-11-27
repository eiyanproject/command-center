#!/bin/sh
# Run on the dev PC. Builds the static binary and updates the instances ONE AT A TIME:
# keep cc.prev, install, restart, poll /readyz, roll back on failure, and only touch the
# next instance if this one came up healthy. Prints the plan; changes nothing without --yes.
#
#   ./deploy/deploy.sh [--yes] cc-pve1=192.0.2.202 cc-pve2=192.0.2.203
set -eu
YES=no; [ "${1:-}" = "--yes" ] && { YES=yes; shift; }
[ $# -ge 1 ] || { echo "usage: $0 [--yes] name=ip [name=ip ...]" >&2; exit 1; }
cd "$(dirname "$0")/.."

VERSION=$(git describe --tags --always --dirty 2>/dev/null || echo dev)
echo "Build: GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -ldflags='-s -w -X main.version=$VERSION' -o dist/cc ./cmd/cc"
if [ "$YES" = yes ]; then
  mkdir -p dist
  GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -ldflags="-s -w -X main.version=$VERSION" -o dist/cc ./cmd/cc
fi

for pair in "$@"; do
  name=${pair%%=*}; ip=${pair#*=}
  echo "== $name ($ip)"
  if [ "$YES" != yes ]; then
    echo "  would: scp dist/cc root@$ip:/opt/cc/cc.new; mv cc cc.prev; mv cc.new cc; rc-service cc restart; poll http://$ip:8090/readyz; rollback on failure"
    continue
  fi
  scp dist/cc "root@$ip:/opt/cc/cc.new"
  ssh "root@$ip" 'chmod 0755 /opt/cc/cc.new && cp -f /opt/cc/cc /opt/cc/cc.prev && mv /opt/cc/cc.new /opt/cc/cc && rc-service cc restart'
  ok=no
  for i in 1 2 3 4 5 6 7 8 9 10; do
    sleep 3
    if ssh "root@$ip" 'wget -qO- http://127.0.0.1:8090/readyz >/dev/null 2>&1'; then ok=yes; break; fi
  done
  if [ "$ok" != yes ]; then
    echo "!! $name did not become ready; rolling back to cc.prev and stopping here"
    ssh "root@$ip" 'cp -f /opt/cc/cc.prev /opt/cc/cc && rc-service cc restart'
    exit 1
  fi
  echo "   ready"
done
echo "Done."
