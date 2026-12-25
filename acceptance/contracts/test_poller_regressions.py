"""Poller regression contract tests.

Drives the poller against mlb_stub sequences and outages, inspecting only
external wire surfaces (stub /admin/stats and Redis streams). No atbatwatch
imports.
"""

import json
import time

import httpx

from acceptance.conftest import MLB_STUB_BASE_URL

_GAME_PK = 823475
_SCHEDULE_PATH = "schedule/schedule_823475_live.json"
_LIVE_FEED_PATH = "live_feed/in_progress_game_823475.json"


def _live_feed_json(timestamp: str, batter_id: int, batter_name: str) -> str:
    return json.dumps(
        {
            "metaData": {"timeStamp": timestamp},
            "gameData": {"status": {"detailedState": "In Progress"}},
            "liveData": {
                "linescore": {
                    "currentInning": 6,
                    "isTopInning": False,
                    "outs": 0,
                    "offense": {
                        "batter": {"id": batter_id, "fullName": batter_name},
                        "onDeck": {"id": 664761, "fullName": "Alec Bohm"},
                    },
                }
            },
        }
    )


def _stub_stats() -> dict:
    return httpx.get(f"{MLB_STUB_BASE_URL}/admin/stats", timeout=5).json()


def test_diff_patch_advances_timecode_after_offense_change(
    stack, mlb_stub, redis_client, start_worker
):
    """After an offense diffPatch triggers a full live feed fetch (T2), subsequent
    diffPatch polls must send startTimecode=T2 (not stick at T1) and must not
    re-fetch the full live feed on every poll."""
    t1 = "20260420_010001"
    t2 = "20260420_010002"
    t3 = "20260420_010003"

    feed_t1 = _live_feed_json(t1, 669016, "Brandon Marsh")
    feed_t2 = _live_feed_json(t2, 664761, "Alec Bohm")
    patch_offense = json.dumps(
        [
            {
                "diff": [
                    {
                        "op": "replace",
                        "path": "/liveData/linescore/offense/batter/id",
                        "value": 664761,
                    }
                ]
            }
        ]
    )
    patch_noop_t3 = json.dumps(
        [
            {
                "diff": [
                    {
                        "op": "replace",
                        "path": "/metaData/timeStamp",
                        "value": t3,
                    }
                ]
            }
        ]
    )

    mlb_stub.configure(
        schedule_path=_SCHEDULE_PATH,
        game_pk=_GAME_PK,
        live_feed_json_sequence=[feed_t1, feed_t2],
        diff_patch_json_sequence=[patch_offense, patch_noop_t3],
    )

    with start_worker("run-poller", env={"POLL_INTERVAL_MS": "50"}):
        deadline = time.monotonic() + 5.0
        while time.monotonic() < deadline:
            stats = _stub_stats()
            if stats["diff_patch"] >= 3:
                break
            time.sleep(0.03)

    stats = _stub_stats()
    assert t2 in stats["diff_patch_timecodes"], (
        f"Expected {t2} in diff_patch_timecodes, got {stats['diff_patch_timecodes']}"
    )
    assert stats["live_feed"] == 2, (
        f"Expected exactly 2 live_feed fetches (initial T1 + offense T2), got {stats['live_feed']}"
    )


async def test_poller_recovers_after_mlb_503_outage(
    stack, mlb_stub, redis_client, start_worker
):
    """After transient MLB 503 schedule outages, the poller retries at the normal
    poll interval (does not sleep for hours) and emits transitions once recovered."""
    mlb_stub.configure(
        schedule_path=_SCHEDULE_PATH,
        schedule_fail_count=2,
        game_pk=_GAME_PK,
        live_feed_path=_LIVE_FEED_PATH,
    )

    with start_worker("run-poller", env={"POLL_INTERVAL_MS": "50"}):
        deadline = time.monotonic() + 5.0
        messages = []
        while time.monotonic() < deadline:
            messages = await redis_client.xrange("events:transitions", "-", "+")
            if len(messages) >= 2:
                break
            time.sleep(0.03)

    assert len(messages) == 2, (
        f"Expected 2 transitions after 503 recovery, got {len(messages)}"
    )


def test_live_game_does_not_fetch_tomorrow_schedule(
    stack, mlb_stub, redis_client, run_worker
):
    """When a game is already live today, the poller must not fetch tomorrow's schedule."""
    mlb_stub.configure(
        schedule_path=_SCHEDULE_PATH,
        game_pk=_GAME_PK,
        live_feed_path=_LIVE_FEED_PATH,
    )

    run_worker("poller", "poll-once")

    stats = _stub_stats()
    assert stats["schedule"] == 1, (
        f"Expected exactly 1 schedule call when a game is live, got {stats['schedule']}"
    )
