"""Poller regression contract tests.

Drives the poller against mlb_stub sequences and outages, inspecting only
external wire surfaces (stub /admin/stats and Redis streams). No atbatwatch
imports.
"""

import json
import time
import uuid

import httpx

from acceptance.conftest import _WEBHOOK_CAPTURE_INTERNAL, MLB_STUB_BASE_URL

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


async def _signup_and_follow(http, player_id: int, player_name: str) -> str:
    webhook_id = str(uuid.uuid4())
    resp = await http.post(
        "/auth/signup",
        json={
            "email": f"poller-reg-{uuid.uuid4()}@example.com",
            "password": "pass",
            "discord_webhook": f"{_WEBHOOK_CAPTURE_INTERNAL}/hooks/{webhook_id}",
        },
    )
    assert resp.status_code == 201, f"signup failed: {resp.text}"
    auth = {"Authorization": f"Bearer {resp.json()['token']}"}
    follow_resp = await http.post(
        "/me/follows",
        json={"player_id": player_id, "full_name": player_name},
        headers=auth,
    )
    assert follow_resp.status_code == 201, f"follow failed: {follow_resp.text}"
    return webhook_id


async def test_warmup_to_in_progress_notifies_leadoff_and_on_deck(
    stack, mlb_stub, redis_client, webhook_capture, db, http, run_worker, start_worker
):
    """When a game starts in Warmup with the starting lineup already populated,
    transitioning to 'In Progress' via diffPatch (without touching offense) must
    still alert followers of the leadoff batter and on-deck hitter."""
    wh_leadoff = await _signup_and_follow(http, 660271, "Shohei Ohtani")
    wh_ondeck = await _signup_and_follow(http, 669743, "Alex Call")

    warmup_feed = json.dumps(
        {
            "metaData": {"timeStamp": "20260421_001552"},
            "gameData": {"status": {"detailedState": "Warmup"}},
            "liveData": {
                "linescore": {
                    "currentInning": 1,
                    "isTopInning": True,
                    "outs": 0,
                    "offense": {
                        "batter": {"id": 660271, "fullName": "Shohei Ohtani"},
                        "onDeck": {"id": 669743, "fullName": "Alex Call"},
                    },
                }
            },
        }
    )
    patch_first_pitch = json.dumps(
        [
            {
                "diff": [
                    {
                        "op": "replace",
                        "path": "/metaData/timeStamp",
                        "value": "20260421_004005",
                    },
                    {
                        "op": "replace",
                        "path": "/gameData/status/detailedState",
                        "value": "In Progress",
                    },
                ]
            }
        ]
    )
    patch_noop = json.dumps(
        [
            {
                "diff": [
                    {
                        "op": "replace",
                        "path": "/metaData/timeStamp",
                        "value": "20260421_004015",
                    }
                ]
            }
        ]
    )

    mlb_stub.configure(
        schedule_path=_SCHEDULE_PATH,
        game_pk=_GAME_PK,
        live_feed_json_sequence=[warmup_feed],
        diff_patch_json_sequence=[patch_first_pitch, patch_noop],
    )

    with start_worker(
        "run-poller", env={"POLL_INTERVAL_MS": "50", "SCHEDULE_CACHE_MS": "5000"}
    ):
        deadline = time.monotonic() + 5.0
        while time.monotonic() < deadline:
            messages = await redis_client.xrange("events:transitions", "-", "+")
            if len(messages) >= 2:
                break
            time.sleep(0.03)

    run_worker("fanout", "fanout-once")
    run_worker("delivery", "delivery-once")

    leadoff_alerts = webhook_capture.get_captured(webhook_id=wh_leadoff)
    ondeck_alerts = webhook_capture.get_captured(webhook_id=wh_ondeck)
    assert len(leadoff_alerts) == 1
    assert "AT BAT: Shohei Ohtani" in leadoff_alerts[0]["body"]["embeds"][0]["title"]
    assert len(ondeck_alerts) == 1
    assert "ON DECK: Alex Call" in ondeck_alerts[0]["body"]["embeds"][0]["title"]


async def test_full_diff_patch_advances_plate_appearances_without_refetching_live_feed(
    stack, mlb_stub, redis_client, webhook_capture, db, http, run_worker, start_worker
):
    """Complete diffPatch updates advance batter/on-deck state and emit all
    expected alerts in memory without re-downloading the full live feed."""
    wh_marsh = await _signup_and_follow(http, 669016, "Brandon Marsh")
    wh_bohm = await _signup_and_follow(http, 664761, "Alec Bohm")
    wh_harper = await _signup_and_follow(http, 547180, "Bryce Harper")

    feed_t1 = _live_feed_json("20260420_010001", 669016, "Brandon Marsh")
    patch_next_batter = json.dumps(
        [
            {
                "diff": [
                    {
                        "op": "replace",
                        "path": "/metaData/timeStamp",
                        "value": "20260420_010015",
                    },
                    {
                        "op": "replace",
                        "path": "/liveData/linescore/outs",
                        "value": 1,
                    },
                    {
                        "op": "replace",
                        "path": "/liveData/linescore/offense/batter/id",
                        "value": 664761,
                    },
                    {
                        "op": "replace",
                        "path": "/liveData/linescore/offense/batter/fullName",
                        "value": "Alec Bohm",
                    },
                    {
                        "op": "replace",
                        "path": "/liveData/linescore/offense/onDeck/id",
                        "value": 547180,
                    },
                    {
                        "op": "replace",
                        "path": "/liveData/linescore/offense/onDeck/fullName",
                        "value": "Bryce Harper",
                    },
                ]
            }
        ]
    )
    patch_noop = json.dumps(
        [
            {
                "diff": [
                    {
                        "op": "replace",
                        "path": "/metaData/timeStamp",
                        "value": "20260420_010030",
                    }
                ]
            }
        ]
    )

    mlb_stub.configure(
        schedule_path=_SCHEDULE_PATH,
        game_pk=_GAME_PK,
        live_feed_json_sequence=[feed_t1],
        diff_patch_json_sequence=[patch_next_batter, patch_noop],
    )

    with start_worker(
        "run-poller", env={"POLL_INTERVAL_MS": "50", "SCHEDULE_CACHE_MS": "5000"}
    ):
        deadline = time.monotonic() + 5.0
        while time.monotonic() < deadline:
            stats = _stub_stats()
            if stats["diff_patch"] >= 2:
                break
            time.sleep(0.03)

    run_worker("fanout", "fanout-once")
    run_worker("delivery", "delivery-once")

    stats = _stub_stats()
    assert stats["live_feed"] == 1, (
        f"Expected only 1 initial live_feed fetch, got {stats['live_feed']}"
    )

    marsh_alerts = webhook_capture.get_captured(webhook_id=wh_marsh)
    bohm_alerts = webhook_capture.get_captured(webhook_id=wh_bohm)
    harper_alerts = webhook_capture.get_captured(webhook_id=wh_harper)

    assert len(marsh_alerts) == 1
    assert "AT BAT: Brandon Marsh" in marsh_alerts[0]["body"]["embeds"][0]["title"]

    bohm_titles = [a["body"]["embeds"][0]["title"] for a in bohm_alerts]
    assert len(bohm_titles) == 2
    assert any("ON DECK: Alec Bohm" in t for t in bohm_titles)
    assert any("AT BAT: Alec Bohm" in t and "1 out" in t for t in bohm_titles)

    assert len(harper_alerts) == 1
    assert "ON DECK: Bryce Harper" in harper_alerts[0]["body"]["embeds"][0]["title"]


def test_schedule_cache_avoids_redundant_schedule_calls_during_live_game(
    stack, mlb_stub, redis_client, start_worker
):
    """With schedule caching enabled, live diffPatch polls reuse the cached
    schedule rather than hitting /api/v1/schedule every poll cycle."""
    feed_t1 = _live_feed_json("20260420_010001", 669016, "Brandon Marsh")
    patch_noop = json.dumps(
        [
            {
                "diff": [
                    {
                        "op": "replace",
                        "path": "/metaData/timeStamp",
                        "value": "20260420_010010",
                    }
                ]
            }
        ]
    )

    mlb_stub.configure(
        schedule_path=_SCHEDULE_PATH,
        game_pk=_GAME_PK,
        live_feed_json_sequence=[feed_t1],
        diff_patch_json_sequence=[patch_noop],
    )

    with start_worker(
        "run-poller", env={"POLL_INTERVAL_MS": "50", "SCHEDULE_CACHE_MS": "5000"}
    ):
        deadline = time.monotonic() + 5.0
        while time.monotonic() < deadline:
            if _stub_stats()["diff_patch"] >= 4:
                break
            time.sleep(0.03)

    stats = _stub_stats()
    assert stats["diff_patch"] >= 4
    assert stats["schedule"] == 1, (
        f"Expected 1 cached schedule call across >=4 diff_patch polls, got {stats['schedule']}"
    )


async def test_delayed_start_keeps_polling_and_catches_game_start(
    stack, mlb_stub, redis_client, start_worker
):
    """A non-terminal game whose scheduled gameDate has passed (e.g. Delayed Start)
    keeps the poller at normal interval instead of sleeping up to 2 hours."""
    from datetime import UTC, datetime, timedelta

    past_start = (datetime.now(UTC) - timedelta(minutes=10)).strftime(
        "%Y-%m-%dT%H:%M:%SZ"
    )
    schedule_json = json.dumps(
        {
            "totalItems": 1,
            "totalGames": 1,
            "totalGamesInProgress": 0,
            "dates": [
                {
                    "date": datetime.now(UTC).strftime("%Y-%m-%d"),
                    "totalGames": 1,
                    "games": [
                        {
                            "gamePk": _GAME_PK,
                            "gameDate": past_start,
                            "status": {
                                "abstractGameState": "Preview",
                                "detailedState": "Delayed Start",
                            },
                            "teams": {
                                "home": {
                                    "team": {"id": 143, "name": "Philadelphia Phillies"}
                                },
                                "away": {"team": {"id": 144, "name": "Atlanta Braves"}},
                            },
                        }
                    ],
                }
            ],
        }
    )

    mlb_stub.configure(
        schedule_json=schedule_json,
        game_pk=_GAME_PK,
        live_feed_path=_LIVE_FEED_PATH,
    )

    with start_worker("run-poller", env={"POLL_INTERVAL_MS": "50"}):
        deadline = time.monotonic() + 2.0
        while time.monotonic() < deadline:
            if _stub_stats()["schedule"] >= 5:
                break
            time.sleep(0.03)

    calls = _stub_stats()["schedule"]
    assert calls >= 5, (
        f"Expected poller to keep polling a Delayed Start game (>=5 calls), got {calls}"
    )


async def test_baserunner_offense_ops_do_not_refetch_full_live_feed(
    stack, mlb_stub, redis_client, start_worker
):
    """Adding/removing a baserunner under /liveData/linescore/offense/first must
    not trigger a full live_feed refetch or emit spurious transitions."""
    feed_t1 = _live_feed_json("20260420_010001", 669016, "Brandon Marsh")
    patch_runner = json.dumps(
        [
            {
                "diff": [
                    {
                        "op": "replace",
                        "path": "/metaData/timeStamp",
                        "value": "20260420_010010",
                    },
                    {
                        "op": "add",
                        "path": "/liveData/linescore/offense/first",
                        "value": {"id": 547180, "fullName": "Bryce Harper"},
                    },
                ]
            }
        ]
    )
    patch_runner_removed = json.dumps(
        [
            {
                "diff": [
                    {
                        "op": "replace",
                        "path": "/metaData/timeStamp",
                        "value": "20260420_010020",
                    },
                    {
                        "op": "remove",
                        "path": "/liveData/linescore/offense/first",
                    },
                ]
            }
        ]
    )

    mlb_stub.configure(
        schedule_path=_SCHEDULE_PATH,
        game_pk=_GAME_PK,
        live_feed_json_sequence=[feed_t1],
        diff_patch_json_sequence=[patch_runner, patch_runner_removed],
    )

    with start_worker(
        "run-poller", env={"POLL_INTERVAL_MS": "50", "SCHEDULE_CACHE_MS": "5000"}
    ):
        deadline = time.monotonic() + 5.0
        while time.monotonic() < deadline:
            if _stub_stats()["diff_patch"] >= 3:
                break
            time.sleep(0.03)

    stats = _stub_stats()
    assert stats["live_feed"] == 1, (
        f"Expected only 1 initial live_feed fetch across baserunner ops, got {stats['live_feed']}"
    )
    messages = await redis_client.xrange("events:transitions", "-", "+")
    assert len(messages) == 2, (
        f"Expected only the 2 initial transitions (batter + on_deck), got {len(messages)}"
    )
