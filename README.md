# takt

`takt` is a Go CLI that runs multi-task coding plans from `.agents/PLAN.json`. Each task runs in its own `git worktree`, passes a deterministic verification gate, and merges onto your feature branch.

## What it does

- Runs each task in `.worktrees/<id>` on branch `wt/<id>` and integrates verified changes onto `feature_branch`.
- Schedules ready DAG or wave tasks by critical-path priority up to `--concurrency`, keeping `writable_files` disjoint across parallel workers.
- Checks `writable_files` allowlists, `gofmt`, Go semantic diffs, `targeted_checks`, optional cross-model diff audits, rate-limit backoffs, and tool-loop or scope-expansion aborts.
- Supports `pi`, `opencode`, `commandcode`, `kiro`, `kilo`/`kilocode`, `cursor`, `copilot`/`github-copilot`, `claude`, `codex`, and custom runners configured in `.agents/orchestrator.json` or `~/.config/takt/runners.json`.
- Isolates worker writes with sanitized environments and optional `--sandbox` (`sandbox-exec` on macOS, `bwrap` on Linux).
- Tracks runs with `takt doctor`, `takt lint`, `takt plan-optimize`, `--dry-run`, `--watch`, `--events json`, and recovery subcommands (`retry`, `approve-scope`, `inspect`, `resume`).

## Quick start

Build and install from source:

```bash
make build
```

Or install directly into `~/.local/bin`:

```bash
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o ~/.local/bin/takt ./cmd
```

Verify your environment and run a plan:

```bash
takt doctor
takt lint
takt --dry-run
takt --concurrency 3
takt --watch
```

Run tests before making changes:

```bash
make check
```

## Documentation

- Architecture, config schema, flags, subcommands, and guardrails: [`docs/REFERENCE.md`](./docs/REFERENCE.md)
- Plan JSON Schema: [`plan.schema.json`](./plan.schema.json)
- Agent skill for authoring and running plans: [`skills/takt/SKILL.md`](./skills/takt/SKILL.md)
