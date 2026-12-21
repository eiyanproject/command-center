# Homelab Command Center

A mobile-first web app to **run predefined or custom commands** across my
two-node Proxmox cluster and its containers, with a built-in web terminal.
One static Go binary (~13 MB, no Docker) per node, in a small Alpine
container. Built with Claude Code.

## What it does

- **Inventory:** every node and guest with live CPU, RAM and disk; a guest on
  a dead node shows *unknown*, not *stopped*.
- **Actions:** commands defined in `actions.yaml` with typed, validated
  parameters and danger levels (safe / confirm / type-to-confirm) enforced on
  the server. Run on one guest or fan out to many, with live output.
- **Power:** start, shut down, reboot, stop guests through the Proxmox API.
  There is deliberately no "destroy".
- **Web terminal:** browser → WebSocket → SSH → a shell inside any container.
- **Security:** one account with password + TOTP, re-check of TOTP before
  terminals and ad-hoc commands, CSRF and Origin checks, strict CSP, kill
  switch, append-only audit log.
- **Operations:** health and readiness endpoints, Prometheus `/metrics`,
  JSON logs, nightly database copy.

### Try it without Proxmox

```
go run ./cmd/cc demo     # fake 2-node cluster at http://127.0.0.1:8090
```

**Stack:** Go · SQLite · vanilla JavaScript · xterm.js · WebSocket · SSH ·
Proxmox API · Alpine Linux (OpenRC) · GitHub Actions

## Repository layout

| Folder | What's in it |
|---|---|
| [`cmd/`](cmd/) | Program entry point and sub-commands |
| [`internal/`](internal/) | All application code, one package per concern |
| [`deploy/`](deploy/) | Installer, service file, example config and actions, monitoring rules |
| [`scripts/`](scripts/) | Host scripts to create and update the container, with tests |
| [`docs/`](docs/) | The full technical write-up |
| `.github/workflows/` | CI (lint, tests, mutation tests) and release builds |

Full technical details: [docs/DETAILS.md](docs/DETAILS.md).
