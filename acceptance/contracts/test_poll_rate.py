"""Schedule-aware adaptive polling rate contract tests (live `run-poller` wire sanity).

Verifies at the process/network boundary that the compiled `run-poller` daemon
actually honors `adaptiveSleep` in its main loop (sleeping for far-future games
and all-Final idle days, while continuing to poll at `POLL_INTERVAL_MS` for
past-scheduled `Delayed Start` and `Live` games). Detailed math and edge cases
are verified deterministically in `internal/poller/poller_test.go`.

No atbatwatch imports.
"""

import asyncio
import json
import time
from datetime import datetime, timedelta, timezone

import pytest

_GAME_PK = 823475
_SCHEDULE_LIVE_PATH = "schedule/schedule_823475_live.json"
_LIVE_FEED_PATH = "live_feed/in_progress_game_823475.json"


def _schedule_json(
    abstract_state: str, detailed_state: str, game_time: datetime
) -> str:
    return json.dumps(
        {
            "dates": [
                {
                    "games": [
                        {
                            "gamePk": _GAME_PK,
                            "gameDate": game_time.astimezone(timezone.utc).strftime(
                                "%Y-%m-%dT%H:%M:%SZ"
                            ),
                            "status": {
                                "abstractGameState": abstract_state,
                                "detailedState": detailed_state,
                            },
                            "teams": {
                                "home": {
                                    "team": {
                                        "id": 143,
                                        "name": "Philadelphia Phillies",
                                    }
                                },
                                "away": {"team": {"id": 144, "name": "Atlanta Braves"}},
                            },
                        }
                    ]
                }
            ]
        }
    )


async def _wait_until(predicate, *, timeout: float = 5.0, interval: float = 0.01):
    deadline = time.monotonic() + timeout
    while True:
        if predicate():
            return
        if time.monotonic() >= deadline:
            raise AssertionError(f"condition not met within {timeout}s")
        await asyncio.sleep(interval)


@pytest.mark.parametrize(
    (
        "scenario",
        "abstract_state",
        "detailed_state",
        "offset_minutes",
        "min_calls",
        "max_calls",
    ),
    [
        # Far-future game (+2h): checks today (and yesterday during 00:00-05:59 ET),
        # finds nextStart -> sleeps ~1h45m (1..2 schedule calls total).
        ("future_game", "Preview", "Scheduled", 120, 1, 2),
        # Idle day (all Final): checks today (+ yesterday overnight ET) + tomorrow,
        # finds no future game -> sleeps 2h (2..3 schedule calls total).
        ("all_final", "Final", "Final", -60, 2, 3),
    ],
)
async def test_run_poller_enters_adaptive_sleep(
    mlb_stub,
    redis_client,
    start_worker,
    scenario,
    abstract_state,
    detailed_state,
    offset_minutes,
    min_calls,
    max_calls,
):
    """When no games are live or imminent (far-future game or idle all-Final day),
    `run-poller` enters long adaptive sleep instead of polling at `POLL_INTERVAL_MS`."""
    game_time = datetime.now(timezone.utc) + timedelta(minutes=offset_minutes)
    mlb_stub.configure(
        schedule_json=_schedule_json(abstract_state, detailed_state, game_time)
    )

    with start_worker("run-poller", env={"POLL_INTERVAL_MS": "10"}):
        await _wait_until(lambda: mlb_stub.stats()["schedule"] >= min_calls)
        # Wait ~15 poll intervals: an adaptive-sleeping poller stays idle,
        # whereas a poller ignoring adaptiveSleep would fire 15+ iterations.
        await asyncio.sleep(0.15)
        stats = mlb_stub.stats()

    assert min_calls <= stats["schedule"] <= max_calls, (
        f"[{scenario}] expected run-poller to enter adaptive sleep "
        f"({min_calls}..{max_calls} schedule calls), got {stats['schedule']}"
    )


async def test_run_poller_polls_normally_for_delayed_start_and_live_games(
    mlb_stub, redis_client, start_worker
):
    """`run-poller` keeps polling at `POLL_INTERVAL_MS` for a past-scheduled
    Delayed Start game and transitions seamlessly to live polling."""
    delayed_start = datetime.now(timezone.utc) - timedelta(minutes=10)
    mlb_stub.configure(
        schedule_json=_schedule_json("Preview", "Delayed Start", delayed_start)
    )

    noop_patch = json.dumps(
        [
            {
                "diff": [
                    {
                        "op": "replace",
                        "path": "/metaData/timeStamp",
                        "value": "20260420_013050",
                    }
                ]
            }
        ]
    )

    with start_worker("run-poller", env={"POLL_INTERVAL_MS": "10"}):
        # Phase A: past-scheduled Delayed Start stays on normalInterval (multiple iterations).
        await _wait_until(lambda: mlb_stub.stats()["schedule"] >= 5)

        # Phase B: game goes Live; same daemon immediately fetches live feed and diffPatch ticks.
        mlb_stub.configure(
            schedule_path=_SCHEDULE_LIVE_PATH,
            game_pk=_GAME_PK,
            live_feed_path=_LIVE_FEED_PATH,
            diff_patch_json_sequence=[noop_patch],
        )
        await _wait_until(
            lambda: (
                mlb_stub.stats()["live_feed"] >= 1
                and mlb_stub.stats()["diff_patch"] >= 2
            )
        )

    stats = mlb_stub.stats()
    assert stats["live_feed"] == 1
    assert stats["diff_patch"] >= 2

    transitions = await redis_client.xrange("events:transitions", "-", "+")
    assert len(transitions) == 2
    assert {fields["state"] for _, fields in transitions} == {"at_bat", "on_deck"}
