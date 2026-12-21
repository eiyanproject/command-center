# internal/

Application code, one Go package per concern.

| Package | Responsibility |
|---|---|
| `config` | Reads the `CC_*` environment settings |
| `store` | SQLite (WAL mode, migrations, append-only audit table) |
| `auth` | Password hashing (argon2id), TOTP, sessions, login throttling, one-time WebSocket tickets |
| `actions` | Loads, checks and renders the commands in `actions.yaml` |
| `pve` | Proxmox API client and cached inventory, plus an in-memory demo cluster |
| `remote` | SSH executor with pinned host keys and terminal (PTY) support, plus a fake for tests |
| `jobs` | Runs jobs: fan-out, parallelism limits, timeouts, cancel, live output |
| `status` | Reads live usage from VictoriaMetrics |
| `metrics` | The app's own Prometheus metrics |
| `secret` | Loading secrets from files |
| `server` | HTTP API, WebSockets, terminal bridge, scheduled tasks |
| `web` | The embedded front end (vanilla JS, bundled xterm.js) |
