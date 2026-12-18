# Command Center: notes for Claude sessions

**Start from the code reference notes in the system's vault, not from the repo.** They map every route, table, env key and function, with line-free pointers, and say how to build, run and test on the PC:

- Vault: the command-center vault under `AI Things\` (named in the Vault column of `Systems.md`), folder `Code reference` (index: `Code reference.md`).
- Open the matching note first (routes → `API routes`, tables/env → `Data shapes`, who calls what → `Code map - backend` / `- frontend` / `- scripts and deploy`, job engine → `Internals - job runner`), then read only the files it names.
- Each note ends in a **Verify this note** block. Run it (from the repo root) before relying on the note, and when you change a route, table, env key or function, fix the note in the same change.

Basics: Go module `command-center`, one static binary, no CGO. `go run ./cmd/cc demo` runs it against a fake cluster; `go test ./...`; `make check` before a deploy. Never commit secrets (`/etc/cc/env`, `*.key`, `id_ed25519*`, `*.db`).
