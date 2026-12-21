# cmd/

`cc/` is the single binary's entry point. Sub-commands:

| Command | Does |
|---|---|
| `serve` | Run the app |
| `demo` | Run against a fake in-memory cluster; no Proxmox, SSH or network needed |
| `adduser` | Create the one user account |
| `totp` | Print the current TOTP code for a secret (for the demo) |
| `version` | Print the version |
