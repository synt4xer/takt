# takt

`takt` is a Go CLI for orchestrating multi-task coding plans from `.agents/PLAN.json` using isolated `git worktree` sandboxes, DAG/wave scheduling, and deterministic verification gates.

## Highlights

- **Isolated Git Worktrees:** Executes each task in `.worktrees/<id>` on branch `wt/<id>`, verifies changes, and integrates onto `feature_branch`.
- **Wave & DAG Scheduling:** Schedules ready tasks by critical-path priority up to `-concurrency` while enforcing disjoint `writable_files`.
- **Deterministic Gate & Retries:** Enforces `writable_files` allowlists, `gofmt`, Go semantic diff checks, `targeted_checks`, optional cross-model diff auditing, rate-limit backoff, and loop/scope-expansion detection.
- **Pluggable Workers & Sandboxing:** Supports `pi`, `opencode`, `commandcode`, `kiro`, `kilo`/`kilocode`, `cursor`, `copilot`/`github-copilot`, `claude`, `codex`, or custom `RunnerSpec`/`WorkerAdapter` runners, with sanitized worker environments and optional `-sandbox` (`sandbox-exec` / `bwrap`).
- **Observability & Recovery:** Includes `-dry-run`, `-watch` live TUI, `retry` / `approve-scope` / `inspect` / `resume` subcommands, run ledgers, and historical recommendations.

## Quick Start

```bash
go install github.com/synt4xer/takt/cmd@latest
```

Or build from source:

```bash
go vet ./...
go test -race ./...
go build -o ~/.local/bin/takt ./cmd
```

Basic usage:

```bash
takt --dry-run
takt --concurrency 3
takt --watch
takt doctor
```

## Documentation

- Detailed architecture, schema, flags, subcommands, and guardrails: [`docs/REFERENCE.md`](./docs/REFERENCE.md)
- Plan JSON Schema: [`plan.schema.json`](./plan.schema.json)
- Agent orchestration skill: [`skills/takt/SKILL.md`](./skills/takt/SKILL.md)
