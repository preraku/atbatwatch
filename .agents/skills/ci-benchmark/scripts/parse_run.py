#!/usr/bin/env python3
"""Schema-free GitHub Actions CI run timing parser.

Discovers `[ci-timing] <category>/<phase>=<seconds>` markers dynamically from
run logs and falls back to native GitHub Actions job/step durations when
markers are absent. Stdlib-only.
"""

import argparse
import datetime
import json
import re
import statistics
import subprocess
import sys
from collections import defaultdict
from typing import Any

TIMING_RE = re.compile(
    r"\[ci-timing\]\s+([a-zA-Z0-9_.-]+/[a-zA-Z0-9_.-]+)=(\d+(?:\.\d+)?)"
)
ANSI_CMD_ECHO_RE = re.compile(r"\x1b\[36;1m|\^\[\[36;1m")
PYTEST_SUMMARY_RE = re.compile(r"=+\s*(.+?\bin\s+[\d.]+s)\s*=+")
PYTEST_SLOW_RE = re.compile(r"^\s*([\d.]+s)\s+(call|setup|teardown)\s+(\S+)")


def parse_ts(value: str | None) -> datetime.datetime | None:
    if not value:
        return None
    return datetime.datetime.fromisoformat(value.replace("Z", "+00:00"))


def fmt_s(seconds: float | None) -> str:
    if seconds is None:
        return "-"
    if seconds >= 120:
        mins = int(seconds // 60)
        rem = seconds - mins * 60
        return f"{mins}m{rem:04.1f}s"
    return f"{seconds:.1f}s"


def gh_json(args: list[str]) -> Any:
    out = subprocess.check_output(["gh", *args], text=True)
    return json.loads(out)


def list_recent_run_ids(branch: str, last: int, workflow: str | None) -> list[str]:
    cmd = [
        "run",
        "list",
        "--branch",
        branch,
        "--status",
        "completed",
        "--limit",
        str(max(last * 2, last)),
        "--json",
        "databaseId,conclusion",
    ]
    if workflow:
        cmd += ["--workflow", workflow]
    runs = gh_json(cmd)
    ids = [str(r["databaseId"]) for r in runs if r.get("conclusion") == "success"]
    return ids[:last]


def classify_cache(cache_events: list[tuple[str, str]]) -> str:
    """Classify cache state from ordered (step/label, 'hit'|'miss') events."""
    if not cache_events:
        return "unknown"
    hits = sum(1 for _, state in cache_events if state == "hit")
    misses = sum(1 for _, state in cache_events if state == "miss")
    if misses == 0:
        return "warm"
    if hits == 0:
        return "cold"
    # If the first (usually primary build/module) cache missed while tiny CLI
    # caches hit, treat the run as cold for build benchmarking; otherwise partial.
    first_label, first_state = cache_events[0]
    if first_state == "miss" and any(
        k in first_label.lower() for k in ("go", "mod", "build", "race", "npm", "cargo")
    ):
        return "cold"
    return "partial"


def parse_run(run_id: str) -> dict[str, Any]:
    meta = gh_json(
        [
            "run",
            "view",
            run_id,
            "--json",
            "databaseId,headSha,event,conclusion,createdAt,updatedAt,jobs",
        ]
    )
    log = subprocess.check_output(["gh", "run", "view", run_id, "--log"], text=True)

    created = parse_ts(meta.get("createdAt"))
    updated = parse_ts(meta.get("updatedAt"))
    wall_s = (updated - created).total_seconds() if (created and updated) else None

    jobs = meta.get("jobs") or []
    job_starts = [parse_ts(j.get("startedAt")) for j in jobs if j.get("startedAt")]
    job_ends = [parse_ts(j.get("completedAt")) for j in jobs if j.get("completedAt")]
    job_s = (
        (max(job_ends) - min(job_starts)).total_seconds()
        if (job_starts and job_ends)
        else None
    )
    queue_s = (
        (min(job_starts) - created).total_seconds()
        if (created and job_starts)
        else None
    )

    regions: list[str] = []
    timings: dict[str, float] = {}
    cache_events: list[tuple[str, str]] = []
    cache_hits = 0
    cache_misses = 0
    pytest_summary: str | None = None
    slowest_tests: list[str] = []
    in_durations = False

    for raw_line in log.splitlines():
        if ANSI_CMD_ECHO_RE.search(raw_line):
            continue
        parts = raw_line.split("\t", 2)
        step_name = parts[1] if len(parts) >= 2 else ""
        msg = parts[2] if len(parts) == 3 else raw_line
        # Strip leading ISO timestamp if present.
        msg_body = re.sub(r"^\ufeff?\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d+Z\s*", "", msg)

        if msg_body.startswith("Region:"):
            r = msg_body.split("Region:", 1)[1].strip()
            if r and r not in regions:
                regions.append(r)

        if "Cache hit for:" in msg_body:
            cache_hits += 1
            cache_events.append((step_name, "hit"))
        elif "Cache not found for input keys:" in msg_body:
            cache_misses += 1
            cache_events.append((step_name, "miss"))

        if "printf " not in msg_body:
            m = TIMING_RE.search(msg_body)
            if m:
                timings[m.group(1)] = float(m.group(2))

        pm = PYTEST_SUMMARY_RE.search(msg_body)
        if pm and ("passed" in pm.group(1) or "failed" in pm.group(1)):
            pytest_summary = pm.group(1).strip()

        if "slowest" in msg_body and "durations" in msg_body:
            in_durations = True
            continue
        if in_durations:
            sm = PYTEST_SLOW_RE.match(msg_body)
            if sm:
                slowest_tests.append(f"{sm.group(1)} {sm.group(3)}")
            elif msg_body.startswith("=") or msg_body.startswith("##["):
                in_durations = False

    step_durations: dict[str, float] = {}
    for j in jobs:
        for st in j.get("steps") or []:
            s_start = parse_ts(st.get("startedAt"))
            s_end = parse_ts(st.get("completedAt"))
            name = st.get("name") or ""
            if s_start and s_end and name and not name.startswith("Post "):
                dur = (s_end - s_start).total_seconds()
                if dur > 0:
                    step_durations[f"step/{name}"] = round(dur, 3)

    categories: dict[str, float] = defaultdict(float)
    for k, v in timings.items():
        cat = k.split("/", 1)[0]
        categories[cat] += v

    return {
        "id": str(meta.get("databaseId", run_id)),
        "sha": (meta.get("headSha") or "")[:7],
        "event": meta.get("event") or "",
        "conclusion": meta.get("conclusion") or "",
        "region": ",".join(regions) if regions else "?",
        "wall_s": round(wall_s, 1) if wall_s is not None else None,
        "job_s": round(job_s, 1) if job_s is not None else None,
        "queue_s": round(queue_s, 1) if queue_s is not None else None,
        "cache_state": classify_cache(cache_events),
        "cache_hits": cache_hits,
        "cache_misses": cache_misses,
        "timings": timings,
        "categories": dict(sorted(categories.items())),
        "steps_fallback": step_durations if not timings else {},
        "pytest_summary": pytest_summary,
        "slowest_tests": slowest_tests[:5],
    }


def print_table(headers: list[str], rows: list[list[str]]) -> None:
    if not rows:
        return
    widths = [len(h) for h in headers]
    for row in rows:
        for i, cell in enumerate(row):
            widths[i] = max(widths[i], len(cell))
    line = "  ".join(h.ljust(widths[i]) for i, h in enumerate(headers))
    sep = "  ".join("-" * widths[i] for i in range(len(headers)))
    print(line)
    print(sep)
    for row in rows:
        print("  ".join(c.ljust(widths[i]) for i, c in enumerate(row)))


def render_report(runs: list[dict[str, Any]]) -> None:
    all_cats = sorted({c for r in runs for c in r["categories"].keys()})
    headers = ["Run ID", "SHA", "Cache", "Region", "Wall", "Job", "Queue"] + all_cats
    rows = []
    for r in runs:
        row = [
            r["id"],
            r["sha"],
            f"{r['cache_state']} ({r['cache_hits']}h/{r['cache_misses']}m)",
            r["region"],
            fmt_s(r["wall_s"]),
            fmt_s(r["job_s"]),
            fmt_s(r["queue_s"]),
        ]
        for c in all_cats:
            row.append(fmt_s(r["categories"].get(c)))
        rows.append(row)

    print("=== Runs ===")
    print_table(headers, rows)

    by_state: dict[str, list[dict[str, Any]]] = defaultdict(list)
    for r in runs:
        by_state[r["cache_state"]].append(r)

    for state in ("warm", "cold", "partial", "unknown"):
        group = by_state.get(state)
        if not group:
            continue
        print(f"\n=== Summary: {state} (N={len(group)}) ===")
        phase_vals: dict[str, list[float]] = defaultdict(list)
        using_fallback = all(not r["timings"] for r in group)
        for r in group:
            if r["wall_s"] is not None:
                phase_vals["total/wall"].append(r["wall_s"])
            if r["job_s"] is not None:
                phase_vals["total/job"].append(r["job_s"])
            if r["queue_s"] is not None:
                phase_vals["total/queue"].append(r["queue_s"])
            source = r["steps_fallback"] if using_fallback else r["timings"]
            for k, v in source.items():
                phase_vals[k].append(v)

        label = "Step (fallback)" if using_fallback else "Phase"
        p_rows = []
        for key in sorted(phase_vals.keys()):
            vals = phase_vals[key]
            p_rows.append(
                [
                    key,
                    str(len(vals)),
                    fmt_s(min(vals)),
                    fmt_s(statistics.median(vals)),
                    fmt_s(max(vals)),
                ]
            )
        print_table([label, "N", "Min", "Median", "Max"], p_rows)

    pytest_runs = [r for r in runs if r["pytest_summary"] or r["slowest_tests"]]
    if pytest_runs:
        print("\n=== Test Notes ===")
        for r in pytest_runs:
            summary = r["pytest_summary"] or "-"
            print(f"- {r['id']} ({r['cache_state']}, {r['region']}): {summary}")
            for st in r["slowest_tests"]:
                print(f"    slow: {st}")


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("run_ids", nargs="*", help="GitHub Actions run IDs to inspect")
    parser.add_argument("--branch", help="Fetch recent completed runs for this branch")
    parser.add_argument("--last", type=int, default=10, help="Number of recent runs")
    parser.add_argument("--workflow", help="Optional workflow filename/name filter")
    parser.add_argument("--json", action="store_true", help="Emit JSON output")
    args = parser.parse_args()

    ids = list(args.run_ids)
    if args.branch:
        ids.extend(list_recent_run_ids(args.branch, args.last, args.workflow))
    if not ids:
        parser.error("Provide one or more run IDs or --branch <branch>")

    runs = [parse_run(rid) for rid in dict.fromkeys(ids)]
    if args.json:
        print(json.dumps(runs, indent=2))
    else:
        render_report(runs)
    return 0


if __name__ == "__main__":
    sys.exit(main())
