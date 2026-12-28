# mr-fixer

Local Go daemon that watches open GitLab Merge Requests **only for worktrees/branches currently open in your workspace harness**, batches review comments with a sliding debounce + fast-flush window, and spawns or reuses a dedicated fixer agent that critiques, validates, and implements fixes left uncommitted for your review.

## Architecture

Core logic lives in `internal/engine` and depends strictly on interfaces in `internal/ports`:

- `WorkspaceHarness` (`internal/harness/herdr` — replaceable with tmux, zellij, etc.)
- `ForgeProvider` (`internal/forge/gitlab` — GraphQL API)
- `GitInspector` (`internal/gitlocal`)
- `StateStore` (`internal/store/sqlite` — pure-Go SQLite)
- `Notifier` (`internal/notify`)

## Quick Start

```sh
go build -o ~/.local/bin/mr-fixer ./cmd/mr-fixer
mr-fixer init-config
mr-fixer doctor
mr-fixer run
```

## Run as a `systemd --user` Service

```sh
mkdir -p ~/.config/systemd/user
cp deploy/mr-fixer.service ~/.config/systemd/user/mr-fixer.service
systemctl --user daemon-reload
systemctl --user enable --now mr-fixer.service
journalctl --user -u mr-fixer.service -f
```
