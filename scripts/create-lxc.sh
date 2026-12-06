#!/usr/bin/env bash
# Creates and fully sets up this node's command-center instance: the Alpine
# LXC, the program (the binary GitHub built for the "latest" release), its
# Proxmox API token, its SSH key, the pinned host keys, the cluster CA,
# /etc/cc/env and a firewall rule. Each step is skipped if already done, so
# re-running it on a working instance changes nothing it does not need to.
#
# RUN THIS ON THE PROXMOX HOST, once per node (each node runs its own
# instance). Standalone works too - it makes /home/scripts/command-center a
# checkout of the repo (in place) and carries on from there:
#
#   mkdir -p /home/scripts/command-center && cd /home/scripts/command-center
#   curl -fsSLO https://raw.githubusercontent.com/eiyanproject/command-center/main/scripts/create-lxc.sh
#   bash create-lxc.sh --ctid 202 --hostname cc-a --ip 192.0.2.202/24 --gw 192.0.2.1          # plan only
#   bash create-lxc.sh --ctid 202 --hostname cc-a --ip 192.0.2.202/24 --gw 192.0.2.1 --yes    # do it
#
# Options:
#   --metrics URLS   VictoriaMetrics, comma-separated, local store first.
#                    Default: this node's mon LXC, then its peer.
#   --storage S      rootfs storage (local-lvm)      --bridge B   (vmbr0)
#   --yes            apply; without it you get the plan and nothing changes
#
# Afterwards, create your login (it shows the TOTP setup once):
#   pct exec <ctid> -- su -s /bin/sh cc -c 'set -a; . /etc/cc/env; /opt/cc/cc adduser <name>'
#
# CC_HOST_DIR=/some/where picks another folder for the checkout.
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
CTID=""; H=""; IPC=""; GW=""; METRICS=""; STORAGE="local-lvm"; BRIDGE="vmbr0"
CONFIRM="no"; SELF_PULL="yes"
while [[ $# -gt 0 ]]; do
  case "$1" in
    --ctid)     CTID="$2"; shift 2 ;;
    --hostname) H="$2"; shift 2 ;;
    --ip)       IPC="$2"; shift 2 ;;
    --gw)       GW="$2"; shift 2 ;;
    --metrics)  METRICS="$2"; shift 2 ;;
    --storage)  STORAGE="$2"; shift 2 ;;
    --bridge)   BRIDGE="$2"; shift 2 ;;
    --yes)      CONFIRM="yes"; shift ;;
    --no-self-pull) SELF_PULL="no"; shift ;;
    -h|--help)  sed -n '2,28p' "$SCRIPT_PATH"; exit 0 ;;
    *) die "unknown argument: $1" ;;
  esac
done

ensure_checkout "$SCRIPT_PATH" "${ORIG_ARGS[@]}"
ROOT=$(cd "$(dirname "$SCRIPT_PATH")/.." && pwd)

command -v pct >/dev/null || die "pct not found - run this on the Proxmox host"
[[ "$CTID" =~ ^[0-9]+$ ]] || die "--ctid is required (a number)"
[[ "$H" =~ ^[a-z0-9][a-z0-9-]*$ ]] || die "--hostname is required (lowercase letters, digits, -)"
[[ "$IPC" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+/[0-9]+$ ]] || die "--ip is required, with the prefix (e.g. 192.0.2.202/24)"
[[ -n "$GW" ]] || die "--gw is required"
IP=${IPC%/*}

if [[ "$CONFIRM" == yes && "$SELF_PULL" == yes ]]; then
  self_pull "$ROOT" "$ROOT/scripts/create-lxc.sh" "${ORIG_ARGS[@]}"
fi

# ---- what is already there (read-only) -------------------------------------
NODES=$(pvesh get /cluster/status --output-format json | json_nodes)
NODE=$(awk '$3 == 1 {print $1}' <<<"$NODES")
[[ -n "$NODE" ]] || die "could not tell which cluster node this is (pvesh get /cluster/status)"
PVE_NODES=$(awk '{printf "%s%s=%s", (NR>1?",":""), $1, $2}' <<<"$NODES")

CT_EXISTS=no
if pct status "$CTID" >/dev/null 2>&1; then
  have=$(pct config "$CTID" | awk '/^hostname:/ {print $2}')
  [[ "$have" == "$H" ]] || die "CT $CTID already exists here and is '$have', not '$H' - pick another --ctid"
  CT_EXISTS=yes
else
  owner=$(pvesh get /cluster/resources --type vm --output-format json | json_guests | awk -v id="$CTID" '$1 == id {print $2 " (" $3 ")"}')
  [[ -z "$owner" ]] || die "VMID $CTID is already used in the cluster, on $owner"
  ! ping -c1 -W1 "$IP" >/dev/null 2>&1 || die "$IP already answers ping - pick another --ip"
  TEMPLATE=$(pveam list local 2>/dev/null | awk '/alpine-3\.[0-9]+-default/ {print $1}' | sort -V | tail -1)
  [[ -n "$TEMPLATE" ]] || die "no Alpine template: run  pveam update && pveam available | grep alpine  then  pveam download local <name>"
fi

ct_has() { [[ "$CT_EXISTS" == yes ]] && pct exec "$CTID" -- sh -c "$1" >/dev/null 2>&1; }

if [[ -z "$METRICS" ]]; then
  mon=""
  while read -r id _; do
    [[ "$id" =~ ^[0-9]+$ && "$id" != "$CTID" ]] || continue
    pct exec "$id" -- test -f /srv/monitoring/.env 2>/dev/null && { mon=$id; break; }
  done < <(pct list 2>/dev/null | awk 'NR > 1 && $2 == "running" {print $1, $3}')
  [[ -n "$mon" ]] || die "no homelab-monitoring LXC found on this node - pass --metrics http://<victoriametrics>:8428[,http://<peer>:8428]"
  mon_ip=$(pct exec "$mon" -- hostname -I 2>/dev/null | awk '{print $1}')
  peer=$(pct exec "$mon" -- sh -c "grep -E '^PEER_IP=' /srv/monitoring/.env | head -1 | cut -d= -f2-" 2>/dev/null | tr -d '"' || true)
  [[ -n "$mon_ip" ]] || die "could not read the IP of mon LXC $mon - pass --metrics"
  METRICS="http://$mon_ip:8428${peer:+,http://$peer:8428}"
fi

USER_EXISTS=no; ROLE_EXISTS=no; TOKEN_EXISTS=no; SECRET_SET=no; KEY_EXISTS=no
pveum user list --output-format json 2>/dev/null | grep -q '"userid":"cc@pve"' && USER_EXISTS=yes
pveum role list --output-format json 2>/dev/null | grep -q '"roleid":"CommandCenter"' && ROLE_EXISTS=yes
[[ $USER_EXISTS == yes ]] && pveum user token list cc@pve --output-format json 2>/dev/null | grep -q "\"tokenid\":\"$H\"" && TOKEN_EXISTS=yes
ct_has "grep -qE '^CC_PVE_TOKEN_SECRET=.+' /etc/cc/env" && SECRET_SET=yes
ct_has "test -f /etc/cc/id_ed25519" && KEY_EXISTS=yes
if [[ $TOKEN_EXISTS == yes && $SECRET_SET == yes ]]; then token_plan="cc@pve!$H exists, secret in the CT - keep"
elif [[ $TOKEN_EXISTS == yes ]]; then token_plan="cc@pve!$H exists but the CT has no secret - recreate it"
else
  token_plan="create cc@pve!$H"
  if [[ $USER_EXISTS == no ]]; then token_plan+=", user cc@pve"; fi
  if [[ $ROLE_EXISTS == no ]]; then token_plan+=", role CommandCenter"; fi
fi
DC_FW=OFF; grep -qE '^enable:[[:space:]]*1' "$PVE_DIR/firewall/cluster.fw" 2>/dev/null && DC_FW=on

cat <<PLAN

  Plan
  ----
  node          $NODE   (cluster: $PVE_NODES)
  container     $CTID $H $IPC gw $GW  - $( [[ $CT_EXISTS == yes ]] && echo "exists, keep" || echo "create from ${TEMPLATE##*/} (1 core, 128 MB, 1 GB on $STORAGE)" )
  program       latest release from GitHub, checksum verified, installed with deploy/install.sh
  API token     $token_plan
  SSH key       $( [[ $KEY_EXISTS == yes ]] && echo "exists in the CT - keep" || echo "generate inside the CT" ); authorized_keys line cc@$H, from="$IP" only
  host keys     pinned from Proxmox's own copies, for: $(awk '{printf "%s ", $1}' <<<"$NODES")
  config        /etc/cc/env: node $H, metrics $METRICS; monitoring API off
  firewall      CT $CTID: port $CC_PORT from $(cidr_network "$IPC") only; datacenter firewall: $DC_FW$( [[ $DC_FW == OFF ]] && echo " (the rule has no effect until you enable it)" )

PLAN
if [[ "$CONFIRM" != yes ]]; then
  echo "  Dry run. Nothing was changed. Re-run with --yes to apply."
  exit 0
fi

# ---- 1. container ----------------------------------------------------------
if [[ $CT_EXISTS == no ]]; then
  say "Creating CT $CTID"
  pct create "$CTID" "$TEMPLATE" --hostname "$H" --unprivileged 1 --cores 1 --memory 128 --swap 0 \
    --rootfs "$STORAGE:1" --net0 "name=eth0,bridge=$BRIDGE,ip=$IPC,gw=$GW,firewall=1" \
    --onboot 1 --features nesting=0
  pct start "$CTID"
  sleep "$CC_POLL_SLEEP"
fi

# ---- 2. program ------------------------------------------------------------
say "Installing the program"
DL=$(mktemp -d); trap 'rm -rf "$DL"' EXIT
VERSION=$(fetch_release "$DL") || die "could not get a verified release - nothing installed"
pct push "$CTID" "$DL/cc-linux-amd64" /root/cc
for f in cc.openrc env.example actions.yaml install.sh; do pct push "$CTID" "$ROOT/deploy/$f" "/root/$f"; done
pct exec "$CTID" -- sh /root/install.sh --yes >/dev/null
echo "  version $VERSION"

# ---- 3. API token ----------------------------------------------------------
say "Proxmox API token"
PRIVS="VM.Audit VM.PowerMgmt VM.Snapshot Sys.Audit Datastore.Audit"
[[ $USER_EXISTS == yes ]] || pveum user add cc@pve --comment "Command Center"
if [[ $ROLE_EXISTS == yes ]]; then pveum role modify CommandCenter -privs "$PRIVS"
else pveum role add CommandCenter -privs "$PRIVS"; fi
if [[ $TOKEN_EXISTS == yes && $SECRET_SET == yes ]]; then
  echo "  cc@pve!$H kept"
else
  [[ $TOKEN_EXISTS == yes ]] && pveum user token remove cc@pve "$H"
  # The secret goes from pveum straight into the CT through the pipe: it is
  # never in a variable here, on screen or in a log.
  # shellcheck disable=SC2016 # $v is expanded inside the CT, on purpose
  pveum user token add cc@pve "$H" --privsep 1 --comment "command-center $H" --output-format json \
    | json_value value \
    | pct exec "$CTID" -- sh -c 'IFS= read -r v || [ -n "$v" ]; [ -n "$v" ] || exit 1; sed -i "s|^CC_PVE_TOKEN_SECRET=.*|CC_PVE_TOKEN_SECRET=$v|" /etc/cc/env' \
    || die "could not store the token secret in CT $CTID"
  echo "  cc@pve!$H created, secret stored in the CT only"
fi
# A privsep token gets only what both it AND its user may do, so the role goes
# on the user as well (cluster-wide, once covers every instance).
pveum acl modify /vms --users cc@pve --roles CommandCenter
pveum acl modify /nodes --users cc@pve --roles CommandCenter
pveum acl modify /vms --tokens "cc@pve!$H" --roles CommandCenter
pveum acl modify /nodes --tokens "cc@pve!$H" --roles CommandCenter

# ---- 4. SSH key ------------------------------------------------------------
say "SSH key"
if [[ $KEY_EXISTS == no ]]; then
  pct exec "$CTID" -- ssh-keygen -q -t ed25519 -N '' -C "cc@$H" -f /etc/cc/id_ed25519
fi
PUB=$(pct exec "$CTID" -- cat /etc/cc/id_ed25519.pub | awk '{print $1, $2}')
[[ "$PUB" == ssh-ed25519\ * ]] || die "could not read /etc/cc/id_ed25519.pub in CT $CTID"
auth_key_apply "$PVE_DIR/priv/authorized_keys" "$H" "$IP" "$PUB"
echo "  cc@$H allowed from $IP (one line, shared by every node)"

# ---- 5. host keys + CA -----------------------------------------------------
say "Pinning host keys"
KH=""
while read -r name nip loc; do
  keys=$(node_host_keys "$name" "$nip" "$loc") || die "could not read $name's host keys safely - is root SSH between the nodes working? (no fallback to an unchecked scan)"
  KH+="$keys"$'\n'
  echo "  $name ($nip): $(wc -l <<<"$keys") key(s)"
done <<<"$NODES"
printf '%s' "$KH" | pct exec "$CTID" -- sh -c 'cat > /etc/cc/known_hosts'
pct push "$CTID" "$PVE_DIR/pve-root-ca.pem" /etc/cc/pve-ca.pem

# ---- 6. config -------------------------------------------------------------
say "Config"
pct exec "$CTID" -- sed -i \
  -e "s|^CC_NODE_NAME=.*|CC_NODE_NAME=$H|" \
  -e "s|^CC_LOCAL_PVE=.*|CC_LOCAL_PVE=$NODE|" \
  -e "s|^CC_PVE_NODES=.*|CC_PVE_NODES=$PVE_NODES|" \
  -e "s|^CC_PVE_TOKEN_ID=.*|CC_PVE_TOKEN_ID=cc@pve!$H|" \
  -e "s|^CC_METRICS_URLS=.*|CC_METRICS_URLS=$METRICS|" \
  -e "s|^CC_MONITOR_TOKEN_FILE=|# CC_MONITOR_TOKEN_FILE=|" \
  /etc/cc/env
pct exec "$CTID" -- chown -R cc:cc /etc/cc
pct exec "$CTID" -- chmod 0600 /etc/cc/env /etc/cc/id_ed25519
echo "  /etc/cc/env filled in (monitoring API left off: set CC_MONITOR_TOKEN_FILE to turn it on)"

# ---- 7. firewall -----------------------------------------------------------
say "Firewall"
fw_file "$IPC" > "$PVE_DIR/firewall/$CTID.fw"
net0=$(pct config "$CTID" | sed -n 's/^net0: //p')
if [[ "$net0" != *firewall=1* ]]; then pct set "$CTID" --net0 "$net0,firewall=1"; fi
echo "  port $CC_PORT from $(cidr_network "$IPC") only"
[[ $DC_FW == on ]] || warn "the datacenter firewall is off, so this rule has no effect until you enable it"

# ---- 8. start --------------------------------------------------------------
say "Starting"
pct exec "$CTID" -- rc-service cc restart >/dev/null
wait_ready "$CTID" || die "cc did not answer /readyz - look at: pct exec $CTID -- tail -50 /var/log/messages"
echo "  ready on http://$IP:$CC_PORT"

cat <<NEXT

  Done. Create your login:
    pct exec $CTID -- su -s /bin/sh cc -c 'set -a; . /etc/cc/env; /opt/cc/cc adduser <name>'
  It asks for a password (12+ characters; it shows as you type), then prints
  a two-factor key once. In your authenticator app choose
  "Enter a setup key" and paste it (there is no QR code). Then open http://$IP:$CC_PORT over Tailscale. Save /etc/cc/env and
  /etc/cc/secret.key in your password manager.
NEXT
}

main "$@"
