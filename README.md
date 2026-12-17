# Homelab Command Center

A mobile-first web UI to **run predefined or custom commands** across a two-node Proxmox cluster and its LXCs, with a built-in web terminal. One static Go binary (~13 MB, no Docker) per node, running in a small Alpine LXC.

**Who it is for:** one person (single account + TOTP). **What it is not:** a replacement for the Proxmox UI, a multi-user system, or a monitoring dashboard (use Grafana for that).

## Try it without Proxmox

```powershell
go run ./cmd/cc demo      # fake 2-node cluster on http://127.0.0.1:8090, no SSH, no network
go run ./cmd/cc totp JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP   # current code for the demo user
```
Demo login: `demo` / `demo-password-123` (printed at start-up; the demo database is temporary).

## What it does

| Area | Detail |
|---|---|
| Inventory | `/cluster/resources` every 30 s, `vmid → owning node`; a dead node's guests show **unknown**, not stopped; live CPU/RAM/disk from VictoriaMetrics (local store, peer fallback) |
| Actions | `actions.yaml`: argv arrays, typed params (`string` with a mandatory regex, `int`, `enum`, `bool`), `danger: safe\|confirm\|type_to_confirm` enforced **server-side**, `sh -c` actions cannot take params |
| Jobs | one per target (+ a parent for fan-out), bounded parallelism, timeout, cancel, output stored and streamed over WebSocket; only exit code 0 is success |
| Power | start / shutdown / reboot / stop through the Proxmox API (waits for the task; quorum errors shown verbatim); no destroy |
| Ad-hoc | `sh -c` on chosen targets, step-up TOTP required, command text audited |
| Terminal | xterm.js ⇄ WebSocket ⇄ SSH PTY ⇄ `pct enter <vmid>` on the owning node (or a node shell); step-up, 15 min idle, max 3, audited open/close |
| Safety | login + TOTP (replay-proof), argon2id, throttling, in-memory sessions with idle/absolute timeout, CSRF token + Origin check, one-time WebSocket tickets, strict CSP, kill switch, append-only audit table |
| Ops | `/healthz`, `/readyz`, `/metrics`, JSON logs on stdout, nightly `VACUUM INTO` copy (inside the CT only), update scan, output pruning |
| Monitoring API | `GET /api/v1/monitor/summary` with a separate read-only bearer token (`CC_MONITOR_TOKEN_FILE`): readiness, inventory, guests, 24 h job counts, internal-job last success, pending updates. Off unless a token is set |

## On a PC

From 900 px wide: side navigation, both nodes side by side, centred dialogs. Pages have their own address (`#/home`, `#/actions`, `#/jobs/12`, `#/term`), so Back, Forward, reload and bookmarks work.

| Key | Does |
|---|---|
| Tab / Shift+Tab, Enter | move between controls and use them; focus stays inside an open dialog |
| Escape | close a dialog |
| Ctrl+Enter | run the ad-hoc command |
| Ctrl+C in the terminal | copy if text is selected, otherwise interrupt |
| Ctrl+Shift+C / Ctrl+Shift+V | copy / paste in the terminal |

Checked in a Chromium browser only (not yet Firefox or Safari).

## Layout

```
cmd/cc            entry point: serve | demo | adduser | totp | version
internal/config   CC_* environment
internal/store    SQLite (WAL, FKs, migrations/, append-only audit)
internal/actions  actions.yaml: load, lint, render, target rules
internal/auth     argon2id, TOTP, sessions, throttle, tickets
internal/pve      Proxmox API client + cached inventory (+ in-memory Demo)
internal/remote   SSH executor (pinned host keys), pct/qm/host command lines, PTY (+ Fake)
internal/jobs     runner, fan-out, cancel, pub/sub
internal/status   PromQL reader
internal/metrics  Prometheus text registry
internal/server   HTTP API, WebSockets, terminal bridge, scheduler
internal/web      embedded frontend (vanilla JS, vendored xterm.js)
deploy/           env.example, actions.yaml, cc.openrc, install.sh (in-CT installer), monitoring/
scripts/          create-lxc.sh, update-lxc.sh, lib.sh (host side), test/ (stub-based tests)
```

## Develop

```powershell
make check        # go vet, go test, govulncheck (needs make; or run the three commands)
go test ./...
```
`go test -race` needs cgo (Linux/CI); the Windows dev box has none.

## Install and update (from the Proxmox host)

Like the other homelab systems: run on each node's Proxmox host, from `/home/scripts/command-center`. Every script prints its plan and changes nothing without `--yes`. GitHub builds the binary on each push to `main` (`.github/workflows/release.yml`, the `latest` release); nothing in the homelab needs Go.

```bash
mkdir -p /home/scripts/command-center && cd /home/scripts/command-center
curl -fsSLO https://raw.githubusercontent.com/eiyanproject/command-center/main/scripts/create-lxc.sh
bash create-lxc.sh --ctid 202 --hostname cc-a --ip 192.0.2.202/24 --gw 192.0.2.1          # plan
bash create-lxc.sh --ctid 202 --hostname cc-a --ip 192.0.2.202/24 --gw 192.0.2.1 --yes    # create
pct exec 202 -- su -s /bin/sh cc -c 'set -a; . /etc/cc/env; /opt/cc/cc adduser <name>'   # your login, once

/home/scripts/command-center/scripts/update-lxc.sh --snapshot --yes                      # later updates
```

`create-lxc.sh` makes the CT and sets up everything it needs: a per-instance API token (the secret goes straight into the CT), an SSH key generated inside the CT and allowed from its IP only, every node's host keys pinned from Proxmox's own copies, the cluster CA, `/etc/cc/env` and a firewall rule. Re-running it skips what is done. `update-lxc.sh` verifies the release checksum before touching anything, keeps `cc.prev`, and rolls back if `/readyz` does not answer. It ends with the after-update check, `scripts/smoke.sh <url>` (read-only: `/readyz`, the version in `/healthz`, the main page, `/metrics`); a failure there leaves the new version running and prints how to go back. CI runs the same check against `cc demo` (`scripts/ci-smoke.sh`). Both scripts are tested against stub Proxmox commands: `bash scripts/test/run.sh`.

Monitoring (optional): copy `deploy/monitoring/services.json.snippet` into your scrape targets and `rules-command-center.yml` into its alerting provisioning. The full runbook lives in the project's docs vault (`Deployment`).

## Dependency and OS updates

- **Go modules and GitHub Actions:** Dependabot (`.github/dependabot.yml`) opens weekly PRs; CI (including `govulncheck`) runs on each. Merge after the smoke check is green. `go` in `go.mod` is on a supported release (1.26.x); bump it when Go drops support for it.
- **Alpine in the CTs:** unattended-upgrades does not exist on Alpine, and an unattended `apk upgrade` could restart things with no one watching. Instead, once a month run the **Update packages (Alpine)** action (`apk-upgrade` in `actions.yaml`) on both CTs, one at a time: from the other instance's UI, after a snapshot (`update-lxc.sh --snapshot` does that for the app). Move to the newest stable Alpine release at least yearly.

## Backup and recovery

Not set up yet: waiting on backup storage. Until then the only off-CT copies are git (code, `actions.yaml`) and whatever you keep in the password manager (`/etc/cc/env`, `secret.key`, SSH key).

## License

MIT, see [LICENSE](LICENSE). Bundled third-party code: [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).

## Security notes

- The app is "remote root from a browser": keep it LAN/VPN-only, behind the Proxmox firewall rule for 8090.
- Secrets (`/etc/cc/env`, SSH key, `secret.key`) are never in git (`.gitignore`, `deploy/env.example` has names only) and never in API responses (a test asserts this).
- The session cookie gets `Secure` only over HTTPS; plain `http://192.0.2.x` login works but is not a secure context.
- Terminal and ad-hoc features are real arbitrary execution by design; MFA step-up, audit and the kill switch are the controls.
