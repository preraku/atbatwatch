#!/usr/bin/env bash
set -euo pipefail

# Run N warm and M cold CI benchmark trials on an isolated temporary worktree
# branch, parse results with parse_run.py, and clean up temporary resources.

WARM=3
COLD=0
BASE_REF="main"
WORKFLOW_FILE=".github/workflows/ci.yml"
CACHE_EPOCH_VAR="CACHE_EPOCH"
TOUCH_FILE=""
KEEP_ARTIFACTS="false"

usage() {
  cat <<'EOF'
Usage: run_trials.sh [options]

Options:
  --warm N                 Number of warm-cache trials (default: 3)
  --cold M                 Number of cold-cache trials (default: 0)
  --base <ref>             Base git ref to branch from (default: main)
  --workflow-file <path>   Workflow file containing CACHE_EPOCH (default: .github/workflows/ci.yml)
  --cache-epoch-var <NAME> Env var name bumped for cold trials (default: CACHE_EPOCH)
  --touch <rel-path>       File to prepend/update a 1-line comment in per trial (else --allow-empty)
  --keep-artifacts         Do not delete temp branch/worktree/caches on exit
  -h, --help               Show this help
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --warm) WARM="$2"; shift 2 ;;
    --cold) COLD="$2"; shift 2 ;;
    --base) BASE_REF="$2"; shift 2 ;;
    --workflow-file) WORKFLOW_FILE="$2"; shift 2 ;;
    --cache-epoch-var) CACHE_EPOCH_VAR="$2"; shift 2 ;;
    --touch) TOUCH_FILE="$2"; shift 2 ;;
    --keep-artifacts) KEEP_ARTIFACTS="true"; shift ;;
    -h|--help) usage; exit 0 ;;
    *) echo "Unknown option: $1" >&2; usage >&2; exit 2 ;;
  esac
done

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(git rev-parse --show-toplevel)"
TS="$(date +%Y%m%d%H%M%S)"
BENCH_BRANCH="ci-bench-tmp-${TS}"
WORKTREE_DIR="/tmp/ci-bench-${TS}"
COLD_PREFIX="bench-cold-${TS}"
BRANCH_PUSHED="false"
RUN_IDS=()

cleanup() {
  if [[ "$KEEP_ARTIFACTS" == "true" ]]; then
    echo "Keeping temporary branch=${BENCH_BRANCH} worktree=${WORKTREE_DIR}"
    return
  fi
  if [[ "$BRANCH_PUSHED" == "true" ]]; then
    git -C "$REPO_ROOT" push origin --delete "$BENCH_BRANCH" >/dev/null 2>&1 || true
  fi
  if [[ -d "$WORKTREE_DIR" ]]; then
    git -C "$REPO_ROOT" worktree remove --force "$WORKTREE_DIR" >/dev/null 2>&1 || true
  fi
  git -C "$REPO_ROOT" branch -D "$BENCH_BRANCH" >/dev/null 2>&1 || true

  if command -v gh >/dev/null 2>&1; then
    while read -r cid ckey; do
      if [[ -n "$cid" ]]; then
        echo "Deleting temp cache ${cid} (${ckey})"
        gh cache delete "$cid" >/dev/null 2>&1 || true
      fi
    done < <(gh cache list --limit 100 --json id,key --jq ".[] | select(.key | contains(\"${COLD_PREFIX}\")) | \"\(.id) \(.key)\"" 2>/dev/null || true)
  fi
}
trap cleanup EXIT

update_touch_file() {
  local label="$1"
  if [[ -z "$TOUCH_FILE" ]]; then
    return
  fi
  python3 - "$WORKTREE_DIR/$TOUCH_FILE" "$label" <<'PY'
import sys
from pathlib import Path

path = Path(sys.argv[1])
label = sys.argv[2]
prefix = "# ci-bench:" if path.suffix in {".py", ".sh", ".yml", ".yaml", ".toml"} else "// ci-bench:"
marker = f"{prefix} {label}"
lines = path.read_text().splitlines()
if lines and lines[0].startswith(prefix):
    lines[0] = marker
else:
    lines.insert(0, marker)
path.write_text("\n".join(lines) + "\n")
PY
  git -C "$WORKTREE_DIR" add "$TOUCH_FILE"
}

bump_cache_epoch() {
  local new_epoch="$1"
  python3 - "$WORKTREE_DIR/$WORKFLOW_FILE" "$CACHE_EPOCH_VAR" "$new_epoch" <<'PY'
import re
import sys
from pathlib import Path

path = Path(sys.argv[1])
var = sys.argv[2]
new_val = sys.argv[3]
text = path.read_text()
pattern = re.compile(rf"^(\s*{re.escape(var)}:\s*).*$", re.MULTILINE)
updated, count = pattern.subn(rf"\g<1>{new_val}", text, count=1)
if count != 1:
    raise SystemExit(f"Could not find '{var}:' in {path}")
path.write_text(updated)
PY
  git -C "$WORKTREE_DIR" add "$WORKFLOW_FILE"
}

wait_for_run() {
  local label="$1"
  local sha
  sha="$(git -C "$WORKTREE_DIR" rev-parse --short HEAD)"
  local run_id=""
  for _ in $(seq 1 15); do
    run_id="$(gh run list --branch "$BENCH_BRANCH" --limit 5 --json databaseId,headSha --jq ".[] | select(.headSha | startswith(\"${sha}\")) | .databaseId" | head -n 1 || true)"
    if [[ -n "$run_id" ]]; then
      break
    fi
    sleep 2
  done
  if [[ -z "$run_id" ]]; then
    echo "ERROR: could not find GHA run for ${label} (${sha})" >&2
    exit 1
  fi
  echo "${label}: run=${run_id} sha=${sha}"
  gh run watch "$run_id" --exit-status >/dev/null
  RUN_IDS+=("$run_id")
}

echo "Creating temp worktree ${WORKTREE_DIR} on branch ${BENCH_BRANCH} (from ${BASE_REF})"
git -C "$REPO_ROOT" worktree add -b "$BENCH_BRANCH" "$WORKTREE_DIR" "$BASE_REF" >/dev/null
git -C "$WORKTREE_DIR" push -u origin "$BENCH_BRANCH" >/dev/null
BRANCH_PUSHED="true"

for ((i = 1; i <= WARM; i++)); do
  update_touch_file "warm-${i}"
  if [[ -n "$TOUCH_FILE" ]]; then
    git -C "$WORKTREE_DIR" commit -m "bench: warm trial ${i}" >/dev/null
  else
    git -C "$WORKTREE_DIR" commit --allow-empty -m "bench: warm trial ${i}" >/dev/null
  fi
  git -C "$WORKTREE_DIR" push origin "$BENCH_BRANCH" >/dev/null
  wait_for_run "warm-${i}"
done

for ((c = 1; c <= COLD; c++)); do
  bump_cache_epoch "${COLD_PREFIX}-${c}"
  update_touch_file "cold-${c}"
  git -C "$WORKTREE_DIR" commit -m "bench: cold trial ${c}" >/dev/null
  git -C "$WORKTREE_DIR" push origin "$BENCH_BRANCH" >/dev/null
  wait_for_run "cold-${c}"
done

if [[ "${#RUN_IDS[@]}" -gt 0 ]]; then
  echo ""
  python3 "$SCRIPT_DIR/parse_run.py" "${RUN_IDS[@]}"
fi
