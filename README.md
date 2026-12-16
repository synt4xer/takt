<div align="center">

<img src="docs/assets/logo.png" alt="takt" width="480" />

<p>
  <a href="https://github.com/synt4xer/takt/actions/workflows/ci.yml"><img src="https://github.com/synt4xer/takt/actions/workflows/ci.yml/badge.svg" alt="CI" /></a>
  <a href="go.mod"><img src="https://img.shields.io/github/go-mod/go-version/synt4xer/takt" alt="Go Version" /></a>
  <a href="https://goreportcard.com/report/github.com/synt4xer/takt"><img src="https://goreportcard.com/badge/github.com/synt4xer/takt" alt="Go Report Card" /></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/synt4xer/takt" alt="License" /></a>
</p>

</div>

`takt` is a runner-agnostic Go CLI orchestrator that executes multi-task coding plans from `.agents/PLAN.json` across any supported CLI coding agent. Each task runs in an isolated `git worktree`, passes deterministic verification gates, and merges onto your feature branch.

## Why takt

Most agent orchestrators lock you into one CLI vendor, let parallel workers collide in the same working tree, or treat an agent's exit code as proof of correctness. `takt` separates scheduling, isolation, execution, and verification into deterministic stages:

| Capability | Typical orchestrator | `takt` |
| --- | --- | --- |
| Agent lock-in | Tied to one CLI or SDK | 9 built-in adapters plus custom `runners.json` (`output_parser` dot-paths), per-task `runner` overrides, `fallback_runner`, and `escalation_chain` |
| Parallel isolation | Shared working directory or ad-hoc branches | Lazy `.worktrees/<id>` sandboxes on `wt/<id>`, critical-path DAG scheduling, and disjoint `writable_files` enforcement |
| Verification | Trusts agent self-report or runs one final test | `writable_files` allowlist, `gofmt`, Go semantic diff checks, `targeted_checks` with SHA-256 check cache, and cross-runner `auditor_runner` diff audits |
| Failure recovery | Restarts from scratch or loses state | Resumable state machine (`GATE_PASSED` / `INTEGRATE_FAILED` retry without re-running the worker), tool-loop and `NEED_FILE` early aborts, and `retry` / `approve-scope` / `resume` |
| Runtime safety | Inherits full host environment | Strips host secrets (`DATABASE_URL`, `AWS_*`, `*_SECRET`, `GITHUB_TOKEN`), plus optional `--sandbox` (`sandbox-exec` on macOS, `bwrap` on Linux) |
| Observability | Opaque stdout logs | Atomic `.agents/status.json`, `--watch` TUI, `--events json` NDJSON stream, `.agents/last-run.json`, and `takt inspect` |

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

## How it works

- Schedules ready DAG or wave tasks by critical-path depth and downstream fan-out up to `--concurrency`, skipping tasks whose `writable_files` overlap active workers.
- Escalates `thinking` (`low` to `medium` to `high`), switches models or runners on retry while keeping prompt prefixes cache-friendly, and backs off automatically on HTTP `429` or quota errors.
- Verifies every diff before merge: blocks `.agents/` edits and out-of-scope files, rejects unreferenced Go functions or missing `*_test.go` updates, and skips redundant `wave_checks` when changes are already covered.
- Validates and optimizes plans ahead of execution with `takt doctor`, `takt lint`, `takt plan-optimize`, and `--dry-run` (using `.agents/history.jsonl` to flag risky scopes and timeouts).

## Quick start

Download a prebuilt static binary from [GitHub Releases](https://github.com/synt4xer/takt/releases/latest):

```bash
mkdir -p ~/.local/bin
curl -fL "https://github.com/synt4xer/takt/releases/latest/download/takt-$(uname -s | tr '[:upper:]' '[:lower:]')-$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')" -o ~/.local/bin/takt
chmod +x ~/.local/bin/takt
```

Or build from source:

```bash
make build    # builds ./takt
make install  # installs into $(go env GOPATH)/bin
```

Check available runners and run a plan:

```bash
takt doctor --all-runners
takt lint
takt --dry-run
takt --runner opencode --concurrency 3
takt --watch
```

## Documentation

- Architecture, config schema, flags, subcommands, and guardrails: [`docs/REFERENCE.md`](./docs/REFERENCE.md)
- Plan JSON Schema: [`plan.schema.json`](./plan.schema.json)
- Agent skill for authoring and running plans: [`skills/takt/SKILL.md`](./skills/takt/SKILL.md)

## License

MIT License — see [`LICENSE`](./LICENSE) for details.
