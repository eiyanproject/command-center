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
deploy/           env.example, actions.yaml, cc.openrc, install.sh, deploy.sh, create-ct.sh, monitoring/
```

## Develop

```powershell
make check        # go vet, go test, govulncheck (needs make; or run the three commands)
go test ./...
```
`go test -race` needs cgo (Linux/CI); the Windows dev box has none.

## Deploy (never done automatically)

Everything below changes the cluster, so each script prints its plan and does nothing without `--yes`.

1. **Proxmox, once:** create the API token and role (`pveum user token add`; the role needs `VM.Audit` and `VM.PowerMgmt`), add the app's SSH key to root's `authorized_keys` with `from="<cc ips>"`, build `known_hosts` and compare fingerprints.
2. **On the node:** `deploy/create-ct.sh --yes 202 cc-pve1 192.0.2.202/24 192.0.2.1` (checks VMID/IP are free cluster-wide).
3. **In the CT:** copy `dist/cc` and `deploy/*`, run `install.sh --yes`, edit `/etc/cc/env`, run `cc adduser <name>` once, `rc-service cc restart`.
4. **Updates:** `deploy/deploy.sh --yes cc-pve1=192.0.2.202 cc-pve2=192.0.2.203` (builds, installs one instance at a time, gates on `/readyz`, rolls back to `cc.prev`).
5. **Monitoring:** copy `deploy/monitoring/services.json.snippet` into your scrape targets file and `rules-command-center.yml` into its alerting provisioning.

## Backup and recovery

Not set up yet: waiting on backup storage. Until then the only off-CT copies are git (code, `actions.yaml`) and whatever you keep in the password manager (`/etc/cc/env`, `secret.key`, SSH key).

## License

MIT, see [LICENSE](LICENSE). Bundled third-party code: [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).

## Security notes

- The app is "remote root from a browser": keep it LAN/VPN-only, behind the Proxmox firewall rule for 8090.
- Secrets (`/etc/cc/env`, SSH key, `secret.key`) are never in git (`.gitignore`, `deploy/env.example` has names only) and never in API responses (a test asserts this).
- The session cookie gets `Secure` only over HTTPS; plain `http://192.0.2.x` login works but is not a secure context.
- Terminal and ad-hoc features are real arbitrary execution by design; MFA step-up, audit and the kill switch are the controls.
