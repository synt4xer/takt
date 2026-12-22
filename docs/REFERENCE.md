# takt reference

`takt` orchestrates multi-task coding plans from `.agents/PLAN.json` across isolated `git worktree` sandboxes, DAG/wave scheduling, deterministic verification gates, and pluggable agent CLIs.

## 1. Architecture

```text
takt/
├── cmd/
│   ├── main.go              # Cobra root command and CLI flags
│   ├── init.go              # Runner/check detection and .agents/orchestrator.json setup (`takt init`)
│   ├── new.go               # Starter plan scaffolding from a goal (`takt new`)
│   ├── preflight.go         # Environment, git, DAG, and context-budget checks
│   ├── run.go               # Orchestration runner setup, two-tier locking, and event emitter
│   ├── ready.go             # Disjoint ready-task selector (`takt ready`)
│   ├── integrate.go         # Deferred worktree integration command (`takt integrate`)
│   ├── events.go            # NDJSON event reader/follower (`takt events`)
│   ├── mcp.go               # Stdio MCP server and config snippets (`takt mcp`)
│   ├── subcommands.go       # run, status, watch, clean, check, retry, approve-scope, inspect, pause, resume, lint, plan-optimize
│   └── doctor.go            # Runner, sandbox, git, and plan diagnostics (`takt doctor`)
├── plan.schema.json         # JSON Schema for .agents/PLAN.json
├── Makefile                 # Build, test, coverage, and release targets
├── docs/REFERENCE.md        # Technical reference
├── skills/takt/SKILL.md     # Agent skill for authoring and running plans
└── internal/
    ├── plan/                # Plan/RepoConfig loading (JSON/JSONC/YAML), schema, DAG checks, AST/context slicing, prompt builder
    ├── vcs/                 # Git helpers, two-tier flock locks, worktree lifecycle, asset copy, allowlist inspection, rebase, prune
    ├── worker/              # WorkerAdapter registry, env sanitization, OS sandbox, rate limiter, loop detector
    ├── verifier/            # Cross-model read-only diff auditor and structured verdict parser
    ├── gate/                # Deterministic gate (multi-lang formatters, diff semantics, targeted_checks, wave_checks, shell syntax)
    ├── scheduler/           # Critical-path DAG priority scoring, retry/escalation loop, RunDAG and RunSingleTask
    ├── telemetry/           # Execution summary, last-run.json, run IDs, run ledger, log rotation/archiving, history.jsonl
    ├── ui/                  # Event stream v2, tailer, atomic status.json, per-run task state aggregation, --watch table
    └── mcp/                 # Stdlib JSON-RPC 2.0 MCP server adapter (tools, resources, client config snippets)
```

### Package dependencies

```text
vcs (stdlib)          worker (stdlib)          verifier (vcs)
   ▲                     ▲                        ▲
   └──────────┬──────────┴───────────┬────────────┘
              │                      │
         plan (vcs, worker)     ui (worker)
              ▲                      ▲
              ├─── gate (plan, vcs, verifier)
              ├─── telemetry (plan, vcs, worker)
              └─── scheduler (plan, vcs, worker, gate, telemetry, ui)
                     ▲
                    cmd (cobra)
```

## 2. Execution lifecycle

1. **Load config** (`plan.LoadPlanForRepo`): reads `.agents/PLAN.json` (supports `.json`, `.jsonc` with `//`/`/* */` comments and trailing commas, and `.yaml`/`.yml`; runtime updates write formatted JSON), merges defaults from `.agents/orchestrator.json`, and promotes `context_files` shared by 2+ tasks into `shared_context` (`plan.PromoteSharedContext`).
2. **Lock** (`internal/vcs/locks.go`): full-DAG runs hold `LOCK_EX|LOCK_NB` on `.agents/.orchestrator.lock`. Single-task runs (`--task <id>`) hold `LOCK_SH|LOCK_NB` on `.agents/.orchestrator.lock` plus `LOCK_EX|LOCK_NB` on `.agents/locks/task-<id>.lock` so multiple workers can run in parallel across processes. Short-lived `LOCK_EX` on `.agents/.state.lock` serializes `PLAN.json` patches, worktree creation, merges onto `feature_branch`, and `REVIEW.md` appends.
3. **Preflight**: verifies runner availability (unless `--skip-worker`), clean working tree outside `.agents/`, `.worktrees/` ignored in git, valid `feature_branch`, `base_commit`, DAG validity, context budgets, and repo warnings (`.githooks/pre-commit`, missing `worktree_copies`, gitignored `//go:embed` assets when `go.mod` exists).
4. **Schedule** (`scheduler.RunDAG` / `scheduler.RunSingleTask`): converts wave-only plans to a DAG (`plan.SynthesizeWaveDependencies`), ranks ready tasks by critical-path depth, fan-out, wave, and ID (`scheduler.SelectReadyDAGTasks`), skips tasks whose `writable_files` overlap active work, and lazily prepares worktrees (`vcs.PrepareWorktree` with `node_modules` symlinking and `worktree_copies`).
5. **Execute & retry** (`scheduler.ExecuteTaskWithRetries`): runs up to 3 attempts with `thinking` escalation (`low` -> `medium` -> `high`) plus optional `escalation_model`, `fallback_runner`, or `escalation_chain`.
   - Attempt 2+ anchors `shared_context` and `context_files` to `repoRoot` to preserve KV prompt-cache prefixes, appending a `Retry Handoff` (`git diff --stat` + patch tail).
   - `scheduler.ClassifyRetryFailure` categorizes failures: `corrupted` (`loop_detected`, `timeout_with_no_progress`, `scope_thrash`) auto-resets the worktree (`git reset --hard HEAD` + `git clean -fd`) before retry; `surgical` (compile, test, semantic, audit) injects up to 5 structured `file:line[:col]: message` diagnostics.
   - Aborts early on `NEED_FILE: <path>` (`worker.ErrScopeExpansion`), tool failure loops (`worker.ToolLoopDetector`: 4 consecutive errors or 3 identical failing tool+target calls), or idle timeout.
   - HTTP 429 / quota errors trigger jittered backoff and concurrency halving (`worker.RateLimiter`) without consuming normal attempts.
6. **Deterministic gate** (`gate.RunDeterministicGate`):
   - Enforces `writable_files` allowlists and blocks `.agents/` edits (`vcs.InspectWorktreeChanges`).
   - Auto-formats and syntax-checks changed files across Go (`gofmt -w`, `goimports -w`), TS/JS (`prettier`, `node --check`), Python (`ruff check --fix` + `ruff format` / `black`, `py_compile`), and Rust (`rustfmt`) via `gate.RunLanguageFormattersAndSyntax`.
   - Verifies test-diff coverage for Go, TS/JS, Python, and Rust (`gate.VerifyMultiLangDiffSemantics`, plus unreferenced new-function checks for Go) unless `non_testable: true`.
   - Runs `targeted_checks` (rejecting empty `go test` runs unless `non_testable: true`) and optional `verifier.RunCrossModelAudit` when `auditor_model` is set.
7. **Integrate** (`vcs.IntegrateWorktree`): commits staged `changedFiles` in `.worktrees/<id>` (rolling back staged index on hook failure), merges `--ff-only` or cherry-picks onto `feature_branch`, archives logs, and cleans the worktree. On cherry-pick conflicts, `scheduler.ResolveMergeConflicts` snapshots conflicted files, runs a bounded `<id>-merge` micro-task (`thinking: "medium"`, capped at `2m`), verifies zero remaining markers, rejects out-of-scope edits and untracked files, and runs `targeted_checks`. Any failure rolls back the merge.
8. **Wave & final checks**: `gate.RunWaveChecks` runs asynchronously per completed wave (skipped when changes are non-code or covered by single-task `targeted_checks`). `final_checks` run sequentially after all tasks reach `DONE` unless `--skip-final` is set.

### Task statuses

| Status | Meaning |
| --- | --- |
| `TODO` | Ready once `depends_on` tasks are `DONE`. |
| `IN_PROGRESS` | Running; reset to `TODO` on `SIGINT`/`SIGTERM` or `takt resume`. |
| `GATE_PASSED` | Passed deterministic gate; awaiting git integration. |
| `INTEGRATE_FAILED` | Worker and gate passed, but commit/merge failed; retry resumes integration only. |
| `DONE` | Integrated onto `feature_branch` with `commit_hash`. |
| `BLOCKED` | Exhausted attempts or stopped on `NEED_FILE:` / scope error. |

## 3. Configuration and schema

### `.agents/orchestrator.json`

Optional repo defaults merged when top-level `PLAN.json` fields are empty (generate with `takt init`):

```json
{
  "default_model": "deepseek/deepseek-v4.1-flash",
  "runner": "opencode",
  "runners": {
    "my-agent": {
      "binary": "my-agent-cli",
      "args": ["run", "--non-interactive", "{{prompt}}"],
      "model_args": ["--model", "{{model}}"],
      "prompt_mode": "arg",
      "output_format": "text",
      "env_allow": ["MY_AGENT_API_KEY"]
    }
  },
  "escalation_model": "anthropic/claude-sonnet-4-5",
  "auditor_model": "openai/gpt-5-mini",
  "auditor_runner": "opencode",
  "shared_context": ["package.json", "src/api/handler.ts#HandleRequest"],
  "exclude_rules": ["communication-protocol.md", "git-workflow.md"],
  "force_inline_rules": ["debugging-protocol.md", "engineering-preferences.md", "security-hygiene.md"],
  "worktree_copies": ["web/dist"],
  "worktree_setup_cmd": "pnpm install --frozen-lockfile",
  "wave_checks": ["pnpm typecheck"],
  "final_checks": ["pnpm test"]
}
```

- Extra repo fields: `model`, `fallback_runner`, `fallback_model`, `escalation_chain`, `allow_main`, `policy` (`branch_pattern`, `forbidden_terms`, `commit_pattern`, `allow_main`), `context_pack` (`enabled`, `budget_bytes`, `max_files`).
- Custom runners: user-level config lives in `~/.config/takt/runners.json` (or `$TAKT_RUNNERS_CONFIG`) and is overridden by repo `runners`. `RunnerSpec` also supports `thinking_args`, `env`, `audit_args`, `sandbox_write_dirs`, `stdin_fallback`, `stdin_args`, `output_parser` (`text_paths`, `tool_paths`, `file_paths`, `error_paths`, `usage_path`), and `tool_guidance`.
- Built-in runners: `pi`, `opencode`, `commandcode` (`cmd`), `kiro` (`kiro-cli`), `kilo` / `kilocode` (`kilo`), `cursor` (`cursor-agent`), `copilot` / `github-copilot` (`copilot`), `claude`, `codex`.

### `.agents/PLAN.json`

Schema: [`plan.schema.json`](../plan.schema.json). Supports `.json`, `.jsonc` (`//` and `/* */` comments, trailing commas), and `.yaml`/`.yml` inputs (runtime state updates write formatted JSON).

- **Top-level**: `$schema`, `feature_branch` (required; `main`/`master` disallowed unless `allow_main` or `policy.allow_main`), `base_commit`, `model`, `runner`, `escalation_model`, `fallback_runner`, `fallback_model`, `escalation_chain`, `auditor_model`, `auditor_runner`, `shared_context`, `exclude_rules`, `force_inline_rules`, `wave_checks`, `final_checks`, `worktree_copies`, `worktree_setup_cmd`, `tasks`.
- **Per-task**: `id`, `wave`, `depends_on`, `title`, `status`, `attempts`, `thinking` (`low`/`medium`/`high`), `model`, `runner`, `fallback_runner`, `fallback_model`, `escalation_chain`, `timeout`, `commit_message`, `writable_files`, `context_files`, `requirements`, `acceptance_criteria`, `targeted_checks`, `needs_node_modules`, `non_testable`, `worktree_copies`, `commit_hash`, `last_error`, `duration_sec`, `usage`.
- **Context specs**:
  - `path/to/file.ts`: full file with `L<num>: ` prefixes (UTF-8 safe 24 KB cap).
  - `path/to/file.ts:10-80`: 1-based inclusive line range.
  - `path/to/file.ts#Symbol` or `Type.Method`: AST symbol slice (Go AST or multi-language regex).

## 4. CLI flags and subcommands

### Flags

| Flag | Default | Description |
| --- | --- | --- |
| `--plan` | `.agents/PLAN.json` | Plan file path (`.json`, `.jsonc`, `.yaml`, `.yml`) |
| `--review` | `.agents/REVIEW.md` | Review markdown path |
| `--report` | `.agents/last-run.json` | Structured JSON run report path (empty disables) |
| `--status` | `.agents/status.json` | Live atomic JSON progress path (empty disables) |
| `--events` | `text` | Stdout progress format: `text` or `json` (NDJSON) |
| `--run-id` | auto | Explicit run ID grouping concurrent single-task runs under `.agents/runs/<run-id>/` |
| `--no-integrate` | `false` | Commit verified changes on `wt/<id>` without merging onto `feature_branch` |
| `--events-file` | `""` | Optional extra NDJSON events output file path |
| `--concurrency` | `3` | Max parallel tasks |
| `--timeout` | `6m0s` | Default per-task timeout |
| `--idle-timeout` | `2m0s` | Kill worker if no stdout JSON events arrive (`0` disables) |
| `--sandbox` | `false` | OS sandbox (`sandbox-exec` on macOS, `bwrap` on Linux) |
| `--runner` | `""` | Worker adapter (built-in or custom; empty auto-detects) |
| `--task` | `""` | Run or recover a single task ID |
| `--skip-worker` | `false` | Skip worker and run gate + integration on existing worktree |
| `--feedback` | `""` | Feedback file path for `--task` recovery |
| `--commit-msg` | `""` | Override commit message for `--task` |
| `--skip-final` | `false` | Skip `final_checks` (deprecated alias: `--no-final-checks`) |
| `--max-tokens` | `0` | Cumulative token budget (`0` disables) |
| `--plain` | `false` | Plain stdout progress (no TTY rendering) |
| `--dry-run` | `false` | Validate schema, DAG, overlaps, budgets, shell syntax, and preflight |
| `--watch` | `false` | Live TUI polling `--status` until terminal states |
| `--clean` | `""` | Remove worktree and `wt/<id>` branch for task ID |
| `--auto-clean` | `false` | Clean `DONE` worktrees after run |
| `--prune-stale` | `false` | Clean `DONE` worktrees, orphan `.worktrees/*`, and stale `wt/*` branches |

### Subcommands

| Command | Purpose |
| --- | --- |
| `takt init [--runner name] [--force]` | Detect runners and project checks; write `.agents/orchestrator.json` |
| `takt new <goal> [--plan path] [--branch name] [--force]` | Scaffold a starter plan from `<goal>` with auto-detected checks and `base_commit` (default branch `feat/<goal-slug>`) |
| `takt run [flags...]` | Run orchestration (same as bare `takt`) |
| `takt doctor [--plan path] [--runner name] [--all-runners] [--sandbox] [--probe-version] [--json]` | Run preflight, git, sandbox, plan, and runner diagnostics |
| `takt check [--plan path] [--task id] [--dry-run] [--json]` | Lint `PLAN.json` and run dry-run validation |
| `takt lint [--plan path] [--json]` | Inspect schema, `writable_files` overlaps, missing checks, wide scopes, and critical path |
| `takt plan-optimize [--plan path] [--write] [--json]` | Serialize overlapping `writable_files` via `depends_on` and compact waves |
| `takt status [--status path] [--run-id id] [--json]` | Print `.agents/status.json` or aggregate `.agents/runs/<id>/tasks/*.json` with `process_alive` |
| `takt ready [--plan path] [--concurrency N] [--json]` | List disjoint tasks eligible to dispatch concurrently |
| `takt integrate <id> [--plan path] [--review path] [--commit-msg msg] [--run-id id] [--events fmt]` | Merge a `GATE_PASSED` task worktree under `.agents/.state.lock` |
| `takt events [--run-id id] [--after seq] [--task id] [--limit N] [--follow] [--events-file path]` | Read or follow NDJSON events after a sequence cursor |
| `takt pause` | Enqueue `pause` in `.agents/control.jsonl` |
| `takt mcp [--repo path] [--lock-repo]` | Run `takt` as a stdlib stdio MCP server (`--repo` pinning is always enforced; `--lock-repo` is a compatibility no-op; config snippets via `takt mcp config --client <name>`) |
| `takt watch [--status path] [--interval sec]` | Watch `.agents/status.json` until completion (default `1s`) |
| `takt clean [task-id] [--plan path] [--prune-stale]` | Clean worktree and `wt/<id>` branch, or prune stale worktrees |
| `takt retry <id> [--reset] [--plan path]` | Reset `BLOCKED` or failed task to `TODO` (`--reset` clears `attempts` and `commit_hash`) |
| `takt approve-scope <id> <file> [--plan path]` | Add `<file>` to `writable_files` and unblock to `TODO` (queues via `.agents/control.jsonl` if exclusively locked) |
| `takt inspect <id> [--plan path] [--lines N] [--diff] [--raw]` | Show task status, metadata, usage, `last_error`, readable/`--raw` log tail (default `20`), and `--diff` |
| `takt resume [flags...]` | Reset `IN_PROGRESS` tasks to `TODO` and resume |
| `takt help` | Print subcommand help |

## 5. Security, sandboxing, and artifacts

- Env hygiene (`worker.SanitizeWorkerEnv`): strips host secrets (`DATABASE_URL`, `AWS_*`, `GCP_*`, `AZURE_*`, `STRIPE_*`, `*_SECRET`, `*_PASSWORD`, `*_PRIVATE_KEY`, `GITHUB_TOKEN`, `SSH_AUTH_SOCK`, etc.) and passes only allowlisted toolchain/provider vars plus `AGY_RULES_EXCLUDE` and `AGY_RULES_FORCE_INLINE`.
- Symlink guard (`vcs.CopyPathRecursive`): uses `os.Lstat`, caps depth at `32`, and rejects symlinks escaping the source root.
- OS sandbox (`worker.WrapSandboxCmd`): restricts writes to the worktree, temp dirs, and toolchain caches via `sandbox-exec` (macOS) or `bwrap` (Linux).
- Check cache (`.takt/cache/`): caches passing `targeted_checks` and `wave_checks` by git `HEAD`, dirty/untracked SHA-256, and command. Failures are never cached; set `TAKT_NO_CHECK_CACHE=1` to bypass.
- `.agents/` artifacts:
  - `status.json`: live atomic snapshot for `--watch`.
  - `logs/<id>.log`: active worker JSONL logs (5 MB rotation).
  - `runs/<run-id>/events.jsonl` & `tasks/<id>.json`: sequenced NDJSON event stream and per-task live state for concurrent single-task runs.
  - `runs/<run-id>/ledger.jsonl` & `logs/`: append-only run ledger and archived logs (retains last 20 runs).
  - `locks/task-<id>.lock` & `.state.lock`: per-task exclusive locks and short-lived state/git critical-section lock.
  - `last-run.json`: latest run summary.
  - `history.jsonl`: cross-run history used by `--dry-run` (`[HIST]`) for `timeout`, `thinking`, `model`, and fail-fast hints.

## 6. External orchestration and exit codes

External harnesses can drive `takt` concurrently in two ways:

1. **Direct CLI + NDJSON (no MCP):** poll `takt ready --json`, spawn one `takt run --task <id> --run-id <run-id> --events json --no-integrate` per task, observe progress via stdout or `takt events --run-id <run-id> --follow`, and merge sequentially with `takt integrate <id>`.
2. **Stdio MCP adapter:** run `takt mcp --repo <path>` (print client config with `takt mcp config --client antigravity|claude|codex|cursor|opencode|generic`). Repository pinning to `--repo` is always enforced; `--lock-repo` is kept as a compatibility no-op. It exposes 8 tools (`takt_check`, `takt_start`, `takt_run`, `takt_status`, `takt_events`, `takt_wait`, `takt_inspect`, `takt_control`) and 5 resource patterns (`takt://status`, `takt://plan`, `takt://events`, `takt://tasks/{id}/log`, `takt://tasks/{id}/diff`).
   - On stdin EOF or read error, `Serve` cancels in-flight RPCs and background `takt_start` subprocesses.
   - `resources/subscribe` and `resources/unsubscribe` are not supported and return `CodeMethodNotFound`.
   - `takt_wait` does not poll external runs (`len(sessions) == 0`). It snapshots `AggregateRunStatus` immediately and returns `finished: false` with `timed_out: false` when `live.State == "running"` or `live.ActiveWorkers > 0`.

Deterministic exit codes for `takt run --task <id>` and `takt integrate` (full-DAG `takt run` returns `1` on failure):

| Code | Meaning |
| --- | --- |
| `0` | Success (`DONE` or `GATE_PASSED`) |
| `1` | Generic error |
| `2` | Task reached `BLOCKED` |
| `3` | Worker requested scope expansion (`NEED_FILE: <path>`) |
| `4` | Integration failed (`INTEGRATE_FAILED`) |
