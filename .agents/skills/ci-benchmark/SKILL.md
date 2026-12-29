---
name: ci-benchmark
description: >-
  Benchmarks and audits CI, build, test, and deploy performance across warm and
  cold cache runs using schema-free timing markers and isolated worktree trials.
  Use when the user asks why CI/build/test/deploy times got slower, wants to
  audit or trim CI fat (e.g., periodic reviews), or requests warm/cold A/B
  benchmarking of workflow optimizations.
---

# CI Benchmark & Performance Audit

A layout-agnostic workflow for measuring CI/CD performance across warm and cold
caches without hardcoding service names, test counts, or toolchain trivia.

## Guardrails

1. **Discovery-first**: Read the current `.github/workflows/*.yml` (and any
   compose/Dockerfile/config files it invokes) before proposing or applying
   changes. Never assume specific services, tools, or step names still exist.
2. **Preserve architecture boundaries**: Keep modular container/service
   boundaries intact unless the user explicitly asks to collapse them.
3. **Relative completeness checks**: When optimizing, compare before vs. after
   dynamically (confirm no checks, test suites, packages, or deploy stages were
   silently dropped or skipped via result caching).
4. **Isolated trials**: Run active benchmarks in a temporary `git worktree`
   branch so the user's working tree, production deployments, and primary
   warm caches are untouched. Always clean up temp branches, worktrees, and
   temp cold caches afterward.
5. **Statistical hygiene**: Single GitHub-hosted runner timings fluctuate with
   assigned region and noisy neighbors. Always separate **warm** vs. **cold**
   runs, record runner `Region`, and compare **min / median / max** across
   multiple trials (`--warm 3`, plus `--cold 1` or `--cold 2` when cache or
   compile behavior changed).

## Mode 1: Passive Audit (zero CI runs triggered)

Use for periodic check-ins ("where is the fat?") or investigating regressions:

```bash
.agents/skills/ci-benchmark/scripts/parse_run.py --branch main --last 10
```

Add `--json` for structured data, or pass explicit run IDs:

```bash
.agents/skills/ci-benchmark/scripts/parse_run.py <run_id> [<run_id> ...]
```

Compare observed warm/cold medians and slowest-test lines against the current
snapshot in [references/baselines.md](./references/baselines.md). Check runner
regions before calling a shift a regression. Also watch for stale build caches:
if `test/go_race` jumps sharply on a warm `cache-hit` run (e.g., `>8s` vs `~4–5s`
baseline), check whether new Go packages/imports missed the immutable cache key
or `CACHE_EPOCH` needs a bump.

## Mode 2: Active A/B Benchmarking

Use after changing workflow, build, cache, or test performance:

```bash
.agents/skills/ci-benchmark/scripts/run_trials.sh \
  --warm 3 --cold 1 \
  --touch <path/to/representative-source-file>
```

Flags:
- `--warm N` (default `3`): sequential warm-cache trials on a temp branch.
- `--cold M` (default `0`): sequential cold-cache trials achieved by bumping
  the workflow's `CACHE_EPOCH` env var on the temp branch only.
- `--touch <rel-path>`: updates a 1-line comment per trial so source builds
  re-execute instead of trivially short-circuiting. Omit for `--allow-empty`.
- `--base <ref>` (default `main`), `--workflow-file <path>`,
  `--cache-epoch-var <NAME>`, `--keep-artifacts`.

The script prints the run IDs, invokes `parse_run.py`, and deletes the temp
remote branch, worktree, local branch, and `*bench-cold-*` caches on exit.

Note: branch trials usually skip production deploy steps (`SHOULD_DEPLOY=false`).
Compare branch runs against branch baselines, or add the observed deploy phase
median from recent `main` runs via `parse_run.py --branch main --last 5`.

When a workflow change lands on `main`, overwrite
[references/baselines.md](./references/baselines.md) with the new verified
current snapshot (date, commit SHA, run IDs, regions, warm/cold/docs-only
totals, and per-phase medians) — keep it single-snapshot without historical
rounds or speedup-percentage claims to avoid anchoring future audits. Git
history preserves past snapshots.

## Timing Marker Convention

Workflow steps emit schema-free lines:

```text
[ci-timing] <category>/<phase>=<seconds>
```

`parse_run.py` discovers whatever categories and phases appear in a run's logs
(for example `overhead/*`, `lint/*`, `build/*`, `test/*`, `deploy/*`) and
falls back automatically to native GitHub Actions job/step timestamps when
markers are absent. When adding new jobs, services, or tools, emit matching
`[ci-timing]` lines so they show up in audits with zero script changes.
