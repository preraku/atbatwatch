# Current CI Baseline

Single snapshot of current `main` CI/CD timings for regression detection and
runner-region comparison. Overwrite this file when `main` meaningfully shifts;
use `git log -p .agents/skills/ci-benchmark/references/baselines.md` for past
snapshots.

- **Date**: 2026-12-28
- **Commit**: `9838425` (multi-trial branch runs from `9838425`, `CACHE_EPOCH: v2`, `mirror.gcr.io` pulls)
- **Test scope**: `109 passed` in `pytest` (`acceptance/`), 5 Go test packages (`api`, `apns`, `delivery`, `fanout`, `poller`) under `-race`, `go vet`, `ruff`, `shellcheck`

## Summary (no-deploy runs)

| Profile | N | Min | Median | Max | Regions |
|---|---:|---:|---:|---:|---|
| **Warm job** (`9838425`) | 3 | `41s` | `43s` | `56s` | `centralus`, `westus3`, `centralus` |
| **Warm wall** (`9838425`) | 3 | `48s` | `49s` | `64s` | `centralus`, `westus3`, `centralus` |
| **Cold Go cache job** (`9838425`, `partial 1h/1m`) | 1 | `1m58s` | `1m58s` | `1m58s` | `westus3` |
| **Docs-only** (`backend=false`, `shellcheck=false`) | 2 | `3s` job / `11s` wall | `3.5s` job / `11.5s` wall | `4s` job / `12s` wall | `eastus2`, `centralus` |

## Per-Phase Breakdown (Warm `N=3`, `9838425`)

| Phase | Min | Median | Max |
|---|---:|---:|---:|
| `overhead/detect_changes` | `0.4s` | `0.4s` | `0.5s` |
| `lint/uv_sync` | `0.3s` | `4.4s` | `5.1s` |
| `lint/ruff` | `0.1s` | `0.2s` | `0.3s` |
| `lint/shellcheck` | `0.1s` | `0.1s` | `0.5s` |
| `build/go` | `1.0s` | `5.4s` | `5.6s` |
| `build/db_prep` (overlapped) | `14.0s` | `14.6s` | `23.0s` |
| `build/docker_prep` (overlapped) | `7.1s` | `7.5s` | `8.5s` |
| `test/compose_up` | `3.0s` | `3.7s` | `4.2s` |
| `test/acceptance` | `10.9s` | `11.2s` | `13.3s` |
| `test/go_race` (overlapped) | `10.3s` | `10.4s` | `12.4s` |
| `build/go_vet` (overlapped) | `1.8s` | `2.0s` | `2.5s` |

## Reference Runs

- Warm trials (`9838425`): `52420984173` (`centralus`, job `43s`, wall `49s`, `pytest` `9.66s`), `52421106451` (`westus3`, job `56s`, wall `64s`, `pytest` `11.23s`), `52421258798` (`centralus`, job `41s`, wall `48s`, `pytest` `9.63s`)
- Cold Go cache trial (`9838425`, `partial 1h/1m`): `52421368627` (`westus3`, job `1m58s`, wall `2m04s`, `build/go` `32.0s`, `test/acceptance` `8.7s` / `pytest` `7.51s`, `test/go_race` `52.8s`, `build/go_vet` `5.0s`)
- Docs-only runs: `52076888965` (`ed8ed9b`, `eastus2`, job `3s`, wall `12s`), `52080482068` (`b63c9e3`, `centralus`, job `4s`, wall `11s`)
- Latest `main` deploy run (`9838425`, `deploy=true`): `52415727245` (`centralus`, job `60s`, wall `67s`, queue `7s`, `build/go` `2.3s`, `build/db_prep` `18.9s`, `build/docker_prep` `10.1s`, `test/compose_up` `4.9s`, `test/acceptance` `14.5s` / `pytest` `12.18s`, `test/go_race` `13.2s`, `build/go_vet` `2.3s`, `deploy/ghcr_sha_overlap` `6.6s`, `deploy/ghcr_push` `0.7s`, `deploy/hetzner` `6.7s`)

## Runner & Deploy Variance Notes

- Queue wait: `6–7s` on Azure regions (`centralus`, `westus3`); AWS `us-east-1` runners have shown `~21s` queue wait.
- Container layer pull/extract variance: `build/db_prep` fluctuates significantly by region (e.g., `westus3` `23.0s` vs `centralus` `14.0–14.6s`).
- Go `-race` cache staleness under `CACHE_EPOCH: v2`: because the `go-race-v2` cache key hashes only `go.mod`/`go.sum`, newly added packages (`internal/apns` tests and `internal/testredis`) recompile on each warm run (`test/go_race` `10.3–12.4s`, `build/go_vet` `1.8–2.5s`) and contend with overlapped `pytest` (`9.6–11.2s` overlapped vs `7.51s` uncontended on `52421368627`). Bumping `CACHE_EPOCH` will refresh the cached `-race` build artifacts.
- Production deploy steps on `main` (when `APP_CHANGED=true`): `deploy/ghcr_push` is `~0.7s` tag-only when `:sha-<short>` overlaps during warm Phase 2 (`~6.6s`), and `deploy/hetzner` is `~6.7s`.
