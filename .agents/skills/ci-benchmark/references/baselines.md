# CI Benchmark Baselines

Append-only log of verified CI/CD timings. Entries reflect whatever jobs and
phases existed at that commit; add a new section whenever optimizations or
workflow changes meaningfully shift the baseline.

## 2026-12-26 — Pre-optimization baseline (`fa840b6`)

- **Run**: `51925972139` (`main`, push, deploy=true)
- **Wall-clock**: `3m07s` (`187s`)
- **Structure**: 3 jobs (`Lint acceptance` 7s ‖ `Acceptance tests` 1m12s → 7s gap → `Build & Deploy` 1m41s)
- **Notable bottlenecks**:
  - Poisoned `setup-go` cache (missing `-race` artifacts → ~65s compile every run)
  - Duplicate checkout/setup/binary compile across jobs
  - Uncached Docker builds (`apk add` + `pip install` ×3) totaling ~21.5s
  - `pytest`: `21.9s`; GHCR push: `4s`; Hetzner deploy: `12s` (double Alembic run)

## 2026-12-26 — Post-optimization (`01305c0` / `10d1ebe`, `go-race-v1`)

- **Cold** (`52033406938`, `01305c0`, `main`, no deploy, built helper images): wall `3m45s`, job `3m37s`, saved Go cache `220.6 MiB` (`pytest` `55.2s` contended with cold `-race` compile)
- **Warm** (`52033880616`, `10d1ebe`, `main`, full deploy, `eastus2`): wall `1m05s`, job `59s`, `pytest` `17.6s`, GHCR push `4s`, Hetzner deploy `7s`

## 2026-12-26 — `actions/cache@v5` + cold-aware Phase 2 (`fbaf04c` / `438704a`, `go-race-v2`)

- **Main runs**:
  - Cold (`52036311342`, `fbaf04c`, no deploy): wall `2m35s`, job `2m28s`, saved Go cache `162.8 MiB`, `pytest` `20.1s`, cold `go test -race` `57.7s`
  - Warm (`52036626148`, `438704a`, full deploy, `westus2`): wall `1m25s`, job `1m18s`, `pytest` `22.0s`, GHCR push `5s`, Hetzner deploy `7s`
- **Multi-trial branch benchmark** (`ci-bench-tmp`, no deploy):
  - **Warm (`N=3`)**: `52037879488` (`centralus`, job `58s`, wall `1m05s`), `52037999050` (`southcentralus`, job `65s`, wall `1m11s`), `52038125845` (`westcentralus`, job `65s`, wall `1m13s`)
    - Median: **`65s` job** (`~76s` est. w/ `~11s` deploy), min `58s`, max `65s`
    - Combined warm `N=5` incl. both `main` deploy runs: min `59s`, **median `76s`**, max `78s` (~2.4× faster than `3m07s`)
  - **Cold (`N=2`)**: `52038264711` (`us-east-1`, job `2m10s`, wall `2m32s`, queue `21s`), `52038558441` (`us-east-1`, job `2m08s`, wall `2m30s`, queue `21s`)
    - Median: **`2m09s` job** (min `2m08s`, max `2m10s`, saved Go cache `162.7 MiB`)
    - Combined cold `N=3` incl. `52036311342`: min `2m08s`, **median `2m10s`**, max `2m28s`
- **Note**: `us-east-1` runners showed ~2.5× faster `api` build (`3.2–3.4s` vs `7.3–9.4s`) and faster `pytest` (`16.8–17.5s` vs `19.4–22.3s`) than central/south/west Azure regions, with longer queue wait (`21s` vs `6–7s`).

## 2026-12-26 — Tier 1 + 2A + `mirror.gcr.io` (`043f4c4` / `320e90f`, `go-race-v2`)

- **Key changes**:
  - Persistent in-container `_WorkerShell` in `acceptance/conftest.py` (eliminates ~120+ `docker exec` calls)
  - `docker-compose.acceptance.ci.yml` bind-mounting `.build/atbatwatch` onto `${BASE_IMAGE}:latest` (eliminates `build/api_image`)
  - Decoupled `worker` startup (`depends_on: migrate`) and tightened `test_poll_rate.py` window (`0.25s` / `25ms`)
  - Moved `Detect changes` first (dropped `crane` cache & manifest probes), added Tier 2A path gating (`run_backend` / `run_shellcheck`)
  - Overlapped `postgres`/`redis` pull+start (`build/db_prep`) with `go build`, moved `go vet` into Phase 2, overlapped `:sha-<short>` push on warm deploys
  - Switched CI `postgres:16-alpine` / `redis:7-alpine` pulls to `mirror.gcr.io/library/*` (with Docker Hub fallback; local dev defaults unchanged)
- **Branch trials (`perf/ci-tier1-2a`, `043f4c4`, no deploy, Docker Hub pulls)**:
  - **Warm (`N=3`)**: `52076131182` (`southcentralus`, job `46s`, wall `55s`, `pytest` `15.09s`), `52076233636` (`centralus`, job `44s`, wall `50s`, `pytest` `11.20s`), `52076325832` (`westus`, job `49s`, wall `57s`, `pytest` `14.75s`)
    - Median: **`46s` job** / **`55s` wall** (min `44s`, max `49s`; **−19s / −29%** vs prior `65s` warm job median)
    - Phase medians: `overhead/detect_changes` `0.5s`, `build/go` `5.0s`, `build/db_prep` `10.2s`, `build/docker_prep` `6.9s`, `test/compose_up` `4.1s`, `test/acceptance` `16.4s`, `test/go_race` `4.6s`, `build/go_vet` `0.2s`
  - **Docs-only (`CLAUDE.md`)**: `52076888965` (`eastus2`, job **`3s`**, wall **`12s`**, queue `8s`, `detect_changes` `0.4s`, `run_backend=false`)
  - **Cold (`N=3`)**: `52076437478` (`eastus`, job `2m42s`, wall `2m49s`), `52076922852` (`centralus`, job `1m57s`, wall `2m03s`, `pytest` `11.13s`), `52077142759` (`eastus2`, job `2m12s`, wall `2m18s`, `pytest` `12.51s`)
    - Median: **`2m12s` job** (min `1m57s`, max `2m42s`)
- **Live `main` run (`320e90f`, `mirror.gcr.io`, `ssh=false`)**:
  - `52078962332` (`westus2`, warm `2h/0m`): job `56s`, wall `64s`, queue `7s`, `detect_changes` `0.9s`, `build/go` `3.8s`, `build/db_prep` `20.4s`, `build/docker_prep` `12.6s`, `test/compose_up` `3.7s`, `test/acceptance` `13.6s` (`pytest` `12.18s`), `test/go_race` `3.8s`, `build/go_vet` `0.2s`
  - Both `mirror.gcr.io` images pulled without fallback; `westus2` showed slower container layer pull/extract across both `db_prep` and `docker_prep` (`12.6s` vs `6.9s` typical).
