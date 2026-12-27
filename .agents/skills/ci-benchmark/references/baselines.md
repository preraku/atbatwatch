# Current CI Baseline

Single snapshot of current `main` CI/CD timings for regression detection and
runner-region comparison. Overwrite this file when `main` meaningfully shifts;
use `git log -p .agents/skills/ci-benchmark/references/baselines.md` for past
snapshots.

- **Date**: 2026-12-26
- **Commit**: `320e90f` (multi-trial branch runs from `043f4c4`, `CACHE_EPOCH: v2`)
- **Test scope**: `116 passed` in `pytest` (`acceptance/`), 4 Go test packages under `-race`, `go vet`, `ruff`, `shellcheck`

## Summary (no-deploy runs)

| Profile | N | Min | Median | Max | Regions |
|---|---:|---:|---:|---:|---|
| **Warm job** (`043f4c4`, Docker Hub pulls) | 3 | `44s` | `46s` | `49s` | `southcentralus`, `centralus`, `westus` |
| **Warm wall** (`043f4c4`, Docker Hub pulls) | 3 | `50s` | `55s` | `57s` | `southcentralus`, `centralus`, `westus` |
| **Cold job** (`043f4c4`, Docker Hub pulls) | 3 | `1m57s` | `2m12s` | `2m42s` | `eastus`, `centralus`, `eastus2` |
| **Docs-only** (`backend=false`, `shellcheck=false`) | 2 | `3s` job / `11s` wall | `3.5s` job / `11.5s` wall | `4s` job / `12s` wall | `eastus2`, `centralus` |

## Per-Phase Breakdown (Warm `N=3`, `043f4c4`)

| Phase | Min | Median | Max |
|---|---:|---:|---:|
| `overhead/detect_changes` | `0.5s` | `0.5s` | `0.6s` |
| `lint/uv_sync` | `0.6s` | `0.6s` | `0.7s` |
| `lint/ruff` | `0.0s` | `0.1s` | `0.1s` |
| `lint/shellcheck` | `0.5s` | `0.6s` | `1.1s` |
| `build/go` | `4.3s` | `5.0s` | `5.4s` |
| `build/db_prep` (overlapped) | `9.5s` | `10.2s` | `15.2s` |
| `build/docker_prep` (overlapped) | `5.5s` | `6.9s` | `6.9s` |
| `test/compose_up` | `3.8s` | `4.1s` | `5.0s` |
| `test/acceptance` | `12.6s` | `16.4s` | `16.7s` |
| `test/go_race` (overlapped) | `3.8s` | `4.6s` | `4.8s` |
| `build/go_vet` (overlapped) | `0.2s` | `0.2s` | `0.7s` |

## Reference Runs

- Warm trials (`043f4c4`): `52076131182` (`southcentralus`, job `46s`, wall `55s`, `pytest` `15.09s`), `52076233636` (`centralus`, job `44s`, wall `50s`, `pytest` `11.20s`), `52076325832` (`westus`, job `49s`, wall `57s`, `pytest` `14.75s`)
- Cold trials (`043f4c4`): `52076437478` (`eastus`, job `2m42s`, wall `2m49s`), `52076922852` (`centralus`, job `1m57s`, wall `2m03s`), `52077142759` (`eastus2`, job `2m12s`, wall `2m18s`)
- Docs-only runs: `52076888965` (`ed8ed9b`, `eastus2`, job `3s`, wall `12s`), `52080482068` (`b63c9e3`, `centralus`, job `4s`, wall `11s`)
- Latest `main` backend run (`320e90f`, `mirror.gcr.io`, `ssh=false`): `52078962332` (`westus2`, job `56s`, wall `64s`, queue `7s`, `build/go` `3.8s`, `build/db_prep` `20.4s`, `build/docker_prep` `12.6s`, `test/compose_up` `3.7s`, `test/acceptance` `13.6s` / `pytest` `12.18s`, `test/go_race` `3.8s`, `build/go_vet` `0.2s`)

## Runner & Deploy Variance Notes

- Queue wait: `5–8s` on Azure regions; AWS `us-east-1` runners have shown `~21s` queue wait.
- Container layer pull/extract variance: `build/db_prep` and `build/docker_prep` fluctuate significantly by region (e.g., `westus2` run `52078962332` took `20.4s` / `12.6s` vs `9.5–15.2s` / `5.5–6.9s` in `centralus`/`southcentralus`/`westus`).
- Production deploy steps on `main` (when `APP_CHANGED=true`): `deploy/ghcr_push` typically `~4–5s` unoverlapped (or tag-only when `:sha-<short>` overlapped during warm Phase 2) and `deploy/hetzner` typically `~7s`.
