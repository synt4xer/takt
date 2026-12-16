# takt

`takt` is a runner-agnostic Go CLI orchestrator that runs multi-task coding plans from `.agents/PLAN.json` across any supported CLI coding agent. Each task runs in its own `git worktree`, passes deterministic verification gates, and merges onto your feature branch.

## Supported runners

`takt` includes built-in adapters for 9 CLI coding agents and lets you mix runners per plan, per task, or as fallbacks:

| Runner | CLI binary | Notes |
| --- | --- | --- |
| `pi` | `pi` | Default runner |
| `opencode` | `opencode` | OpenCode CLI |
| `commandcode` | `cmd` | CommandCode CLI |
| `kiro` | `kiro-cli` | Kiro CLI |
| `kilo`, `kilocode` | `kilo` | Kilo Code CLI |
| `cursor` | `cursor-agent` | Cursor Agent CLI |
| `copilot`, `github-copilot` | `copilot` | GitHub Copilot CLI |
| `claude` | `claude` | Claude Code CLI |
| `codex` | `codex` | OpenAI Codex CLI |

You can also define custom runners with `output_parser` dot-path extraction for `json_lines` in `.agents/orchestrator.json` or `~/.config/takt/runners.json` (overridable with `$TAKT_RUNNERS_CONFIG`).

Multi-runner orchestration supports:

- Global runner selection via `--runner <name>` or `runner` in `.agents/PLAN.json`
- Per-task `runner` overrides so different tasks can target different agents
- Automatic failover with `fallback_runner` and ordered `escalation_chain` retries
- Cross-model diff auditing via `auditor_runner` and `auditor_model`

## What it does

- Runs each task in `.worktrees/<id>` on branch `wt/<id>` and integrates verified changes onto `feature_branch`.
- Schedules ready DAG or wave tasks by critical-path priority up to `--concurrency`, keeping `writable_files` disjoint across parallel workers.
- Checks `writable_files` allowlists, `gofmt`, Go semantic diffs, `targeted_checks`, optional cross-model diff audits, rate-limit backoffs, and tool-loop or scope-expansion aborts.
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

Check available runners and run a plan:

```bash
takt doctor --all-runners
takt lint
takt --dry-run
takt --runner opencode --concurrency 3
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
