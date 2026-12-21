# scripts/

Run on the Proxmox host.

| Path | Purpose |
|---|---|
| `create-lxc.sh` | Create the container and install the app |
| `update-lxc.sh` | Update to the latest release |
| `smoke.sh`, `ci-smoke.sh` | After-update health check (also used in CI) |
| `lib.sh` | Shared helpers |
| `test/` | Tests for the host scripts, using stub commands instead of a real host |
