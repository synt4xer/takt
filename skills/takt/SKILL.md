---
name: takt
description: Orchestrate atomic tasks by authoring .agents/PLAN.json, delegating parallel wave/DAG execution to the global takt binary, and performing consolidated diff audits via .agents/REVIEW.md. Activate when the user asks to run, manage, or resume the takt orchestration loop.
---

# `takt` Skill

Activate when planning, running, resuming, or auditing `.agents/PLAN.json` via the global `takt` binary.

## Execution Contract

1. **Author `.agents/PLAN.json`:**
   - Inspect the target codebase before writing tasks.
   - Use compliant branch naming (`feat/<slug>` or `fix/<slug>`, never `plan`, `phase`, `p0`/`p1`/`p2`, `batch`, `sprint`, `wave`, or `step`).
   - Group parallel tasks by `wave` (or `depends_on` DAG) with mutually disjoint `writable_files`, preloaded `context_files`, `low`/`medium` `thinking`, and fast `targeted_checks`.
   - Confirm the wave/task summary with the user before execution.
2. **Execute Global Runner:**
   - Validate first with `takt -dry-run`.
   - Run `takt -concurrency 3` (add `-sandbox` on macOS/Linux for OS-level filesystem isolation, or `-runner <adapter>` for non-`pi` workers).
   - Use subcommands (`retry`, `approve-scope`, `inspect`, `resume`) or `-skip-worker` / `-feedback` / `-clean <id>` for `BLOCKED` recovery.
3. **Consolidated Final Audit:**
   - Audit `git diff <base_commit>..HEAD` against `acceptance_criteria` and project conventions.
   - On PASS, append `## Consolidated Audit — PASS` to `.agents/REVIEW.md`.
