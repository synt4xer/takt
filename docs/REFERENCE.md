# `takt` Reference Guide

`takt` is a Go CLI that orchestrates multi-task coding plans from `.agents/PLAN.json` using isolated `git worktree` sandboxes, DAG/wave scheduling, deterministic verification gates, and pluggable worker adapters.

---

## 1. Architecture & Package Layout

```text
takt/
├── cmd/
│   ├── main.go              # Thin Cobra CLI entrypoint, flag parsing, preflight, -dry-run, subcommands
│   ├── doctor.go            # Runner, sandbox, and environment diagnostics (`takt doctor`)
│   └── main_test.go         # CLI, preflight, dry-run, and end-to-end integration tests
├── plan.schema.json         # JSON Schema for .agents/PLAN.json
├── docs/REFERENCE.md        # Detailed technical reference
├── skills/takt/SKILL.md     # Agent skill definition for authoring and running plans
└── internal/
    ├── plan/                # Plan/RepoConfig loading, schema validation, DAG checks, AST/context slicing, prompt builder
    ├── vcs/                 # Git helpers, flock lock, worktree lifecycle, asset copy, allowlist inspection, rebase, prune
    ├── worker/              # WorkerAdapter registry (pi, opencode, commandcode, kiro, kilo, cursor, copilot, claude, codex, custom), env sanitization, OS sandbox, rate limiter, loop detector
    ├── verifier/            # Cross-model read-only diff auditor & structured verdict parser
    ├── gate/                # Deterministic task gate (gofmt, Go diff semantics, targeted_checks, wave_checks, shell syntax)
    ├── scheduler/           # Critical-path DAG priority scoring, retry/escalation loop, RunDAG & RunSingleTask
    ├── telemetry/           # Execution summary, last-run.json report, run ledger, log rotation/archiving, history.jsonl heuristics
    └── ui/                  # Atomic status.json tracker and live -watch terminal table
```

### Package Dependency Graph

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

---

## 2. Execution Lifecycle & State Machine

1. **Load & Merge Config**: `plan.LoadPlanForRepo` reads `.agents/PLAN.json` and merges defaults from optional `.agents/orchestrator.json`. `plan.PromoteSharedContext` promotes read-only `context_files` referenced by `>= 2` tasks into `shared_context`.
2. **Advisory Lock**: `vcs.AcquireOrchestratorLock` acquires a non-blocking `flock` on `.agents/.orchestrator.lock` so concurrent `takt` runs cannot corrupt `PLAN.json` or `HEAD`.
3. **Preflight**: Verifies `pi` binary availability (unless `-skip-worker`), clean working tree outside `.agents/`, `.worktrees/` in `.gitignore`, valid `feature_branch` (auto-checking out or creating from `main`/`master`), `base_commit`, DAG validity, context budgets, and preflight warnings (`.githooks/pre-commit`, missing `worktree_copies`, gitignored `//go:embed` assets when `go.mod` exists).
4. **Scheduling (`scheduler.RunDAG` / `scheduler.RunSingleTask`)**:
   - Wave-only plans without explicit `depends_on` are converted via `plan.SynthesizeWaveDependencies` into an equivalent DAG.
   - `scheduler.SelectReadyDAGTasks` prioritizes ready tasks by **critical-path depth**, **downstream fan-out**, **wave**, and **ID**, filtering out tasks with overlapping `writable_files`.
   - Worktrees are materialized lazily after cooldown checks (`vcs.PrepareWorktree`), symlinking `node_modules` if needed and copying `worktree_copies`.
5. **Worker Execution & Retries (`scheduler.ExecuteTaskWithRetries`)**:
   - Runs up to 3 attempts with automatic `thinking` escalation (`low` → `medium` → `high`) and optional `escalation_model` on attempt 3 or repeated error categories.
   - Attempt `>= 2` keeps `shared_context` and `context_files` anchored to `repoRoot` (preserving KV prompt-cache prefix) and appends a `Retry Handoff` section with `git diff --stat` and patch tail.
   - Real-time abort on `NEED_FILE: <path> — <reason>` (`worker.ErrScopeExpansion`), tool failure loops (`worker.ToolLoopDetector`: 4 consecutive errors or 3 identical failing tool+target calls), or idle timeout.
   - HTTP 429 / quota errors trigger jittered exponential backoff and adaptive concurrency halving via `worker.RateLimiter` without consuming normal attempts.
6. **Deterministic Gate (`gate.RunDeterministicGate`)**:
   - Enforces `writable_files` allowlist and forbids `.agents/` edits (`vcs.InspectWorktreeChanges`).
   - Runs `gofmt -w` on modified `.go` files.
   - When `go.mod` exists (`gate.VerifyGoDiffSemantics`): rejects unreferenced newly added Go functions/methods and requires `*_test.go` updates for behavioral Go changes (unless `non_testable: true`).
   - Executes `targeted_checks` and rejects `go test` runs outputting `[no tests to run]` (unless `non_testable: true`).
   - Optionally runs `verifier.RunCrossModelAudit` if `auditor_model` is configured.
7. **Integration (`vcs.IntegrateWorktree`)**:
   - Commits staged `changedFiles` in `.worktrees/<id>` (rolling back staged index with `git reset -q HEAD` if a pre-commit hook fails), merges `--ff-only` or cherry-picks onto `feature_branch`, archives logs, and removes the worktree.
8. **Wave & Final Checks**:
   - `gate.RunWaveChecks` runs asynchronously per completed wave (auto-skipped if all wave changes are non-code or covered by single-task `targeted_checks`).
   - `final_checks` run sequentially after all tasks reach `DONE` (unless `-skip-final` / `-no-final-checks`).

### Task Statuses

| Status | Meaning |
| --- | --- |
| `TODO` | Ready to run once `depends_on` tasks are `DONE`. |
| `IN_PROGRESS` | Currently executing; reset to `TODO` on `SIGINT`/`SIGTERM` or `takt resume`. |
| `GATE_PASSED` | Passed deterministic gate; awaiting git integration. |
| `INTEGRATE_FAILED` | Worker + gate succeeded, but `git commit` or merge/cherry-pick failed; retrying resumes integration without re-running the worker. |
| `DONE` | Integrated onto `feature_branch` with `commit_hash` recorded. |
| `BLOCKED` | Exhausted attempts or stopped on `NEED_FILE:` / scope error. |

---

## 3. Configuration & Schema

### `.agents/orchestrator.json` (Optional Repo Defaults)

Merged into `PLAN.json` whenever top-level fields in `PLAN.json` are empty:

```json
{
  "default_model": "9router/cmc/deepseek/deepseek-v4.1-flash",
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

User-level custom runners can also be defined globally in `~/.config/takt/runners.json` (or `$TAKT_RUNNERS_CONFIG`), and per-repo `runners` in `.agents/orchestrator.json` override them. Each `RunnerSpec` also supports `output_parser` (`text_paths`, `tool_paths`, `file_paths`, `error_paths`, `usage_path`) for custom `json_lines` dot-path extraction.

Built-in runners: `pi`, `opencode`, `commandcode` (`cmd`), `kiro` (`kiro-cli`), `kilo` / `kilocode` (`kilo`), `cursor` (`cursor-agent`), `copilot` / `github-copilot` (`copilot`), `claude`, `codex`.

### `.agents/PLAN.json` Key Fields

Schema definition: [`plan.schema.json`](../plan.schema.json).

- **Top-level**: `feature_branch` (required, `^(feat|fix|refactor|docs|test|chore)/[a-z0-9-]+$`), `base_commit`, `model`, `runner`, `escalation_model`, `fallback_runner`, `fallback_model`, `escalation_chain`, `auditor_model`, `auditor_runner`, `shared_context`, `exclude_rules`, `force_inline_rules`, `wave_checks`, `final_checks`, `worktree_copies`, `worktree_setup_cmd`, `tasks`.
- **Per-task**: `id`, `wave`, `depends_on`, `title`, `status`, `attempts`, `thinking` (`low`/`medium`/`high`), `model`, `runner`, `fallback_runner`, `fallback_model`, `escalation_chain`, `timeout`, `commit_message`, `writable_files`, `context_files`, `requirements`, `acceptance_criteria`, `targeted_checks`, `needs_node_modules`, `non_testable`, `worktree_copies`, `commit_hash`, `last_error`, `duration_sec`, `usage`.
- **Context file specs**:
  - `path/to/file.go` — full file with `L<num>: ` prefixes (UTF-8 & newline-safe 24 KB cap).
  - `path/to/file.go:10-80` — 1-based inclusive line range.
  - `path/to/file.go#FuncName` or `Type.Method` — AST symbol slice (Go AST or generic language regex).

---

## 4. CLI Flags & Subcommands

### Flags

| Flag | Default | Description |
| --- | --- | --- |
| `-plan` | `.agents/PLAN.json` | Path to plan JSON |
| `-review` | `.agents/REVIEW.md` | Path to review log markdown |
| `-report` | `.agents/last-run.json` | Structured JSON run report path (empty disables) |
| `-status` | `.agents/status.json` | Live atomic JSON progress path (empty disables) |
| `-concurrency` | `3` | Max parallel tasks |
| `-timeout` | `6m` | Default per-task timeout |
| `-idle-timeout` | `2m` | Kill worker if no stdout JSON events arrive (`0` disables) |
| `-sandbox` | `false` | OS sandbox (`sandbox-exec` on macOS, `bwrap` on Linux) |
| `-runner` | `pi` | Worker adapter (`pi`, `opencode`, `commandcode`, `kiro`, `kilo`, `cursor`, `copilot`, `claude`, `codex`, or custom runner in `orchestrator.json` / `runners.json`) |
| `-task` | `""` | Execute or recover a single task ID |
| `-skip-worker` | `false` | Skip worker and run gate + integration on existing worktree |
| `-feedback` | `""` | Feedback file path for `-task` recovery |
| `-commit-msg` | `""` | Override commit message for `-task` |
| `-skip-final` / `-no-final-checks` | `false` | Skip `final_checks` |
| `-dry-run` | `false` | Validate schema, DAG, overlap, budgets, shell syntax, and preflight warnings |
| `-watch` | `false` | Live TUI polling `-status` until all tasks reach terminal states |
| `-clean` | `""` | Remove worktree and `wt/<id>` branch for task ID |
| `-auto-clean` | `false` | Clean `DONE` worktrees after run |
| `-prune-stale` | `false` | Clean `DONE` worktrees, orphan `.worktrees/*`, and stale `wt/*` branches |

### Subcommands

- `takt retry <id> [--reset] [-plan path]` — Reset a `BLOCKED` or failed task to `TODO` (`--reset` clears `attempts` and `commit_hash`).
- `takt approve-scope <id> <file> [-plan path]` — Append `<file>` to `writable_files` and unblock task to `TODO`.
- `takt inspect <id> [-plan path]` — Print task status, metadata, usage, `last_error`, and log tail.
- `takt resume [flags...]` — Reset `IN_PROGRESS` tasks to `TODO` and resume execution.
- `takt lint [-plan path] [-json]` — Inspect plan schema, parallel `writable_files` overlaps, missing checks/criteria, wide scopes, and critical-path/bottleneck metrics.
- `takt plan-optimize [-plan path] [-write] [-json]` — Serialize overlapping `writable_files` via `depends_on` and compact wave numbers topologically.
- `takt help` — Print subcommand help.

---

## 5. Security, Sandboxing & Telemetry Artifacts

- **Environment Hygiene (`worker.SanitizeWorkerEnv`)**: Strips host secrets (`DATABASE_URL`, `AWS_*`, `GCP_*`, `AZURE_*`, `STRIPE_*`, `*_SECRET`, `*_PASSWORD`, `*_PRIVATE_KEY`, `GITHUB_TOKEN`, `SSH_AUTH_SOCK`, etc.) and passes only allowlisted toolchain/provider variables plus `AGY_RULES_EXCLUDE` and `AGY_RULES_FORCE_INLINE`.
- **Symlink & Traversal Guards (`vcs.CopyPathRecursive`)**: Uses `os.Lstat`, enforces `maxCopyDepth = 32`, and rejects symlinks escaping the source boundary.
- **OS Sandboxing (`worker.WrapSandboxCmd`)**: Restricts filesystem writes to the task worktree, temp dirs, and toolchain caches via `sandbox-exec` (macOS) or `bwrap` (Linux).
- **Deterministic Check Cache (`.takt/cache/`)**: Caches passing `targeted_checks` and `wave_checks` keyed by git `HEAD` + dirty/untracked file SHA-256 fingerprint + command (failures are never cached; set `TAKT_NO_CHECK_CACHE=1` to bypass).
- **Artifacts under `.agents/`**:
  - `.agents/status.json` — Live atomic snapshot for `-watch`.
  - `.agents/logs/<id>.log` (5 MB rotation) — Active worker JSONL logs.
  - `.agents/runs/<run-id>/ledger.jsonl` & `logs/` — Append-only per-run ledger and archived logs (retains last 20 runs).
  - `.agents/last-run.json` — Structured summary of the latest run.
  - `.agents/history.jsonl` — Cross-run historical records used by `-dry-run` (`[HIST]`) to recommend `timeout`, `thinking`, `model`, and fail-fast ordering.
