#!/usr/bin/env bash
# Shared by create-lxc.sh and update-lxc.sh. Sourced, never run on its own.
# Everything that does not need a real Proxmox host lives here, so
# scripts/test/run.sh can test it with stubs.

# Overridable for the tests; the defaults are the real Proxmox paths.
PVE_DIR=${PVE_DIR:-/etc/pve}
SSH_KEY_DIR=${SSH_KEY_DIR:-/etc/ssh}
CC_REPO_URL=${CC_REPO_URL:-https://github.com/eiyanproject/command-center.git}
CC_BRANCH=${CC_BRANCH:-main}
CC_RELEASE_BASE=${CC_RELEASE_BASE:-https://github.com/eiyanproject/command-center/releases/download/latest}
CC_POLL_SLEEP=${CC_POLL_SLEEP:-3}
CC_POLL_TRIES=${CC_POLL_TRIES:-10}
CC_PORT=8090

say()  { printf '\n\033[36m==>\033[0m %s\n' "$*"; }
warn() { printf '  \033[33mwarning:\033[0m %s\n' "$*" >&2; }
die()  { printf '\033[31merror:\033[0m %s\n' "$*" >&2; exit 1; }

# report_failures: set -e stops on any failing command, and some checks hide
# that command's own output - so say where it stopped instead of exiting
# silently. The scripts call this; the test harness, which sources this file
# too, does not. set -E makes the trap reach into functions (main, helpers).
report_failures() {
  set -E
  # shellcheck disable=SC2154 # _cc_rc is set inside the trap text itself
  trap '_cc_rc=$?; printf "\033[31merror:\033[0m %s line %s: \"%s\" failed (exit %s)\n" "$(basename "${BASH_SOURCE[0]:-$0}")" "$LINENO" "$BASH_COMMAND" "$_cc_rc" >&2' ERR
}

# ensure_checkout SCRIPT_PATH ARGS...
# These scripts push files from the repo (deploy/) into the CT, so they need
# a checkout. A copy fetched with curl makes the host folder a checkout and
# hands over to the copy in there. The folder is CC_HOST_DIR, else the
# script's own folder when it is called "command-center", else
# /home/scripts/command-center. Made a checkout IN PLACE: files already in
# the folder stay (git shows them as untracked).
# Returns normally only when SCRIPT_PATH already sits in a checkout.
ensure_checkout() {
  local script=$1; shift
  local sdir root name host_dir
  sdir=$(cd "$(dirname "$script")" && pwd)
  root=$(cd "$sdir/.." && pwd)
  name=$(basename "$script")
  # -e .git, not git rev-parse: rev-parse also says yes inside a PARENT repo.
  [[ -e "$root/.git" ]] && return 0
  if [[ -n "${CC_HOST_DIR:-}" ]]; then host_dir=$CC_HOST_DIR
  elif [[ "$(basename "$sdir")" == command-center ]]; then host_dir=$sdir
  else host_dir=/home/scripts/command-center; fi
  command -v git >/dev/null || { apt-get update -qq && apt-get install -y -qq git >/dev/null; }
  if [[ -e "$host_dir/.git" ]]; then
    echo "updating the host checkout $host_dir"
    if [[ -n "$(git -C "$host_dir" status --porcelain --untracked-files=no)" ]]; then
      git -C "$host_dir" stash push -q -m "$name $(date +%F_%H%M)"
      echo "  local edits there were stashed (git -C $host_dir stash list)"
    fi
  else
    echo "making $host_dir a checkout of $CC_REPO_URL ($CC_BRANCH)"
    mkdir -p "$host_dir"
    git -C "$host_dir" init -q
    git -C "$host_dir" remote add origin "$CC_REPO_URL" 2>/dev/null || git -C "$host_dir" remote set-url origin "$CC_REPO_URL"
  fi
  git -C "$host_dir" fetch -q origin "$CC_BRANCH"
  git -C "$host_dir" checkout -q -f -B "$CC_BRANCH" --track "origin/$CC_BRANCH"
  [[ -f "$host_dir/scripts/$name" ]] || die "$host_dir has no scripts/$name after updating it - check git -C $host_dir log"
  exec bash "$host_dir/scripts/$name" "$@" --no-self-pull
}

# self_pull ROOT SCRIPT_PATH ARGS...
# Pulls the checkout and re-runs the new copy, so the scripts and the files
# they push are always the version just pulled. Call only with --yes.
self_pull() {
  local root=$1 script=$2; shift 2
  [[ -e "$root/.git" ]] || return 0
  if [[ -n "$(git -C "$root" status --porcelain --untracked-files=no)" ]]; then
    echo "note: $root has local edits - not pulling it"; return 0
  fi
  local before after
  before=$(git -C "$root" rev-parse --short HEAD)
  git -C "$root" pull --ff-only -q || die "could not pull $root"
  after=$(git -C "$root" rev-parse --short HEAD)
  if [[ "$before" != "$after" ]]; then
    echo "scripts $before -> $after, re-running the new version"
    exec bash "$script" "$@" --no-self-pull
  fi
}

# auth_key_apply FILE HOSTNAME IP PUBKEY
# Leaves exactly one line for cc@HOSTNAME, restricted to IP, and every other
# line as it was. Written with `cat >` so the file keeps its inode (on
# Proxmox it is a symlink into the cluster filesystem).
auth_key_apply() {
  local file=$1 host=$2 ip=$3 pub=$4 tmp
  tmp=$(mktemp)
  grep -v " cc@${host}\$" "$file" > "$tmp" 2>/dev/null || true
  printf 'from="%s",no-agent-forwarding,no-port-forwarding,no-X11-forwarding %s cc@%s\n' "$ip" "$pub" "$host" >> "$tmp"
  cat "$tmp" > "$file"
  rm -f "$tmp"
}

# fetch_release DIR -> prints the version
# Downloads the binary, version.txt and SHA256SUMS from the "latest" release
# and checks them. On any failure the binary is removed and it returns 1, so
# a half-published or tampered release is never installed.
fetch_release() {
  local dir=$1 f
  for f in cc-linux-amd64 version.txt SHA256SUMS; do
    curl -fsSL -o "$dir/$f" "$CC_RELEASE_BASE/$f" || { echo "download failed: $CC_RELEASE_BASE/$f" >&2; rm -f "$dir/cc-linux-amd64"; return 1; }
  done
  if ! (cd "$dir" && sha256sum -c --quiet SHA256SUMS >/dev/null 2>&1); then
    echo "checksum mismatch in the release - not installing it (re-run in a few minutes: it may be mid-publish)" >&2
    rm -f "$dir/cc-linux-amd64"; return 1
  fi
  chmod 0755 "$dir/cc-linux-amd64"
  tr -d '[:space:]' < "$dir/version.txt"; echo
}

# env_missing_keys EXAMPLE ENV -> the KEYs in EXAMPLE (set or commented out)
# that ENV has in neither form.
env_missing_keys() {
  local key
  sed -nE 's/^#? ?([A-Z][A-Z0-9_]*)=.*/\1/p' "$1" | while read -r key; do
    grep -qE "^#? ?${key}=" "$2" || echo "$key"
  done
}

# cidr_network A.B.C.D/P -> network/P
cidr_network() {
  local ip=${1%/*} p=${1#*/} a b c d n m
  IFS=. read -r a b c d <<<"$ip"
  n=$(( (a<<24) | (b<<16) | (c<<8) | d ))
  m=$(( p == 0 ? 0 : (0xFFFFFFFF << (32-p)) & 0xFFFFFFFF ))
  n=$(( n & m ))
  echo "$(( (n>>24)&255 )).$(( (n>>16)&255 )).$(( (n>>8)&255 )).$(( n&255 ))/$p"
}

# fw_file A.B.C.D/P -> the CT firewall file: the UI port from that subnet only.
fw_file() {
  cat <<EOF
[OPTIONS]
enable: 1
policy_in: DROP

[RULES]
IN ACCEPT -source $(cidr_network "$1") -p tcp -dport $CC_PORT # command-center UI, LAN only
EOF
}

# json_nodes < pvesh get /cluster/status --output-format json
#   -> "name ip local" per cluster node. Perl's JSON::PP is in core Perl,
#   which every Proxmox host has (jq and python are not guaranteed).
json_nodes() {
  perl -MJSON::PP -e 'local $/; my $d = decode_json(<STDIN>);
    for (grep { ($_->{type} // "") eq "node" } @$d) { printf "%s %s %d\n", $_->{name}, $_->{ip} // "", $_->{local} // 0 }'
}

# json_value KEY < JSON object -> its value (for `pveum ... --output-format json`).
json_value() {
  perl -MJSON::PP -e 'local $/; my $d = decode_json(<STDIN>); print $d->{$ARGV[0]} // ""' "$1"
}

# json_guests < pvesh get /cluster/resources --type vm --output-format json
#   -> "vmid node name" per guest.
json_guests() {
  perl -MJSON::PP -e 'local $/; my $d = decode_json(<STDIN>);
    printf "%s %s %s\n", $_->{vmid}, $_->{node} // "", $_->{name} // "" for @$d'
}

# node_host_keys NAME IP LOCAL(0|1) -> known_hosts lines "IP,NAME TYPE KEY",
# one per host key type the node has (the app accepts whichever the node
# offers, so all of them must be pinned). The local node's keys are read from
# disk. Another node's come over the root SSH that the cluster already
# trusts, checked strictly against Proxmox's own known_hosts for that node -
# never trust-on-first-use.
node_host_keys() {
  local name=$1 ip=$2 local_=$3 keys
  if [[ "$local_" == 1 ]]; then
    keys=$(cat "$SSH_KEY_DIR"/ssh_host_*_key.pub 2>/dev/null) || return 1
  else
    local kh=() f="$PVE_DIR/nodes/$name/ssh_known_hosts"
    [[ -f "$f" ]] && kh=(-o "UserKnownHostsFile=$f")
    keys=$(ssh -o BatchMode=yes -o StrictHostKeyChecking=yes -o ConnectTimeout=5 -o "HostKeyAlias=$name" "${kh[@]}"       "root@$ip" 'cat /etc/ssh/ssh_host_*_key.pub') || return 1
  fi
  [[ -n "$keys" ]] || return 1
  awk -v h="$ip,$name" 'NF >= 2 { print h, $1, $2 }' <<<"$keys"
}

# wait_ready CTID -> 0 once /readyz answers inside the CT.
wait_ready() {
  local i
  for ((i = 0; i < CC_POLL_TRIES; i++)); do
    pct exec "$1" -- wget -qO- "http://127.0.0.1:$CC_PORT/readyz" >/dev/null 2>&1 && return 0
    sleep "$CC_POLL_SLEEP"
  done
  return 1
}
