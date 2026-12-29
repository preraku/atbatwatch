# Current CI Baseline

Single snapshot of current `main` CI/CD timings for regression detection and
runner-region comparison. Overwrite this file when `main` meaningfully shifts;
use `git log -p .agents/skills/ci-benchmark/references/baselines.md` for past
snapshots.

- **Date**: 2026-12-28
- **Commit**: `d5e7451` (multi-trial branch runs from `d5e7451`, `CACHE_EPOCH: v3`, `mirror.gcr.io` pulls)
- **Test scope**: `109 passed` in `pytest` (`acceptance/`), 5 Go test packages (`api`, `apns`, `delivery`, `fanout`, `poller`) under `-race`, `go vet`, `ruff`, `shellcheck`

## Summary (no-deploy runs)

| Profile | N | Min | Median | Max | Regions |
|---|---:|---:|---:|---:|---|
| **Warm job** (`d5e7451`) | 3 | `41s` | `44s` | `50s` | `westus3`, `southcentralus`, `westcentralus` |
| **Warm wall** (`d5e7451`) | 3 | `48s` | `52s` | `58s` | `westus3`, `southcentralus`, `westcentralus` |
| **Cold job** (`d5e7451`, `cold 1h/1m`) | 1 | `2m17s` | `2m17s` | `2m17s` | `westus3` |
| **Docs-only** (`backend=false`, `shellcheck=false`) | 3 | `3s` job / `11s` wall | `4s` job / `11s` wall | `6s` job / `12s` wall | `eastus2`, `centralus` |

## Per-Phase Breakdown (Warm `N=3`, `d5e7451`)

| Phase | Min | Median | Max |
|---|---:|---:|---:|
| `overhead/detect_changes` | `0.5s` | `0.5s` | `0.5s` |
| `lint/uv_sync` | `0.4s` | `0.7s` | `0.8s` |
| `lint/ruff` | `0.0s` | `0.1s` | `0.1s` |
| `lint/shellcheck` | `0.1s` | `0.4s` | `0.6s` |
| `build/go` | `1.1s` | `4.3s` | `5.5s` |
| `build/db_prep` (overlapped) | `15.8s` | `16.5s` | `19.3s` |
| `build/docker_prep` (overlapped) | `8.2s` | `8.6s` | `12.0s` |
| `test/compose_up` | `3.5s` | `3.7s` | `3.8s` |
| `test/acceptance` | `8.7s` | `8.9s` | `10.9s` |
| `test/go_race` (overlapped) | `3.9s` | `4.7s` | `5.0s` |
| `build/go_vet` (overlapped) | `0.2s` | `0.6s` | `0.6s` |

## Reference Runs

- Warm trials (`d5e7451`, `go-race-v3`): `52451125378` (`westus3`, job `44s`, wall `52s`, `pytest` `7.57s`), `52451254912` (`southcentralus`, job `41s`, wall `48s`, `pytest` `7.81s`), `52451367880` (`westcentralus`, job `50s`, wall `58s`, `pytest` `9.45s`)
- Cold `main` run (`d5e7451`, `go-race-v3` seed, `ssh=false`): `52450778182` (`westus3`, job `2m17s`, wall `2m25s`, `build/go` `37.9s`, `test/acceptance` `10.2s` / `pytest` `8.52s`, `test/go_race` `62.2s`, `build/go_vet` `6.4s`)
- Docs-only runs: `52076888965` (`ed8ed9b`, `eastus2`, job `3s`, wall `12s`), `52080482068` (`b63c9e3`, `centralus`, job `4s`, wall `11s`), `52449596738` (`fcf6ad7`, job `6s`)
- Latest `main` deploy run (`9838425`, `deploy=true`, prior `go-race-v2`): `52415727245` (`centralus`, job `60s`, wall `67s`, `deploy/ghcr_sha_overlap` `6.6s`, `deploy/ghcr_push` `0.7s`, `deploy/hetzner` `6.7s`)

## Runner & Deploy Variance Notes

- Queue wait: `6–7s` on Azure regions (`westus3`, `southcentralus`, `westcentralus`); AWS `us-east-1` runners have shown `~21s` queue wait.
- Container layer pull/extract variance: `build/db_prep` (`15.8–19.3s`) and `build/docker_prep` (`8.2–12.0s`) are now the largest single phase in warm CI runs and fluctuate meaningfully by runner region.
- Production deploy steps on `main` (when `APP_CHANGED=true`): `deploy/ghcr_push` is `~0.7s` tag-only when `:sha-<short>` overlaps during warm Phase 2 (`~6.6s`), and `deploy/hetzner` is `~6.7s`.
