# mr-fixer

Local Go daemon that watches open GitLab Merge Requests **only for worktrees/branches currently open in your workspace harness**, batches review comments with a sliding debounce + fast-flush window, and spawns or reuses a dedicated fixer agent that critiques, validates, and implements fixes left uncommitted for your review.

## Architecture

Core logic lives in `internal/engine` and depends strictly on interfaces in `internal/ports`:

- `WorkspaceHarness` (`internal/harness/herdr` — replaceable with tmux, zellij, etc.)
- `ForgeProvider` (`internal/forge/gitlab` — GraphQL API)
- `GitInspector` (`internal/gitlocal`)
- `StateStore` (`internal/store/sqlite` — pure-Go SQLite)
- `Notifier` (`internal/notify`)

## Behaviour Worth Knowing

- **Who can steer the fixer.** Review comments are fed to a coding agent that edits your worktree, so only trusted authors count: by default those with at least Developer access to the project (`forge.gitlab.min_author_access_level`). A non-empty `forge.gitlab.allowed_authors` replaces that rule with an explicit list; `ignored_authors` always wins. Comments reach the agent fenced and labelled as untrusted data.
- **Existing comments.** With `behavior.on_workspace_open_backlog: ignore_existing`, only the comments present the first time an MR is ever seen are skipped. Comments that arrive while the daemon is stopped or the workspace is closed are still processed.
- **Uncertain deliveries.** When the harness cannot tell whether a review reached the fixer, its comments are marked handled (never resent blindly), a desktop notification is sent and `mr-fixer status` lists the dispatch as `uncertain`.
- **Forks.** When the worktree has an `upstream` remote, MRs are looked up there first, matching only those whose source project is your `origin`.
- **State.** Closed MRs are removed from the state DB after `state_retention` (30 days by default). The config is decoded strictly: unknown keys are errors.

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

The unit puts `~/.local/bin` on `PATH` (for `hc` and `mr-fixer`) and reads optional variables such as `GITLAB_TOKEN` from `~/.config/mr-fixer/env`. `hc` reaches the herdr-core server without a herdr terminal environment.
