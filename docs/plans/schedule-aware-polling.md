# Schedule-Aware Polling

## Problem

The poller calls the MLB schedule API every 10 seconds unconditionally — at 3am, between games, and during the off-season. When no games are live, each iteration logs "no live games" and immediately returns, having wasted one API call and one sleep cycle. At the default interval this is ~8,600 schedule API calls per day with zero benefit outside of game hours.

## Approach

Reuse the schedule data already fetched by `getLiveGames` to determine the next game start time, and sleep adaptively in `runPoller` based on how far away that start is.

Behavior during live games is unchanged. Only `getLiveGames`, `getSchedule`, `GameInfo`, `pollIteration` (signature widens), and the sleep logic in `runPoller` are touched. `processGame` and all downstream logic are untouched.

## Data model change

Add `GameTime time.Time` to `GameInfo`. The MLB schedule endpoint already returns a `gameDate` field (ISO-8601 UTC timestamp) for each game — parse it alongside the existing fields in `getSchedule`.

## `getLiveGames` change

Change signature to return `(live []GameInfo, nextStart *time.Time, err error)`.

- Fetch today's ET schedule (existing behavior).
- Collect live games as before.
- Scan games for the soonest `GameTime` that is in the future (`game.GameTime.After(now)`), **filtering out terminal statuses** (`Cancelled`, `Postponed`, `Suspended`, `Final`, `Game Over`, `Completed`, `Completed Early`). Keep pre-live statuses (`Warmup`, `Pre-Game`, `Scheduled`, `Delayed Start`) since those will become Live. Filtering avoids wasted wakeups where a cancelled game's `gameDate` would otherwise be the soonest future time.
- If today's schedule has no future eligible game times, fetch tomorrow's ET schedule and repeat the scan.
- Return the nearest future start across today + tomorrow. If neither day has any future eligible games, return `nil`.

Fetching today + tomorrow in ET correctly covers:
- Late West Coast games that cross midnight PT but are still "today" in ET.
- Games scheduled for tomorrow that we need to wake up for.
- Off-season: both fetches return empty; `nextStart` is `nil`.

The existing yesterday-before-6am fallback for live games is kept unchanged.

## Plumbing `nextStart` from `pollIteration` to `runPoller`

`runPoller` consumes `pollIteration`, not `getLiveGames` directly, so the new return value must propagate one level up. Change `pollIteration` signature to:

```go
func pollIteration(ctx, baseURL, rdb, timecodes) (nextStart *time.Time, err error)
```

`runPoller` reads `nextStart` from each `pollIteration` call and uses it for the sleep computation below. External behavior of `pollIteration` (which streams it writes, which games it processes) is unchanged — only the signature widens.

`pollOnce` updates its call site to discard `nextStart` (it runs one iteration and exits, no sleep). It still benefits from the filtered schedule scan because that lives inside `getLiveGames`; no special-casing needed.

## Sleep logic in `runPoller`

After each call to `pollIteration`, compute sleep duration:

| Situation | Sleep |
|---|---|
| Live games were found | normal interval (`POLL_INTERVAL_SECONDS`, default 10s) |
| No live games; next start within 30 min | normal interval (10s) — stay at full rate so the Live transition is caught within one cycle |
| No live games; next start more than 30 min away | `nextStart - 15min - now`, capped at 2 hours, **floored at `POLL_INTERVAL_SECONDS`** |
| No live games; no future games today or tomorrow (`nextStart == nil`) | 2 hours |

The 2-hour cap prevents excessive sleeping if the schedule API returns bad data or an unexpected timezone edge case. The floor at the normal interval prevents busy-spinning if `nextStart - 15min - now` evaluates to zero or negative — for example, when we wake at or after first pitch, or when local clock and schedule clock drift slightly. After any long sleep the loop restarts and refetches the schedule fresh.

**Warmup window note.** At `nextStart - 15min`, the game's status is typically `Warmup` or `Pre-Game`, not `Live`. So `getLiveGames` still returns an empty live list at that wakeup. The 30-minute rule then takes over and sleeps at the normal 10s interval — that 10s loop is the actual catch window for the Pre-Game → Live transition, not the 15-minute lead time itself.

## What is not changing

- `pollIteration` behavior — same streams, same games processed, same diffPatch logic. Only its signature widens to return `nextStart`.
- `getSchedule` function signature — it gains one parsed field (`gameDate` → `GameTime`) but is otherwise identical.
- The diffPatch / full-feed fetch logic.
- All existing env vars (`POLL_INTERVAL_SECONDS`, `MLB_API_BASE_URL`).

## Tests

The whole point of this change is an observable wire behavior — schedule API call rate — so it should be pinned in the rewrite-safe `acceptance/` suite, not just verified by manual inspection.

**Stub affordance** (`acceptance/stubs/mlb_stub.py`):
- Add per-endpoint request counters.
- New `GET /admin/stats` returning `{"schedule": N, "live_feed": N, "diff_patch": N}`.
- Reset counters in `POST /admin/reset`.

**New contract test** (`acceptance/contracts/test_poll_rate.py`):
- **Idle day**: configure a schedule with no live games and no near-future games. Run poller ~20s. Assert `schedule_calls <= 2`. (Pre-change baseline: ~2 per second.)
- **Live day**: configure a schedule with a Live game. Run poller ~20s. Assert `schedule_calls` scales with `POLL_INTERVAL_SECONDS` (regression guard against over-aggressive sleeping when games are live).
- **Future game >30min out**: configure a schedule whose only future game has `gameDate` ~45 min out. Run ~20s. Assert no schedule re-poll within that window (pins the adaptive long-sleep path).

None of these tests reference `nextStart`, `getLiveGames`, or any Go symbol — they only touch the wire (`/admin/stats`), so a future rewrite in any language must pass them identically.

**Optional Go unit test** (not part of the contract suite, not rewrite-portable): a table-driven test for the pure sleep-duration function given `(nextStart, now, hasLive, interval)` inputs. Useful for fast feedback during development; not load-bearing for parity.

## Files to change

- `cmd/poller/main.go`:
  - `GameInfo` struct: add `GameTime time.Time`
  - `getSchedule`: parse `gameDate` into `GameTime`
  - `getLiveGames`: add status filter for `nextStart` scan; add tomorrow-fetch fallback; return `nextStart *time.Time`
  - `pollIteration`: widen signature to return `nextStart`
  - `runPoller`: replace fixed `time.Sleep` with adaptive sleep based on `nextStart` (with floor at `POLL_INTERVAL_SECONDS` and cap at 2h)
  - `pollOnce`: discard `nextStart` at the call site
- `acceptance/stubs/mlb_stub.py`: request counters + `/admin/stats` + reset
- `acceptance/contracts/test_poll_rate.py` (new): idle-day, live-day, and long-sleep assertions
