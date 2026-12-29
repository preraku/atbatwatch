"""Poller regression & wire-contract tests (`run-poller` + real Redis/Postgres).

Verifies cross-boundary poller behavior through the compiled `atbatwatch` binary:
  - Transient MLB 503 schedule outage recovery without entering 2h idle sleep
  - Live games skipping tomorrow's schedule and reusing cached schedules (`SCHEDULE_CACHE_MS`)
  - Warmup -> In Progress leadoff & on-deck emission, baserunner no-op handling,
    pure in-memory `diffPatch` plate appearance updates, and offense fallback
    timecode advancement flowing end-to-end into Discord webhook alerts.

Pure state-machine details are also unit-tested in `internal/poller/poller_test.go`.
No atbatwatch imports.
"""

import asyncio
import json
import time
import uuid

_GAME_PK = 823475
_SCHEDULE_LIVE_PATH = "schedule/schedule_823475_live.json"
_LIVE_FEED_PATH = "live_feed/in_progress_game_823475.json"

_MARSH_ID = 669016
_MARSH_NAME = "Brandon Marsh"
_BOHM_ID = 664761
_BOHM_NAME = "Alec Bohm"
_HARPER_ID = 547180
_HARPER_NAME = "Bryce Harper"
_SCHWARBER_ID = 656941
_SCHWARBER_NAME = "Kyle Schwarber"


def _make_live_feed(
    timestamp: str,
    detailed_state: str,
    outs: int,
    batter: tuple[int, str],
    on_deck: tuple[int, str],
) -> str:
    return json.dumps(
        {
            "metaData": {"timeStamp": timestamp},
            "gameData": {"status": {"detailedState": detailed_state}},
            "liveData": {
                "linescore": {
                    "currentInning": 6,
                    "isTopInning": False,
                    "outs": outs,
                    "offense": {
                        "batter": {"id": batter[0], "fullName": batter[1]},
                        "onDeck": {"id": on_deck[0], "fullName": on_deck[1]},
                    },
                }
            },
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


async def _create_discord_follower(http, player_id: int, player_name: str) -> str:
    from acceptance.conftest import _WEBHOOK_CAPTURE_INTERNAL

    webhook_id = f"ok-{uuid.uuid4()}"
    resp = await http.post(
        "/auth/signup",
        json={
            "email": f"poller-reg-{uuid.uuid4()}@example.com",
            "password": "testpass123",
            "discord_webhook": f"{_WEBHOOK_CAPTURE_INTERNAL}/hooks/{webhook_id}",
        },
    )
    assert resp.status_code == 201, resp.text
    auth = {"Authorization": f"Bearer {resp.json()['token']}"}
    follow = await http.post(
        "/me/follows",
        json={"player_id": player_id, "full_name": player_name},
        headers=auth,
    )
    assert follow.status_code == 201, follow.text
    return webhook_id


async def test_run_poller_recovers_from_503_and_caches_live_schedule(
    mlb_stub, redis_client, start_worker
):
    """Covers REQ-POLL-2, REQ-POLL-3, and REQ-POLL-6 in one live `run-poller` pass:
    - 2 transient HTTP 503 schedule outages retry at normal interval (never 2h sleep)
    - Live game skips tomorrow's schedule (only 1 date ever queried)
    - `SCHEDULE_CACHE_MS` reuses the cached live schedule across >=4 diffPatch ticks
    - Both `at_bat` and `on_deck` transitions are emitted on recovery.
    """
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
    mlb_stub.configure(
        schedule_path=_SCHEDULE_LIVE_PATH,
        schedule_fail_count=2,
        game_pk=_GAME_PK,
        live_feed_path=_LIVE_FEED_PATH,
        diff_patch_json_sequence=[noop_patch],
    )

    with start_worker(
        "run-poller",
        env={"POLL_INTERVAL_MS": "15", "SCHEDULE_CACHE_MS": "60000"},
    ):
        await _wait_until(lambda: mlb_stub.stats()["diff_patch"] >= 4)

    stats = mlb_stub.stats()
    # 2 failed 503 attempts + 1 successful cached schedule (no tomorrow fetch, no redundant polls).
    assert stats["schedule"] == 3, f"expected 3 schedule calls, got {stats}"
    assert len(set(stats["schedule_dates"])) == 1, (
        f"live game must only query today's date, got {stats['schedule_dates']}"
    )
    assert stats["live_feed"] == 1
    assert stats["diff_patch"] >= 4

    transitions = await redis_client.xrange("events:transitions", "-", "+")
    assert len(transitions) == 2
    assert {fields["state"] for _, fields in transitions} == {"at_bat", "on_deck"}


async def test_run_poller_diff_patch_lifecycle_end_to_end(
    mlb_stub, redis_client, webhook_capture, db, http, run_worker, start_worker
):
    """Covers REQ-POLL-1, REQ-POLL-4, REQ-POLL-5, and REQ-POLL-7 end-to-end:
    1. Initial `Warmup` feed (T0) emits 0 transitions; `diffPatch` flipping status
       to `In Progress` (T1) emits leadoff batter (`AT BAT: Brandon Marsh`) and
       on-deck (`ON DECK: Alec Bohm`) without refetching `/feed/live`.
    2. Baserunner op under `/liveData/linescore/offense/first` (T2) triggers no
       `/feed/live` refetch and no extra transitions.
    3. Complete scalar `diffPatch` (T3, outs=1, Bohm/Harper) advances plate
       appearance purely in memory (`live_feed` stays 1) and formats `"1 out"`.
    4. Incomplete offense `diffPatch` (batter ID only, no fullName/timeStamp)
       falls back to `/feed/live` (T5, Harper/Schwarber), advancing timecode to
       T5 so subsequent non-offense patches pass `startTimecode=T5` without
       re-fetching `/feed/live` (`live_feed` total == 2).
    """
    wh_marsh = await _create_discord_follower(http, _MARSH_ID, _MARSH_NAME)
    wh_bohm = await _create_discord_follower(http, _BOHM_ID, _BOHM_NAME)
    wh_harper = await _create_discord_follower(http, _HARPER_ID, _HARPER_NAME)

    live_feed_seq = [
        _make_live_feed(
            "T0",
            "Warmup",
            0,
            (_MARSH_ID, _MARSH_NAME),
            (_BOHM_ID, _BOHM_NAME),
        ),
        _make_live_feed(
            "T5",
            "In Progress",
            2,
            (_HARPER_ID, _HARPER_NAME),
            (_SCHWARBER_ID, _SCHWARBER_NAME),
        ),
    ]
    diff_patch_seq = [
        # [0] Warmup -> In Progress (no offense ops) [REQ-POLL-4]
        json.dumps(
            [
                {
                    "diff": [
                        {
                            "op": "replace",
                            "path": "/gameData/status/detailedState",
                            "value": "In Progress",
                        },
                        {"op": "replace", "path": "/metaData/timeStamp", "value": "T1"},
                    ]
                }
            ]
        ),
        # [1] Baserunner add under offense/first (must not refetch or emit) [REQ-POLL-7]
        json.dumps(
            [
                {
                    "diff": [
                        {
                            "op": "add",
                            "path": "/liveData/linescore/offense/first",
                            "value": {
                                "id": _SCHWARBER_ID,
                                "fullName": _SCHWARBER_NAME,
                            },
                        },
                        {"op": "replace", "path": "/metaData/timeStamp", "value": "T2"},
                    ]
                }
            ]
        ),
        # [2] Complete scalar PA advance applied purely in memory [REQ-POLL-5]
        json.dumps(
            [
                {
                    "diff": [
                        {"op": "replace", "path": "/metaData/timeStamp", "value": "T3"},
                        {
                            "op": "replace",
                            "path": "/liveData/linescore/outs",
                            "value": 1,
                        },
                        {
                            "op": "replace",
                            "path": "/liveData/linescore/offense/batter/id",
                            "value": _BOHM_ID,
                        },
                        {
                            "op": "replace",
                            "path": "/liveData/linescore/offense/batter/fullName",
                            "value": _BOHM_NAME,
                        },
                        {
                            "op": "replace",
                            "path": "/liveData/linescore/offense/onDeck/id",
                            "value": _HARPER_ID,
                        },
                        {
                            "op": "replace",
                            "path": "/liveData/linescore/offense/onDeck/fullName",
                            "value": _HARPER_NAME,
                        },
                    ]
                }
            ]
        ),
        # [3] Incomplete offense op -> forces fallback /feed/live returning T5 [REQ-POLL-1]
        json.dumps(
            [
                {
                    "diff": [
                        {
                            "op": "replace",
                            "path": "/liveData/linescore/offense/batter/id",
                            "value": _HARPER_ID,
                        }
                    ]
                }
            ]
        ),
        # [4] Post-fallback non-offense patch (repeats): must receive T5 and not refetch [REQ-POLL-1]
        json.dumps(
            [
                {
                    "diff": [
                        {"op": "replace", "path": "/metaData/timeStamp", "value": "T6"}
                    ]
                }
            ]
        ),
    ]

    mlb_stub.configure(
        schedule_path=_SCHEDULE_LIVE_PATH,
        game_pk=_GAME_PK,
        live_feed_json_sequence=live_feed_seq,
        diff_patch_json_sequence=diff_patch_seq,
    )

    with start_worker(
        "run-poller",
        env={"POLL_INTERVAL_MS": "15", "SCHEDULE_CACHE_MS": "60000"},
    ):
        await _wait_until(lambda: mlb_stub.stats()["diff_patch"] >= 6)

    stats = mlb_stub.stats()
    assert stats["live_feed"] == 2, (
        f"expected exactly 2 live_feed fetches (initial + fallback), got {stats}"
    )
    assert stats["diff_patch_timecodes"][:5] == ["T0", "T1", "T2", "T3", "T5"], (
        f"unexpected diffPatch timecode progression: {stats['diff_patch_timecodes']}"
    )

    transitions = await redis_client.xrange("events:transitions", "-", "+")
    observed = [
        (fields["player_name"], fields["state"], fields["outs"])
        for _, fields in transitions
    ]
    assert observed == [
        (_MARSH_NAME, "at_bat", "0"),
        (_BOHM_NAME, "on_deck", "0"),
        (_BOHM_NAME, "at_bat", "1"),
        (_HARPER_NAME, "on_deck", "1"),
        (_HARPER_NAME, "at_bat", "2"),
        (_SCHWARBER_NAME, "on_deck", "2"),
    ]

    run_worker("fanout", "fanout-once")
    run_worker("delivery", "delivery-once")

    marsh_titles = [
        c["body"]["embeds"][0]["title"]
        for c in webhook_capture.get_captured(webhook_id=wh_marsh)
    ]
    assert len(marsh_titles) == 1
    assert f"AT BAT: {_MARSH_NAME}" in marsh_titles[0]
    assert "0 outs" in marsh_titles[0]

    bohm_titles = [
        c["body"]["embeds"][0]["title"]
        for c in webhook_capture.get_captured(webhook_id=wh_bohm)
    ]
    assert len(bohm_titles) == 2
    assert any(f"ON DECK: {_BOHM_NAME}" in t and "0 outs" in t for t in bohm_titles)
    assert any(f"AT BAT: {_BOHM_NAME}" in t and "1 out)" in t for t in bohm_titles)

    harper_titles = [
        c["body"]["embeds"][0]["title"]
        for c in webhook_capture.get_captured(webhook_id=wh_harper)
    ]
    assert len(harper_titles) == 2
    assert any(f"ON DECK: {_HARPER_NAME}" in t and "1 out)" in t for t in harper_titles)
    assert any(f"AT BAT: {_HARPER_NAME}" in t and "2 outs" in t for t in harper_titles)
