#!/bin/sh
# Run on the Proxmox node that should host the instance. Checks the VMID and IP are
# free CLUSTER-WIDE first (pct status only knows the local node), then creates the CT.
# Prints the plan; changes nothing without --yes.
#
#   ./create-ct.sh [--yes] <vmid> <hostname> <ip/cidr> <gateway>
#   ./create-ct.sh --yes 202 cc-pve1 192.0.2.202/24 192.0.2.1
set -eu
YES=no; [ "${1:-}" = "--yes" ] && { YES=yes; shift; }
[ $# -eq 4 ] || { echo "usage: $0 [--yes] <vmid> <hostname> <ip/cidr> <gateway>" >&2; exit 1; }
VMID=$1; HOST=$2; IPC=$3; GW=$4; IP=${IPC%%/*}

if pvesh get /cluster/resources --type vm --output-format json | grep -q "\"vmid\":$VMID[,}]"; then
  echo "VMID $VMID is already used in the cluster" >&2; exit 1
fi
if ping -c1 -W1 "$IP" >/dev/null 2>&1; then echo "$IP already answers ping" >&2; exit 1; fi

TPL=$(pveam list local | awk '/alpine-3\.2[0-9]-default/ {print $1}' | sort | tail -1)
[ -n "$TPL" ] || { echo "No Alpine template: run  pveam update && pveam available | grep alpine  then  pveam download local <name>" >&2; exit 1; }

CMD="pct create $VMID $TPL --hostname $HOST --unprivileged 1 --cores 1 --memory 128 --swap 0 --rootfs local-lvm:1 \
 --net0 name=eth0,bridge=vmbr0,ip=$IPC,gw=$GW --onboot 1 --features nesting=0"
echo "Plan: $CMD"
echo "      pct start $VMID"
echo "      firewall: allow 8090 from 192.0.2.0/24 only (do it in the PVE firewall UI or /etc/pve/firewall/$VMID.fw)"
if [ "$YES" = yes ]; then
  # shellcheck disable=SC2086
  eval "$CMD"
  pct start "$VMID"
  echo "Created CT $VMID. Next: copy dist/cc + deploy/* into it and run install.sh --yes"
else
  echo "Re-run with --yes to apply."
fi
