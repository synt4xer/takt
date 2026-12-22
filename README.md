<div align="center">

<img src="docs/assets/logo.png" alt="takt" width="480" />

<p>
  <a href="https://github.com/synt4xer/takt/actions/workflows/ci.yml"><img src="https://github.com/synt4xer/takt/actions/workflows/ci.yml/badge.svg" alt="CI" /></a>
  <a href="go.mod"><img src="https://img.shields.io/github/go-mod/go-version/synt4xer/takt" alt="Go Version" /></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/synt4xer/takt" alt="License" /></a>
</p>

</div>

`takt` is a runner-agnostic orchestrator for multi-task plans in `.agents/PLAN.json`. It drives the CLI coding agents you already have installed, runs each task in an isolated `git worktree`, verifies changes with deterministic checks, and merges passing commits onto your feature branch.

## Why takt

| Without `takt` | With `takt` |
| --- | --- |
| Tied to a single agent CLI | Works with 9 built-in runners plus custom `runners.json`, per-task overrides, and automatic fallbacks |
| Parallel workers collide in one repo | Each task runs in its own `git worktree`, scheduled by dependencies and blocked from touching the same files |
| Merge relies on agent self-reports | Deterministic gates: `writable_files` allowlists, formatters, test-diff checks (Go, TS/JS, Python, Rust, etc.), cached `targeted_checks`, and `auditor_runner` |
| Crash means starting over | Resumable runs (`retry`, `approve-scope`, `resume`) plus automatic `429` backoff and escalation |
| Full host env exposed to agents | Strips common host secrets and supports `--sandbox` (`sandbox-exec` / `bwrap`) |
| Unreadable mixed stdout logs | Live `--watch` TUI, `takt inspect`, and structured JSON status/event outputs |

## Supported runners

`takt` includes built-in adapters for 9 CLI coding agents and lets you mix runners per plan, per task, or as fallbacks:

| Runner | CLI binary | Notes |
| --- | --- | --- |
| `pi` | `pi` | Pi CLI (first in auto-detection order) |
| `opencode` | `opencode` | OpenCode CLI |
| `commandcode` | `cmd` | CommandCode CLI |
| `kiro` | `kiro-cli` | Kiro CLI |
| `kilo`, `kilocode` | `kilo` | Kilo Code CLI |
| `cursor` | `cursor-agent` | Cursor Agent CLI |
| `copilot`, `github-copilot` | `copilot` | GitHub Copilot CLI |
| `claude` | `claude` | Claude Code CLI |
| `codex` | `codex` | OpenAI Codex CLI |

When `--runner` and `runner` are omitted, `takt` picks the first installed built-in binary in this order: `pi`, `opencode`, `claude`, `codex`, `cursor`, `copilot`, `kiro`, `kilo`, `commandcode`. You can also define custom runners with `output_parser` dot-path extraction for `json_lines` in `.agents/orchestrator.json` or `~/.config/takt/runners.json` (overridable with `$TAKT_RUNNERS_CONFIG`).

## How it works

1. **Preflight and optimize.** Before execution, validate runners, scopes, and DAGs with `takt doctor`, `takt check`, `takt lint`, `takt plan-optimize`, and `--dry-run`. Historical runs in `.agents/history.jsonl` inform timeout, model, and bottleneck hints.
2. **Schedule and isolate.** Ready DAG or wave tasks are ranked by critical-path depth and downstream fan-out up to `--concurrency`. Tasks with overlapping `writable_files` are deferred, and each active task runs inside its own `.worktrees/<id>` sandbox.
3. **Execute and recover.** Retries escalate `thinking` (`low` to `medium` to `high`) and switch models or runners using cache-friendly prompt prefixes. Corrupted worktrees are auto-reset, surgical failures receive structured diagnostics, and HTTP `429` or quota errors trigger automatic backoff.
4. **Gate and integrate.** Before merging onto `feature_branch`, `takt` blocks `.agents/` edits and out-of-scope files, then runs auto-detected formatters, test-diff checks (Go, TS/JS, Python, Rust, etc.), `targeted_checks`, and optional `auditor_runner` reviews. After integration, it runs `wave_checks` (skipping redundant ones) and `final_checks`.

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

Or paste this prompt into your external orchestrator (Antigravity, Claude Code, Codex, Cursor, OpenCode, etc.) to install and wire `takt` using its own tool calls:

```text
Install and configure `takt` for this environment. Adapt every step to your harness's native tool calls (shell/command execution, file read/write/edit, parallel subagents or background tasks, and MCP tools) instead of assuming fixed tool names:

1. Install the `takt` binary for this OS and CPU architecture (`darwin`/`linux`, `amd64`/`arm64`) from `https://github.com/synt4xer/takt/releases/latest/download/takt-<os>-<arch>` into `~/.local/bin/takt` with `chmod +x` (or run `make install` if we are inside the `takt` repo). Verify with `takt --version` and `takt doctor --all-runners`.
2. If your harness supports agent skills, install `https://raw.githubusercontent.com/synt4xer/takt/main/skills/takt/SKILL.md` into your harness's skills directory as `takt/SKILL.md`.
3. Configure integration for the current repository:
   - MCP mode: run `takt mcp config --client <antigravity|claude|codex|cursor|opencode|generic> --repo <repo-path>` matching your harness, and register the stdio server in your harness's MCP config.
   - Non-MCP mode (or fallback): map your shell and parallel subagent/background task tools to `takt ready --json`, `takt run --task <id> --run-id <run-id> --events json --no-integrate`, `takt events --run-id <run-id> --after <seq>`, and `takt integrate <id>`.
4. Ask before editing shell profiles or overwriting existing MCP or skill config files, then report the installed path, detected runners, and which of your tools you will use to invoke `takt`.
```

Initialize `.agents/orchestrator.json`, scaffold a starter plan, check available runners, and run it:

```bash
takt init
takt new "add rate limiting middleware"
takt doctor --all-runners
takt check
takt --runner opencode --concurrency 3
takt --watch
```

Inspect progress, task logs, or clean up worktrees:

```bash
takt status
takt inspect <task-id> --diff
takt clean
```

## External harness integration

External orchestrators (Antigravity, Claude Code, Codex, Cursor, OpenCode) can drive concurrent tasks directly or over stdio MCP:

```bash
# Non-MCP: dispatch disjoint tasks, stream NDJSON events, integrate later
takt ready --json
takt run --task T1 --run-id batch-1 --events json --no-integrate
takt events --run-id batch-1 --follow
takt integrate T1

# MCP: print client config snippet and run the stdio server
takt mcp config --client antigravity --repo /path/to/repo
takt mcp --repo /path/to/repo
```

Repository pinning to `--repo` is always enforced (`--lock-repo` is a compatibility no-op). See [`docs/REFERENCE.md`](./docs/REFERENCE.md) for Event Stream v2 fields, lock hierarchy, MCP tools, and exit codes (`0` ok, `1` error, `2` blocked, `3` scope expansion, `4` integrate failed).

## Documentation

- Architecture, config schema, flags, subcommands, and guardrails: [`docs/REFERENCE.md`](./docs/REFERENCE.md)
- Agent skill for authoring and running plans: [`skills/takt/SKILL.md`](./skills/takt/SKILL.md)
- Plan JSON Schema: [`plan.schema.json`](./plan.schema.json)

## License

MIT License. See [`LICENSE`](./LICENSE) for details.
