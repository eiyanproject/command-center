#!/usr/bin/env bash
# Tests for the host-side scripts. No Proxmox needed: scripts/test/stubs puts
# fake pct, pvesh, pveum, curl ... first on PATH, and a temp folder stands in
# for /etc/pve and for each container's filesystem.
#
#   bash scripts/test/run.sh            # all tests
#   bash scripts/test/run.sh fw         # only tests whose name contains "fw"
set -uo pipefail

HERE=$(cd "$(dirname "$0")" && pwd)
REPO=$(cd "$HERE/../.." && pwd)
FILTER=${1:-}
PASS=0; FAIL=0; FAILED=()

# A fresh fake world for every test.
setup() {
  T=$(mktemp -d)
  export PATH="$HERE/stubs:$ORIG_PATH"
  export STUB_LOG="$T/stub.log" STUB_CT_ROOT="$T/ct" STUB_RELEASE_DIR="$T/release"
  export PVE_DIR="$T/pve" SSH_HOST_KEY="$T/ssh_host_ed25519_key.pub"
  export CC_RELEASE_BASE="https://example.invalid/releases/download/latest"
  export CC_POLL_SLEEP=0 CC_POLL_TRIES=3
  export STUB_NODE=pve1 STUB_READY=1 STUB_TOKEN_VALUE="SECRET-1234-uuid"
  export STUB_USER_EXISTS=0 STUB_ROLE_EXISTS=0 STUB_TOKEN_EXISTS=0 STUB_PING_UP=0
  export STUB_RESOURCES='[]'
  export STUB_CLUSTER_STATUS='[{"type":"cluster","name":"lab"},{"type":"node","name":"pve1","ip":"192.0.2.11","local":1},{"type":"node","name":"pve2","ip":"192.0.2.12","local":0}]'
  unset STUB_PCT_LIST
  mkdir -p "$STUB_CT_ROOT" "$STUB_RELEASE_DIR" "$PVE_DIR/priv" "$PVE_DIR/firewall"
  : > "$STUB_LOG"; : > "$PVE_DIR/priv/authorized_keys"
  echo "ssh-ed25519 AAAAnode1 root@pve1" > "$SSH_HOST_KEY"
  echo "-----BEGIN CERTIFICATE-----" > "$PVE_DIR/pve-root-ca.pem"
  make_release abc1234
}
teardown() { rm -rf "$T"; }

# A release whose binary is a shell script that prints its version.
make_release() {
  printf '#!/bin/sh\necho %s\n' "$1" > "$STUB_RELEASE_DIR/cc-linux-amd64"
  echo "$1" > "$STUB_RELEASE_DIR/version.txt"
  (cd "$STUB_RELEASE_DIR" && sha256sum cc-linux-amd64 version.txt > SHA256SUMS)
}

# A running CT that create-lxc.sh already set up.
make_ct() {  # make_ct CTID HOSTNAME IP
  local d="$STUB_CT_ROOT/$1"
  mkdir -p "$d/etc/cc" "$d/opt/cc" "$d/etc/init.d"
  echo "$2" > "$d/.hostname"; echo "$3" > "$d/.ip"
  sed 's/^CC_PVE_TOKEN_SECRET=.*/CC_PVE_TOKEN_SECRET=old-secret/' "$REPO/deploy/env.example" > "$d/etc/cc/env"
  cp "$REPO/deploy/actions.yaml" "$d/etc/cc/actions.yaml"
  printf '#!/bin/sh\necho old0000\n' > "$d/opt/cc/cc"; chmod +x "$d/opt/cc/cc"
  echo "ssh-ed25519 AAAAgen cc@$2" > "$d/etc/cc/id_ed25519.pub"; echo key > "$d/etc/cc/id_ed25519"
  STUB_PCT_LIST="${STUB_PCT_LIST:-}$1 running $2"$'\n'; export STUB_PCT_LIST
}

t() {  # t NAME FUNCTION
  [[ -n "$FILTER" && "$1" != *"$FILTER"* ]] && return
  setup
  # Not in `if` or `||`: bash ignores set -e there, so only the last
  # line of a test could fail it.
  local rc; ( set -e; "$2" ) > "$T/out" 2>&1; rc=$?
  if [[ $rc -eq 0 ]]; then PASS=$((PASS+1)); echo "ok   $1"
  else FAIL=$((FAIL+1)); FAILED+=("$1"); echo "FAIL $1"; sed 's/^/     | /' "$T/out" | tail -25; fi
  teardown
}
expect() { "$@" || { echo "expected: $*"; return 1; }; }
has()    { grep -qF -- "$2" "$1" || { echo "expected $1 to contain: $2"; return 1; }; }
hasnt()  { ! grep -qF -- "$2" "$1" || { echo "expected $1 NOT to contain: $2"; return 1; }; }

ORIG_PATH=$PATH
# shellcheck source=../lib.sh
source "$REPO/scripts/lib.sh"

# ---- lib.sh ----------------------------------------------------------------
test_auth_key_added() {
  auth_key_apply "$PVE_DIR/priv/authorized_keys" cc-a 192.0.2.202 "ssh-ed25519 AAAAtest"
  expect [ "$(cat "$PVE_DIR/priv/authorized_keys")" = 'from="192.0.2.202",no-agent-forwarding,no-port-forwarding,no-X11-forwarding ssh-ed25519 AAAAtest cc@cc-a' ]
}
test_auth_key_replaced_not_duplicated() {
  f="$PVE_DIR/priv/authorized_keys"
  printf 'ssh-rsa AAAAother root@pve2\nfrom="192.0.2.9" ssh-ed25519 AAAAold cc@cc-a\n' > "$f"
  auth_key_apply "$f" cc-a 192.0.2.202 "ssh-ed25519 AAAAnew"
  expect [ "$(wc -l < "$f")" -eq 2 ]
  expect [ "$(head -1 "$f")" = "ssh-rsa AAAAother root@pve2" ]
  has "$f" "ssh-ed25519 AAAAnew cc@cc-a"; hasnt "$f" AAAAold
  cp "$f" "$T/before"; auth_key_apply "$f" cc-a 192.0.2.202 "ssh-ed25519 AAAAnew"
  expect cmp -s "$f" "$T/before"
}
test_fw_file_network() {
  fw_file 192.0.2.202/24 > "$T/fw"
  has "$T/fw" "-source 192.0.2.0/24"; has "$T/fw" "-dport 8090"; has "$T/fw" "enable: 1"
}
test_env_missing_keys() {
  printf 'A=1\n# B=2\nC=3\n' > "$T/ex"; printf 'A=x\n' > "$T/env"
  expect [ "$(env_missing_keys "$T/ex" "$T/env" | tr '\n' ' ')" = "B C " ]
}
test_fetch_release_ok() {
  mkdir "$T/dl"; expect [ "$(fetch_release "$T/dl")" = abc1234 ]
  expect [ -f "$T/dl/cc-linux-amd64" ]
}
test_fetch_release_bad_hash() {
  echo tampered >> "$STUB_RELEASE_DIR/cc-linux-amd64"; mkdir "$T/dl"
  if fetch_release "$T/dl"; then echo "should have failed"; return 1; fi
  expect [ ! -e "$T/dl/cc-linux-amd64" ]
}
test_json_nodes() {
  expect [ "$(json_nodes <<<"$STUB_CLUSTER_STATUS" | tr '\n' ';')" = "pve1 192.0.2.11 1;pve2 192.0.2.12 0;" ]
}

t auth_key_added                 test_auth_key_added
t auth_key_replaced_not_duplicated test_auth_key_replaced_not_duplicated
t fw_file_network                test_fw_file_network
t env_missing_keys               test_env_missing_keys
t fetch_release_ok               test_fetch_release_ok
t fetch_release_bad_hash         test_fetch_release_bad_hash
t json_nodes                     test_json_nodes

# Script tests live next to this file, one per script.
for f in "$HERE"/test-*.sh; do [[ -e "$f" ]] && source "$f"; done

echo
echo "$PASS passed, $FAIL failed"
[[ $FAIL -eq 0 ]] || { printf '  %s\n' "${FAILED[@]}"; exit 1; }
