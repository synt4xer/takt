# takt reference guide

`takt` is a Go CLI that executes multi-task coding plans from `.agents/PLAN.json` using isolated `git worktree` sandboxes, DAG/wave scheduling, deterministic verification gates, and pluggable worker adapters.

## 1. Architecture and package layout

```text
takt/
├── cmd/
│   ├── main.go              # Cobra root command and CLI flags
│   ├── preflight.go         # Environment, git, DAG, and context-budget checks
│   ├── run.go               # Orchestration runner setup and execution loop
│   ├── subcommands.go       # retry, approve-scope, inspect, resume, lint, plan-optimize
│   └── doctor.go            # Runner, sandbox, git, and plan diagnostics (`takt doctor`)
├── plan.schema.json         # JSON Schema for .agents/PLAN.json
├── Makefile                 # Optimized build, test, coverage, and release targets
├── docs/REFERENCE.md        # Technical reference
├── skills/takt/SKILL.md     # Agent skill for authoring and running plans
└── internal/
    ├── plan/                # Plan/RepoConfig loading, schema validation, DAG checks, AST/context slicing, prompt builder
    ├── vcs/                 # Git helpers, flock lock, worktree lifecycle, asset copy, allowlist inspection, rebase, prune
    ├── worker/              # WorkerAdapter registry, env sanitization, OS sandbox, rate limiter, loop detector
    ├── verifier/            # Cross-model read-only diff auditor and structured verdict parser
    ├── gate/                # Deterministic task gate (gofmt, Go diff semantics, targeted_checks, wave_checks, shell syntax)
    ├── scheduler/           # Critical-path DAG priority scoring, retry/escalation loop, RunDAG and RunSingleTask
    ├── telemetry/           # Execution summary, last-run.json report, run ledger, log rotation/archiving, history.jsonl heuristics
    └── ui/                  # Atomic status.json tracker and live --watch terminal table
```

### Package dependency graph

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

## 2. Execution lifecycle and state machine

1. Load and merge config: `plan.LoadPlanForRepo` reads `.agents/PLAN.json` and merges defaults from optional `.agents/orchestrator.json`. `plan.PromoteSharedContext` promotes read-only `context_files` referenced by 2 or more tasks into `shared_context`.
2. Acquire advisory lock: `vcs.AcquireOrchestratorLock` acquires a non-blocking `flock` on `.agents/.orchestrator.lock` so concurrent `takt` runs cannot corrupt `PLAN.json` or `HEAD`.
3. Preflight: checks configured runner availability (unless `--skip-worker`), clean working tree outside `.agents/`, `.worktrees/` in `.gitignore` or `.git/info/exclude`, valid `feature_branch` (checking out or creating from `main`/`master`), `base_commit`, DAG validity, context budgets, and warnings (`.githooks/pre-commit`, missing `worktree_copies`, gitignored `//go:embed` assets when `go.mod` exists).
4. Schedule (`scheduler.RunDAG` / `scheduler.RunSingleTask`): wave-only plans without explicit `depends_on` are converted via `plan.SynthesizeWaveDependencies` into an equivalent DAG. `scheduler.SelectReadyDAGTasks` orders ready tasks by critical-path depth, downstream fan-out, wave, and ID, skipping tasks whose `writable_files` overlap active work. Worktrees are created lazily after cooldown checks (`vcs.PrepareWorktree`), symlinking `node_modules` if needed and copying `worktree_copies`.
5. Worker execution and retries (`scheduler.ExecuteTaskWithRetries`): runs up to 3 attempts with automatic `thinking` escalation (`low` to `medium` to `high`) and optional `escalation_model`, `fallback_runner`, or `escalation_chain`. Attempt 2 and later keep `shared_context` and `context_files` anchored to `repoRoot` to preserve KV prompt-cache prefixes, appending a `Retry Handoff` section with `git diff --stat` and patch tail. Workers abort early on `NEED_FILE: <path>` (`worker.ErrScopeExpansion`), tool failure loops (`worker.ToolLoopDetector`: 4 consecutive errors or 3 identical failing tool+target calls), or idle timeout. HTTP 429 or quota errors trigger jittered exponential backoff and adaptive concurrency halving via `worker.RateLimiter` without consuming normal attempts.
6. Deterministic gate (`gate.RunDeterministicGate`): enforces the `writable_files` allowlist and forbids `.agents/` edits (`vcs.InspectWorktreeChanges`). Runs `gofmt -w` on modified `.go` files. When `go.mod` exists (`gate.VerifyGoDiffSemantics`), it rejects unreferenced newly added Go functions or methods and requires `*_test.go` updates for behavioral Go changes unless `non_testable: true`. It then runs `targeted_checks`, rejecting `go test` output with `[no tests to run]` unless `non_testable: true`, and runs `verifier.RunCrossModelAudit` if `auditor_model` is set.
7. Integration (`vcs.IntegrateWorktree`): commits staged `changedFiles` in `.worktrees/<id>` (rolling back the staged index with `git reset -q HEAD` if a pre-commit hook fails), merges `--ff-only` or cherry-picks onto `feature_branch`, archives logs, and removes the worktree.
8. Wave and final checks: `gate.RunWaveChecks` runs asynchronously per completed wave (skipped automatically if all wave changes are non-code or covered by single-task `targeted_checks`). `final_checks` run sequentially after all tasks reach `DONE` unless `--skip-final` or `--no-final-checks` is set.

### Task statuses

| Status | Meaning |
| --- | --- |
| `TODO` | Ready to run once `depends_on` tasks are `DONE`. |
| `IN_PROGRESS` | Currently executing; reset to `TODO` on `SIGINT`/`SIGTERM` or `takt resume`. |
| `GATE_PASSED` | Passed deterministic gate; awaiting git integration. |
| `INTEGRATE_FAILED` | Worker and gate succeeded, but `git commit` or merge/cherry-pick failed; retrying resumes integration without re-running the worker. |
| `DONE` | Integrated onto `feature_branch` with `commit_hash` recorded. |
| `BLOCKED` | Exhausted attempts or stopped on `NEED_FILE:` / scope error. |

## 3. Configuration and schema

### `.agents/orchestrator.json` (optional repo defaults)

Merged into `PLAN.json` whenever top-level fields in `PLAN.json` are empty:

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
  "shared_context": ["go.mod", "internal/api/types.go#Handler"],
  "exclude_rules": ["communication-protocol.md", "git-workflow.md"],
  "force_inline_rules": ["debugging-protocol.md", "engineering-preferences.md", "security-hygiene.md"],
  "worktree_copies": ["web/dist"],
  "worktree_setup_cmd": "pnpm install --frozen-lockfile",
  "wave_checks": ["go vet ./..."],
  "final_checks": ["go test -race ./..."]
}
```

User-level custom runners can live in `~/.config/takt/runners.json` (or `$TAKT_RUNNERS_CONFIG`), and per-repo `runners` in `.agents/orchestrator.json` override them. Each `RunnerSpec` also supports `output_parser` (`text_paths`, `tool_paths`, `file_paths`, `error_paths`, `usage_path`) for custom `json_lines` dot-path extraction, and optional `tool_guidance` to inject invariant per-runner tool instructions into the cached static prompt prefix.

Built-in runners: `pi`, `opencode`, `commandcode` (`cmd`), `kiro` (`kiro-cli`), `kilo` / `kilocode` (`kilo`), `cursor` (`cursor-agent`), `copilot` / `github-copilot` (`copilot`), `claude`, `codex`.

### `.agents/PLAN.json` key fields

Schema definition: [`plan.schema.json`](../plan.schema.json).

- Top-level: `feature_branch` (required, `^(feat|fix|refactor|docs|test|chore)/[a-z0-9-]+$`), `base_commit`, `model`, `runner`, `escalation_model`, `fallback_runner`, `fallback_model`, `escalation_chain`, `auditor_model`, `auditor_runner`, `shared_context`, `exclude_rules`, `force_inline_rules`, `wave_checks`, `final_checks`, `worktree_copies`, `worktree_setup_cmd`, `tasks`.
- Per-task: `id`, `wave`, `depends_on`, `title`, `status`, `attempts`, `thinking` (`low`/`medium`/`high`), `model`, `runner`, `fallback_runner`, `fallback_model`, `escalation_chain`, `timeout`, `commit_message`, `writable_files`, `context_files`, `requirements`, `acceptance_criteria`, `targeted_checks`, `needs_node_modules`, `non_testable`, `worktree_copies`, `commit_hash`, `last_error`, `duration_sec`, `usage`.
- Context file specs:
  - `path/to/file.go`: full file with `L<num>: ` prefixes (UTF-8 and newline-safe 24 KB cap).
  - `path/to/file.go:10-80`: 1-based inclusive line range.
  - `path/to/file.go#FuncName` or `Type.Method`: AST symbol slice (Go AST or generic language regex).

## 4. CLI flags and subcommands

### Flags

| Flag | Default | Description |
| --- | --- | --- |
| `--plan` | `.agents/PLAN.json` | Path to plan JSON |
| `--review` | `.agents/REVIEW.md` | Path to review log markdown |
| `--report` | `.agents/last-run.json` | Structured JSON run report path (empty disables) |
| `--status` | `.agents/status.json` | Live atomic JSON progress path (empty disables) |
| `--events` | `text` | Stdout progress event format: `text` or `json` (NDJSON) |
| `--concurrency` | `3` | Max parallel tasks |
| `--timeout` | `6m0s` | Default per-task timeout |
| `--idle-timeout` | `2m0s` | Kill worker if no stdout JSON events arrive (`0` disables) |
| `--sandbox` | `false` | OS sandbox (`sandbox-exec` on macOS, `bwrap` on Linux) |
| `--runner` | `pi` | Worker adapter (`pi`, `opencode`, `commandcode`, `kiro`, `kilo`, `cursor`, `copilot`, `claude`, `codex`, or custom runner) |
| `--task` | `""` | Execute or recover a single task ID |
| `--skip-worker` | `false` | Skip worker and run gate plus integration on existing worktree |
| `--feedback` | `""` | Feedback file path for `--task` recovery |
| `--commit-msg` | `""` | Override commit message for `--task` |
| `--skip-final` / `--no-final-checks` | `false` | Skip `final_checks` |
| `--dry-run` | `false` | Validate schema, DAG, overlap, budgets, shell syntax, and preflight warnings |
| `--watch` | `false` | Live TUI polling `--status` until all tasks reach terminal states |
| `--clean` | `""` | Remove worktree and `wt/<id>` branch for task ID |
| `--auto-clean` | `false` | Clean `DONE` worktrees after run |
| `--prune-stale` | `false` | Clean `DONE` worktrees, orphan `.worktrees/*`, and stale `wt/*` branches |

### Subcommands

- `takt doctor [--plan path] [--runner name] [--all-runners] [--sandbox] [--probe-version] [--json]`: run preflight, git, sandbox, plan, and runner diagnostics.
- `takt lint [--plan path] [--json]`: inspect plan schema, parallel `writable_files` overlaps, missing checks or criteria, wide scopes, and critical-path metrics.
- `takt plan-optimize [--plan path] [--write] [--json]`: serialize overlapping `writable_files` via `depends_on` and compact wave numbers topologically.
- `takt retry <id> [--reset] [--plan path]`: reset a `BLOCKED` or failed task to `TODO` (`--reset` clears `attempts` and `commit_hash`).
- `takt approve-scope <id> <file> [--plan path]`: append `<file>` to `writable_files` and unblock the task to `TODO`.
- `takt inspect <id> [--plan path]`: print task status, metadata, usage, `last_error`, and log tail.
- `takt resume [flags...]`: reset `IN_PROGRESS` tasks to `TODO` and resume execution.
- `takt help`: print subcommand help.

## 5. Security, sandboxing, and telemetry artifacts

- Environment hygiene (`worker.SanitizeWorkerEnv`): strips host secrets (`DATABASE_URL`, `AWS_*`, `GCP_*`, `AZURE_*`, `STRIPE_*`, `*_SECRET`, `*_PASSWORD`, `*_PRIVATE_KEY`, `GITHUB_TOKEN`, `SSH_AUTH_SOCK`, etc.) and passes only allowlisted toolchain/provider variables plus `AGY_RULES_EXCLUDE` and `AGY_RULES_FORCE_INLINE`.
- Symlink and traversal guards (`vcs.CopyPathRecursive`): uses `os.Lstat`, enforces `maxCopyDepth = 32`, and rejects symlinks escaping the source boundary.
- OS sandboxing (`worker.WrapSandboxCmd`): restricts filesystem writes to the task worktree, temp dirs, and toolchain caches via `sandbox-exec` (macOS) or `bwrap` (Linux).
- Deterministic check cache (`.takt/cache/`): caches passing `targeted_checks` and `wave_checks` keyed by git `HEAD` plus dirty/untracked file SHA-256 fingerprint and command (failures are never cached; set `TAKT_NO_CHECK_CACHE=1` to bypass).
- Artifacts under `.agents/`:
  - `.agents/status.json`: live atomic snapshot for `--watch`.
  - `.agents/logs/<id>.log` (5 MB rotation): active worker JSONL logs.
  - `.agents/runs/<run-id>/ledger.jsonl` and `logs/`: append-only per-run ledger and archived logs (retains last 20 runs).
  - `.agents/last-run.json`: structured summary of the latest run.
  - `.agents/history.jsonl`: cross-run historical records used by `--dry-run` (`[HIST]`) to recommend `timeout`, `thinking`, `model`, and fail-fast ordering.
