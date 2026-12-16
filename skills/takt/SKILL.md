---
name: takt
description: Orchestrate atomic coding tasks by authoring .agents/PLAN.json, running lint/dry-run checks, delegating parallel DAG/wave execution to the global takt binary, and auditing via .agents/REVIEW.md. Activate when the user asks to plan, run, resume, or audit with takt.
---

# `takt` Skill

Use when planning, validating, running, recovering, or auditing `.agents/PLAN.json` with the global `takt` binary.

## 1. Preflight & Author `.agents/PLAN.json`

- Run `takt doctor` first if runner, git, or sandbox readiness is unverified.
- Inspect target files before authoring tasks; set a compliant `feature_branch` (`feat/<slug>`, `fix/<slug>`, `refactor/<slug>`, `docs/<slug>`, `test/<slug>`, `chore/<slug>`; never `plan`, `phase`, `p0`/`p1`/`p2`, `batch`, `sprint`, `wave`, `step`).
- Keep `writable_files` disjoint across parallel tasks; slice `context_files` (`path:start-end` or `path#Symbol`); prefer `low`/`medium` `thinking` and fast `targeted_checks`.
- Set repo defaults in `.agents/orchestrator.json` or per-plan/task overrides: `runner` (`pi`, `opencode`, `commandcode`, `kiro`, `kilo`, `cursor`, `copilot`, `claude`, `codex`, or custom), `fallback_runner`/`fallback_model`, `escalation_chain`, `auditor_model`, `wave_checks`, `final_checks`, `worktree_copies`.
- Confirm the task/wave summary with the user before execution.

## 2. Validate, Optimize & Run

1. `takt lint` — check `writable_files` overlaps, missing checks/criteria, and critical path (`takt plan-optimize --write` to serialize overlaps and compact waves).
2. `takt --dry-run` — validate schema, DAG, context budgets, and `[HIST]` hints.
3. `takt --concurrency 3` — execute waves/DAG:
   - `--sandbox` for OS-level write isolation (`sandbox-exec` / `bwrap`)
   - `--runner <adapter>` to override default `pi` worker
   - `--events json` for NDJSON stdout progress; `--auto-clean` to remove `DONE` worktrees after run
   - `--watch` in a second terminal to monitor `.agents/status.json`

## 3. Recover & Clean Up

- Inspect a task: `takt inspect <id>`
- Expand scope after `NEED_FILE:`: `takt approve-scope <id> <file>`
- Retry failed/`BLOCKED` task: `takt retry <id>` (add `--reset` to clear attempts)
- Resume interrupted run (`IN_PROGRESS`): `takt resume`
- Verify/integrate manual worktree edits: `takt --task <id> --skip-worker [--feedback <file>]`
- Clean stale worktrees/branches: `takt --clean <id>` or `takt --prune-stale`

## 4. Consolidated Final Audit

- Review `git diff <base_commit>..HEAD` against `acceptance_criteria` and project conventions.
- On PASS, append `## Consolidated Audit — PASS` to `.agents/REVIEW.md`.
