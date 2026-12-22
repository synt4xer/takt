---
name: takt
description: Orchestrate atomic coding tasks by authoring .agents/PLAN.json, running lint/dry-run checks, delegating parallel DAG/wave execution to the global takt binary, and auditing via .agents/REVIEW.md. Activate when the user asks to plan, run, resume, or audit with takt.
---

# `takt` Skill

Use when planning, validating, running, recovering, or auditing `.agents/PLAN.json` with the global `takt` binary.

## 1. Preflight & Author `.agents/PLAN.json`

- Bootstrap repo defaults once with `takt init` (generates `.agents/orchestrator.json`), or run `takt doctor` if runner, git, or sandbox readiness is unverified.
- Scaffold a starter plan with `takt new "<goal>" [--plan path] [--branch name]` (auto-detects `base_commit` and project checks), or author directly in `.json`, `.jsonc`, or `.yaml`/`.yml` (note: runtime updates write formatted JSON).
- Inspect target files before authoring tasks; set a `feature_branch` (anything except `main`/`master` unless `allow_main` or `policy` is configured; respect any repo `policy.branch_pattern` / `policy.forbidden_terms`).
- Keep `writable_files` disjoint across parallel tasks or serialize dependencies with `depends_on`; slice `context_files` (`path:start-end` or `path#Symbol`); prefer `low`/`medium` `thinking` and fast `targeted_checks` (set `non_testable: true` for non-testable code tasks).
- Configure defaults in `.agents/orchestrator.json` or per-plan/task overrides: `runner` (auto-detected if empty; `pi`, `opencode`, `commandcode`, `kiro`, `kilo`, `cursor`, `copilot`, `claude`, `codex`, or custom), `default_model`/`model`, `fallback_runner`/`fallback_model`, `escalation_model`/`escalation_chain`, `auditor_runner`/`auditor_model`, `shared_context`, `wave_checks`, `final_checks`, `worktree_copies`, `worktree_setup_cmd`.
- Confirm the task/wave summary with the user before execution.

## 2. Validate, Optimize & Run

1. `takt lint`: check `writable_files` overlaps, missing checks/criteria, and critical path (`takt plan-optimize --write` to serialize overlaps and compact waves).
2. `takt check --dry-run` (or `takt --dry-run`): validate schema, DAG, context budgets, and `[HIST]` hints.
3. `takt --concurrency 3`: execute waves/DAG:
   - `--sandbox` for OS-level write isolation (`sandbox-exec` / `bwrap`)
   - `--runner <adapter>` to override auto-detected or configured runner
   - `--events json` or `--plain` for non-TTY output; `--max-tokens <n>` for budget cap; `--skip-final` to skip `final_checks`
   - `--auto-clean` to remove `DONE` worktrees after run; `--watch` (or `takt status --json`) to monitor `.agents/status.json`
4. **Concurrent external orchestration (non-MCP):**
   - `takt ready --json` to list disjoint tasks safe to run in parallel.
   - `takt run --task <id> --run-id <run-id> --events json --no-integrate` (uses shared orchestrator lock + per-task lock, writes `.agents/runs/<run-id>/events.jsonl` and `tasks/<id>.json`).
   - Observe with `takt status --run-id <run-id> --json` or `takt events --run-id <run-id> --after <seq>`.
   - Merge verified tasks under `.agents/.state.lock` with `takt integrate <id>`.
   - Handle exit codes deterministically: `0` ok, `1` error, `2` blocked, `3` `NEED_FILE:` scope expansion, `4` integrate failed.
5. **MCP server mode:** `takt mcp --repo <path>` (config snippets via `takt mcp config --client antigravity|claude|codex|cursor|opencode|generic`). `--repo` pinning is always enforced (`--lock-repo` is a compatibility no-op). See `docs/REFERENCE.md` for `takt_wait` external-run behavior and unsupported `resources/subscribe`.

## 3. Recover & Clean Up

- Inspect a task: `takt inspect <id>` (add `--diff` for worktree diff, `--raw` for raw logs)
- Expand scope after `NEED_FILE:`: `takt approve-scope <id> <file>`
- Retry failed/`BLOCKED` task: `takt retry <id>` (add `--reset` to clear attempts)
- Resume interrupted run (`IN_PROGRESS`): `takt resume`
- Verify/integrate manual worktree edits: `takt --task <id> --skip-worker [--feedback <file>]`
- Clean stale worktrees/branches: `takt --clean <id>` or `takt --prune-stale`

## 4. Consolidated Final Audit (Manual Agent Step)

- Review `git diff <base_commit>..HEAD` against `acceptance_criteria` and project conventions.
- On PASS, append `## Consolidated Audit: PASS` to `.agents/REVIEW.md`.
