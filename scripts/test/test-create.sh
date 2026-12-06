# Tests for scripts/create-lxc.sh. Sourced by run.sh (uses its t/has/expect).
# shellcheck shell=bash

create() { bash "$REPO/scripts/create-lxc.sh" --ctid 202 --hostname cc-a --ip 192.0.2.202/24 --gw 192.0.2.1 --no-self-pull "$@"; }
CT202() { echo "$STUB_CT_ROOT/202$1"; }

# The mon LXC this node's homelab-monitoring runs in.
make_mon() {
  local d="$STUB_CT_ROOT/201"; mkdir -p "$d/srv/monitoring"
  echo mon-a > "$d/.hostname"; echo 192.0.2.201 > "$d/.ip"
  printf 'PEER_IP=192.0.2.200\n' > "$d/srv/monitoring/.env"
  STUB_PCT_LIST="${STUB_PCT_LIST:-}201 running mon-a"$'\n'; export STUB_PCT_LIST
}

test_create_dry_run_changes_nothing() {
  create --metrics http://192.0.2.201:8428 > "$T/run"
  has "$T/run" "Dry run"
  hasnt "$STUB_LOG" "pct create"; hasnt "$STUB_LOG" "pveum user add"; hasnt "$STUB_LOG" "token add"
  hasnt "$STUB_LOG" "pct push"
  expect [ ! -s "$PVE_DIR/priv/authorized_keys" ]; expect [ ! -e "$PVE_DIR/firewall/202.fw" ]
}

test_create_sets_everything_up() {
  create --metrics http://192.0.2.201:8428 --yes > "$T/run" 2>&1
  e=$(CT202 /etc/cc/env)
  has "$e" "CC_NODE_NAME=cc-a"; has "$e" "CC_LOCAL_PVE=pve1"
  has "$e" "CC_PVE_NODES=pve1=192.0.2.11,pve2=192.0.2.12"
  has "$e" "CC_PVE_TOKEN_ID=cc@pve!cc-a"; has "$e" "CC_METRICS_URLS=http://192.0.2.201:8428"
  has "$STUB_LOG" "pveum user token add cc@pve cc-a --privsep 1"
  has "$STUB_LOG" "pveum acl modify /vms --tokens cc@pve!cc-a --roles CommandCenter"
  has "$STUB_LOG" "pveum acl modify /nodes --tokens cc@pve!cc-a --roles CommandCenter"
  # privsep token = token ACLs AND user ACLs: the user needs the role too
  has "$STUB_LOG" "pveum acl modify /vms --users cc@pve --roles CommandCenter"
  has "$STUB_LOG" "pveum acl modify /nodes --users cc@pve --roles CommandCenter"
  has "$(CT202 /etc/cc/known_hosts)" "192.0.2.11,pve1 ssh-ed25519 AAAAnode1"
  has "$(CT202 /etc/cc/known_hosts)" "192.0.2.12,pve2 ssh-ed25519 AAAAkey-192.0.2.12"
  has "$(CT202 /etc/cc/pve-ca.pem)" "BEGIN CERTIFICATE"
  has "$PVE_DIR/priv/authorized_keys" 'from="192.0.2.202",no-agent-forwarding,no-port-forwarding,no-X11-forwarding ssh-ed25519 AAAAgen cc@cc-a'
  has "$PVE_DIR/firewall/202.fw" "-source 192.0.2.0/24"
  has "$(CT202 /.net0)" "firewall=1"
  has "$(CT202 /opt/cc/cc)" "abc1234"
  has "$T/run" "adduser"; has "$T/run" "Enter a setup key"; hasnt "$T/run" "scan it"
}

test_create_never_prints_secret() {
  create --metrics http://192.0.2.201:8428 --yes > "$T/run" 2>&1
  hasnt "$T/run" "SECRET-1234"
  has "$(CT202 /etc/cc/env)" "CC_PVE_TOKEN_SECRET=SECRET-1234-uuid"
}

test_create_rerun_skips_done_steps() {
  make_ct 202 cc-a 192.0.2.202
  export STUB_USER_EXISTS=1 STUB_ROLE_EXISTS=1 STUB_TOKEN_EXISTS=1 STUB_TOKEN_NAME=cc-a
  auth_key_apply "$PVE_DIR/priv/authorized_keys" cc-a 192.0.2.202 "ssh-ed25519 AAAAgen"
  create --metrics http://192.0.2.201:8428 --yes > "$T/run" 2>&1
  hasnt "$STUB_LOG" "pct create"; hasnt "$STUB_LOG" "token add"; hasnt "$STUB_LOG" "token remove"
  hasnt "$STUB_LOG" "ssh-keygen"; hasnt "$STUB_LOG" "pveum user add"
  expect [ "$(wc -l < "$PVE_DIR/priv/authorized_keys")" -eq 1 ]
  has "$(CT202 /etc/cc/env)" "CC_PVE_TOKEN_SECRET=old-secret"
  has "$(CT202 /.net0)" "hwaddr=BC:24:11:00:00:01"
}

test_create_recreates_token_without_secret() {
  make_ct 202 cc-a 192.0.2.202
  sed -i 's/^CC_PVE_TOKEN_SECRET=.*/CC_PVE_TOKEN_SECRET=/' "$(CT202 /etc/cc/env)"
  export STUB_USER_EXISTS=1 STUB_ROLE_EXISTS=1 STUB_TOKEN_EXISTS=1 STUB_TOKEN_NAME=cc-a
  create --metrics http://192.0.2.201:8428 > "$T/plan"
  has "$T/plan" "recreate"
  create --metrics http://192.0.2.201:8428 --yes > "$T/run" 2>&1
  has "$STUB_LOG" "pveum user token remove cc@pve cc-a"
  has "$(CT202 /etc/cc/env)" "CC_PVE_TOKEN_SECRET=SECRET-1234-uuid"
}

test_create_disables_monitor_token_line() {
  create --metrics http://192.0.2.201:8428 --yes > "$T/run" 2>&1
  has "$(CT202 /etc/cc/env)" "# CC_MONITOR_TOKEN_FILE="
  if grep -q "^CC_MONITOR_TOKEN_FILE=" "$(CT202 /etc/cc/env)"; then echo "monitor token line still active"; return 1; fi
}

test_create_dies_without_metrics() {
  if create --yes > "$T/run" 2>&1; then echo "should have failed"; return 1; fi
  has "$T/run" "--metrics"; hasnt "$STUB_LOG" "pct create"
}

test_create_metrics_from_monitoring() {
  make_mon
  create --yes > "$T/run" 2>&1
  has "$(CT202 /etc/cc/env)" "CC_METRICS_URLS=http://192.0.2.201:8428,http://192.0.2.200:8428"
}

test_create_vmid_taken_elsewhere() {
  export STUB_RESOURCES='[{"vmid":202,"node":"pve2","name":"something","type":"lxc"}]'
  if create --metrics http://x:8428 --yes > "$T/run" 2>&1; then echo "should have failed"; return 1; fi
  has "$T/run" "202"; hasnt "$STUB_LOG" "pct create"
}

test_create_dies_when_not_ready() {
  export STUB_READY=0
  if create --metrics http://x:8428 --yes > "$T/run" 2>&1; then echo "should have failed"; return 1; fi
  has "$T/run" "readyz"
}

t create_dry_run_changes_nothing        test_create_dry_run_changes_nothing
t create_sets_everything_up             test_create_sets_everything_up
t create_never_prints_secret            test_create_never_prints_secret
t create_rerun_skips_done_steps         test_create_rerun_skips_done_steps
t create_recreates_token_without_secret test_create_recreates_token_without_secret
t create_disables_monitor_token_line    test_create_disables_monitor_token_line
t create_dies_without_metrics           test_create_dies_without_metrics
t create_metrics_from_monitoring        test_create_metrics_from_monitoring
t create_vmid_taken_elsewhere           test_create_vmid_taken_elsewhere
t create_dies_when_not_ready            test_create_dies_when_not_ready

# Downloaded on its own with curl, as the README says: no lib.sh next to it.
test_create_standalone_download() {
  mkdir -p "$T/command-center"; cp "$REPO/scripts/create-lxc.sh" "$T/command-center/"
  cp "$REPO/scripts/lib.sh" "$STUB_RELEASE_DIR/lib.sh"      # what raw GitHub would serve
  export CC_RAW_BASE="https://example.invalid/raw" CC_REPO_URL="$REPO"
  bash "$T/command-center/create-lxc.sh" --ctid 202 --hostname cc-a --ip 192.0.2.202/24 --gw 192.0.2.1 --metrics http://x:8428 > "$T/run" 2>&1 || { cat "$T/run"; return 1; }
  has "$T/run" "Dry run"
  expect [ -e "$T/command-center/.git" ]; expect [ -f "$T/command-center/scripts/lib.sh" ]
}
t create_standalone_download            test_create_standalone_download

# Second instance: cc@pve and the role exist (made by the first), the token is
# new. The plan line used to end on a false [[ ]] and set -e stopped silently.
test_create_second_instance_plan() {
  export STUB_USER_EXISTS=1 STUB_ROLE_EXISTS=1 STUB_TOKEN_EXISTS=0
  create --metrics http://192.0.2.201:8428 > "$T/run" 2>&1 || { cat "$T/run"; return 1; }
  has "$T/run" "create cc@pve!cc-a"; has "$T/run" "Dry run"
  hasnt "$T/run" "user cc@pve,"
}
t create_second_instance_plan    test_create_second_instance_plan

# A step that fails without a message of its own must still say where.
test_create_names_silent_failure() {
  mkdir -p "$T/bin"; printf '#!/usr/bin/env bash\nexit 3\n' > "$T/bin/pveam"; chmod +x "$T/bin/pveam"
  export PATH="$T/bin:$PATH"
  if create --metrics http://192.0.2.201:8428 > "$T/run" 2>&1; then echo "should have failed"; return 1; fi
  has "$T/run" "create-lxc.sh line"
}
t create_names_silent_failure    test_create_names_silent_failure
