# CLAUDE.md

## Commands

- Use `uv` not bare `python`/`python3` when running Python commands.
- Use `colima` not `docker` when running Docker commands locally. If Colima was not already running and you start it (`colima start`), run `colima stop` after tearing down containers so it doesn't sit idle draining battery.

```bash
# Code quality verifications (run on host)
go build ./... && go vet ./...
uv sync --group dev
uv run ruff check acceptance/ && uv run ruff format --check acceptance/

# Acceptance tests (100% Docker — auto-cross-compiles Linux binary, builds/starts/stops stack)
uv run pytest acceptance/ -v

# Or keep the stack running across repeated test runs:
docker compose -f docker-compose.acceptance.yml up -d --build --wait
uv run pytest acceptance/ -v
docker compose -f docker-compose.acceptance.yml down -v

# Spin up the full stack (see docs/local_prod_dry_run.md for full walkthrough, no caddy locally)
docker compose -f docker-compose.prod.yml up -d --build postgres redis migrate poller fanout delivery api

# Logs / status
docker compose -f docker-compose.prod.yml ps
docker compose -f docker-compose.prod.yml logs -f [service]

# Teardown
docker compose -f docker-compose.prod.yml down        # keep volumes
docker compose -f docker-compose.prod.yml down -v     # wipe volumes
```

## Architecture

Four components communicate via Redis Streams:

1. **poller** — polls MLB live feeds every N seconds; emits offense-state changes to `events:transitions`
2. **fanout** — reads `events:transitions`, queries DB for followers, writes per-user jobs to `events:deliveries`
3. **delivery** — reads `events:deliveries`, POSTs Discord webhook and/or sends APNs push (see `docs/apns_setup.md`), logs to `notification_log` (idempotent on `event_id`)
4. **api** — HTTP API on `:8000`; signup/login (argon2id + JWT), player search, and follow management

In production all four run as separate Docker Compose services.

**Offline testing:** `fixtures/` holds captured snapshots (`live_feed/`, `schedule/`, `people_search/`, `person/`). The acceptance suite's mlb-stub serves these during test runs.

## Acceptance test suite

`acceptance/` holds the rewrite-safe contract suite (Phases 1–5, tagged `acceptance-suite-v1`). It tests only external surfaces — HTTP, Redis, Postgres, outbound webhooks — so the same suite runs unchanged against future rewrites.

Just run pytest directly — the session `stack` fixture cross-compiles the Linux Go binary on the host (using `docker/app.prebuilt.Dockerfile`), starts the Docker stack (including an idle `worker` container driven via `docker exec`), runs all tests, and tears down cleanly:

```bash
uv run pytest acceptance/ -v
```

To keep the stack warm across iterative runs (rebuilding `api`/`worker` after Go changes):

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o .build/atbatwatch ./cmd/atbatwatch
APP_BUILD_CONTEXT=.build APP_DOCKERFILE=../docker/app.prebuilt.Dockerfile docker compose -f docker-compose.acceptance.yml up -d --build --wait
uv run pytest acceptance/ -v
docker compose -f docker-compose.acceptance.yml down -v   # wipe state when done
```

See `docs/testing_strategy.md` for the wire contracts the suite pins and `docs/testing_strategy_handoff.md` for the full build plan.

## Docs

- `docs/howto.md` — local dev setup using `docker-compose.yml` (dev creds, no prod image)
- `docs/local_prod_dry_run.md` — full prod-like stack locally with `docker-compose.prod.yml`
- `docs/mlb_api.md` — MLB Stats API endpoints and offense-state payload shape
- `docs/scale_up_plan.md` — system design, data model, and scaling path to ~1M users
- `docs/agent_frontend_testing.md` — how to verify frontend changes against the local stack
- `.agents/skills/ci-benchmark/SKILL.md` — warm/cold CI benchmarking, phase-timing audits, and baselines

## CI Caching

- `.github/workflows/ci.yml` caches Go modules and `~/.cache/go-build` (including `-race` artifacts) keyed on `CACHE_EPOCH`, `go.mod`/`go.sum`, and the sorted list of `.go` file paths + imports. Normal code edits get an exact cache hit (`0s` upload); adding new Go packages/test files or imports rolls the cache forward automatically via `restore-keys` (one incremental save). Bump `CACHE_EPOCH` only when you need a full cache reset.
