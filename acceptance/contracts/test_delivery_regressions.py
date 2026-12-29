"""Delivery worker regression tests (real Redis Streams, Postgres, and webhook capture).

Covers cross-boundary delivery invariants:
  - REQ-DELIV-1: Transient Discord 500 auto-reclaimed via Redis PEL without restart
  - REQ-DELIV-2: Permanent Discord 404 ACKed, cleared in Postgres, never retried
  - REQ-DELIV-3: Concurrent outbound HTTP batch delivery (zero-sleep barrier)
  - REQ-DELIV-4: Discord 429 inline Retry-After retry in same pass
  - REQ-DELIV-5: `run-fanout` and `run-delivery` self-heal after Redis FLUSHDB / NOGROUP
  - REQ-DELIV-6: `notification_log` retention pruning on start
  - REQ-DELIV-7: Stale events dropped without alerting

Concurrent batch execution bounds and 429 header edge cases are also proven
deterministically in `internal/delivery/delivery_test.go`.

No atbatwatch imports.
"""

import asyncio
import time
import uuid
from dataclasses import dataclass
from datetime import datetime, timedelta, timezone

import asyncpg
import httpx
import pytest
import redis.asyncio as aioredis
import redis.exceptions

from acceptance.conftest import (
    _WEBHOOK_CAPTURE_INTERNAL,
    API_BASE_URL,
    MLB_STUB_BASE_URL,
    POSTGRES_DSN,
    REDIS_URL,
    WEBHOOK_CAPTURE_BASE_URL,
    MlbStubClient,
    WebhookCaptureClient,
)

_GAME_PK = 823475
_SCHEDULE_PATH = "schedule/schedule_823475_live.json"
_LIVE_FEED_PATH = "live_feed/in_progress_game_823475.json"
_BATTER_ID = 669016
_BATTER_NAME = "Brandon Marsh"


async def _wait_until(coro_or_fn, *, timeout: float = 5.0, interval: float = 0.01):
    deadline = time.monotonic() + timeout
    while True:
        res = coro_or_fn()
        if asyncio.iscoroutine(res):
            res = await res
        if res:
            return
        if time.monotonic() >= deadline:
            raise AssertionError(f"condition not met within {timeout}s")
        await asyncio.sleep(interval)


async def _group_exists(redis_client, stream: str, group: str) -> bool:
    try:
        groups = await redis_client.xinfo_groups(stream)
    except redis.exceptions.ResponseError:
        return False
    return any(g.get("name") == group for g in groups)


async def _pending_count(redis_client, stream: str, group: str) -> int:
    info = await redis_client.xpending(stream, group)
    return int(info["pending"])


async def _create_discord_follower(
    http,
    db,
    webhook_id: str,
    player_id: int = _BATTER_ID,
    player_name: str = _BATTER_NAME,
) -> tuple[int, str]:
    """Create a user with the exact webhook_id and follow the given player.
    Returns (user_id, webhook_id).
    """
    email = f"deliv-{uuid.uuid4()}@example.com"
    webhook_url = f"{_WEBHOOK_CAPTURE_INTERNAL}/hooks/{webhook_id}"

    resp = await http.post(
        "/auth/signup",
        json={
            "email": email,
            "password": "testpass123",
            "discord_webhook": webhook_url,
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

    user_id = await db.fetchval("SELECT user_id FROM users WHERE email = $1", email)
    return int(user_id), webhook_id


def _configure_live_game(mlb_stub) -> None:
    mlb_stub.configure(
        schedule_path=_SCHEDULE_PATH,
        game_pk=_GAME_PK,
        live_feed_path=_LIVE_FEED_PATH,
    )


def _run_worker_shell(worker_shell, cmd: str, *extra_args: str) -> None:
    res = worker_shell.run(cmd, *extra_args)
    if res.returncode != 0:
        raise RuntimeError(
            f"`atbatwatch {cmd}` failed (exit {res.returncode}):\n"
            f"STDOUT:\n{res.stdout}\nSTDERR:\n{res.stderr}"
        )


# ---------------------------------------------------------------------------
# Class-scoped single-pass snapshot: 404 clearing + 429 inline retry +
# concurrent barrier HTTP delivery (separate pytest nodes, 1 shared pass)
# ---------------------------------------------------------------------------


@dataclass(frozen=True)
class _SinglePassDeliverySnapshot:
    dead_caps_pass1: list[dict]
    dead_user_row: dict
    dead_log_count: int
    dead_caps_after_second_delivery: list[dict]
    dead_caps_after_new_transition: list[dict]
    rl_caps_pass1: list[dict]
    rl_log_row: dict | None
    rl_caps_after_new_transition: list[dict]
    barrier_caps_by_wh: dict[str, list[dict]]
    barrier_log_counts: list[int]
    pending_after_pass1: int


async def _collect_single_pass_delivery_snapshot(
    worker_shell,
) -> _SinglePassDeliverySnapshot:
    mlb_stub = MlbStubClient(MLB_STUB_BASE_URL)
    webhook_capture = WebhookCaptureClient(WEBHOOK_CAPTURE_BASE_URL)
    db = await asyncpg.connect(POSTGRES_DSN)
    redis_client = aioredis.from_url(REDIS_URL, decode_responses=True)
    try:
        mlb_stub.reset()
        webhook_capture.reset()

        async with httpx.AsyncClient(base_url=API_BASE_URL) as http:
            dead_uid, dead_wh = await _create_discord_follower(
                http, db, f"dead-{uuid.uuid4()}"
            )
            rl_uid, rl_wh = await _create_discord_follower(
                http, db, f"ratelimit-{uuid.uuid4()}"
            )
            barrier_group = uuid.uuid4().hex[:12]
            barrier_users: list[tuple[int, str]] = []
            for i in range(3):
                uid, wh = await _create_discord_follower(
                    http, db, f"barrier-3-{barrier_group}-{i}"
                )
                barrier_users.append((uid, wh))

        _configure_live_game(mlb_stub)

        # Pass 1: all 5 followers delivered concurrently in one delivery-once pass.
        _run_worker_shell(worker_shell, "poll-once")
        _run_worker_shell(worker_shell, "fanout-once")
        _run_worker_shell(worker_shell, "delivery-once")

        dead_caps_pass1 = webhook_capture.get_captured(webhook_id=dead_wh)
        dead_row = await db.fetchrow(
            "SELECT notification_target_type, notification_target_id FROM users WHERE user_id = $1",
            dead_uid,
        )
        dead_log_count = int(
            await db.fetchval(
                "SELECT COUNT(*) FROM notification_log WHERE user_id = $1", dead_uid
            )
        )
        rl_caps_pass1 = webhook_capture.get_captured(webhook_id=rl_wh)
        rl_row = await db.fetchrow(
            "SELECT status, discord_sent FROM notification_log WHERE user_id = $1",
            rl_uid,
        )
        barrier_caps_by_wh = {
            wh: webhook_capture.get_captured(webhook_id=wh) for _, wh in barrier_users
        }
        barrier_log_counts = [
            int(
                await db.fetchval(
                    "SELECT COUNT(*) FROM notification_log WHERE user_id = $1 AND status = 'sent'",
                    uid,
                )
            )
            for uid, _ in barrier_users
        ]
        pending_after_pass1 = await _pending_count(
            redis_client, "events:deliveries", "delivery-group"
        )

        # Second delivery-once must not retry the 404 webhook.
        _run_worker_shell(worker_shell, "delivery-once")
        dead_caps_after_second = webhook_capture.get_captured(webhook_id=dead_wh)

        # New transition for the same player must not hit the cleared 404 webhook
        # (while the active ratelimit user receives a fresh delivery).
        # Clear barrier users first so they don't re-enter the spent barrier group.
        await db.execute(
            "DELETE FROM follows WHERE user_id = ANY($1::int[])",
            [uid for uid, _ in barrier_users],
        )
        await redis_client.delete(f"game:{_GAME_PK}:offense")
        _run_worker_shell(worker_shell, "poll-once")
        _run_worker_shell(worker_shell, "fanout-once")
        _run_worker_shell(worker_shell, "delivery-once")

        dead_caps_after_new = webhook_capture.get_captured(webhook_id=dead_wh)
        rl_caps_after_new = webhook_capture.get_captured(webhook_id=rl_wh)

        return _SinglePassDeliverySnapshot(
            dead_caps_pass1=dead_caps_pass1,
            dead_user_row=dict(dead_row) if dead_row is not None else {},
            dead_log_count=dead_log_count,
            dead_caps_after_second_delivery=dead_caps_after_second,
            dead_caps_after_new_transition=dead_caps_after_new,
            rl_caps_pass1=rl_caps_pass1,
            rl_log_row=dict(rl_row) if rl_row is not None else None,
            rl_caps_after_new_transition=rl_caps_after_new,
            barrier_caps_by_wh=barrier_caps_by_wh,
            barrier_log_counts=barrier_log_counts,
            pending_after_pass1=pending_after_pass1,
        )
    finally:
        await db.execute(
            "TRUNCATE users, players, follows, notification_log RESTART IDENTITY CASCADE"
        )
        await db.close()
        await redis_client.flushdb()
        await redis_client.aclose()
        mlb_stub.reset()
        webhook_capture.reset()


@pytest.fixture(scope="class")
def single_pass_delivery(stack, worker_shell) -> _SinglePassDeliverySnapshot:
    return asyncio.run(_collect_single_pass_delivery_snapshot(worker_shell))


class TestDeliverySinglePassContracts:
    """Independent per-requirement assertions backed by one shared delivery pass."""

    def test_permanent_404_acked_cleared_and_never_retried(
        self, single_pass_delivery: _SinglePassDeliverySnapshot
    ):
        """REQ-DELIV-2: 404 webhook is attempted once, ACKed, cleared in DB, and
        never attempted on subsequent `delivery-once` or later player transitions."""
        s = single_pass_delivery
        assert len(s.dead_caps_pass1) == 1
        assert s.dead_caps_pass1[0]["status"] == 404
        assert s.dead_user_row["notification_target_type"] is None
        assert s.dead_user_row["notification_target_id"] is None
        assert s.dead_log_count == 0
        assert s.pending_after_pass1 == 0
        assert len(s.dead_caps_after_second_delivery) == 1
        assert len(s.dead_caps_after_new_transition) == 1
        # Positive control: active follower did receive the new transition.
        assert [c["status"] for c in s.rl_caps_after_new_transition] == [429, 200, 200]

    def test_discord_429_respects_retry_after_inline(
        self, single_pass_delivery: _SinglePassDeliverySnapshot
    ):
        """REQ-DELIV-4: 429 with short Retry-After retries inline within the same
        `delivery-once` pass, succeeds on attempt 2, logs `sent`, and ACKs."""
        s = single_pass_delivery
        assert [c["status"] for c in s.rl_caps_pass1] == [429, 200]
        assert s.rl_log_row is not None
        assert s.rl_log_row["status"] == "sent"
        assert s.rl_log_row["discord_sent"] is True
        assert s.pending_after_pass1 == 0

    def test_concurrent_webhook_delivery_meets_barrier(
        self, single_pass_delivery: _SinglePassDeliverySnapshot
    ):
        """REQ-DELIV-3: Three `barrier-3-*` webhooks in the same `delivery-once`
        batch must all be in flight concurrently to pass the stub barrier (200 vs 504)."""
        s = single_pass_delivery
        assert len(s.barrier_caps_by_wh) == 3
        for wh, caps in s.barrier_caps_by_wh.items():
            assert len(caps) == 1, f"expected 1 POST for {wh}, got {len(caps)}"
            assert caps[0]["status"] == 200, (
                f"barrier webhook {wh} returned {caps[0]['status']} "
                "(504 indicates delivery-once serialized outbound HTTP requests)"
            )
        assert s.barrier_log_counts == [1, 1, 1]
        assert s.pending_after_pass1 == 0


# ---------------------------------------------------------------------------
# Daemon & standalone delivery tests
# ---------------------------------------------------------------------------


async def test_transient_500_auto_reclaimed_without_restart(
    mlb_stub, redis_client, webhook_capture, db, http, run_worker, start_worker
):
    """REQ-DELIV-1: HTTP 500 on attempt 1 leaves the entry pending; `run-delivery`
    automatically reclaims and succeeds on attempt 2 without restarting."""
    user_id, webhook_id = await _create_discord_follower(
        http, db, f"flaky-{uuid.uuid4()}"
    )
    _configure_live_game(mlb_stub)

    run_worker("poller", "poll-once")
    run_worker("fanout", "fanout-once")

    with start_worker(
        "run-delivery",
        env={"PEL_MIN_IDLE_MS": "30", "PEL_RECLAIM_INTERVAL_MS": "30"},
    ):

        async def _settled() -> bool:
            if len(webhook_capture.get_captured(webhook_id=webhook_id)) < 2:
                return False
            if not await _group_exists(
                redis_client, "events:deliveries", "delivery-group"
            ):
                return False
            return (
                await _pending_count(
                    redis_client, "events:deliveries", "delivery-group"
                )
                == 0
            )

        await _wait_until(_settled)

    captured = webhook_capture.get_captured(webhook_id=webhook_id)
    assert [c["status"] for c in captured] == [500, 200]

    rows = await db.fetch(
        "SELECT status, discord_sent FROM notification_log WHERE user_id = $1", user_id
    )
    assert len(rows) == 1
    assert rows[0]["status"] == "sent"
    assert rows[0]["discord_sent"] is True
    assert (
        await _pending_count(redis_client, "events:deliveries", "delivery-group") == 0
    )


async def test_workers_self_heal_after_redis_flushdb(
    mlb_stub, redis_client, webhook_capture, db, http, run_worker, start_worker
):
    """REQ-DELIV-5: Running `run-fanout` and `run-delivery` daemons recover from
    Redis FLUSHDB / NOGROUP by recreating consumer groups and delivering a new alert."""
    user_id, webhook_id = await _create_discord_follower(http, db, f"ok-{uuid.uuid4()}")
    worker_env = {"PEL_MIN_IDLE_MS": "25", "PEL_RECLAIM_INTERVAL_MS": "25"}

    async def _both_groups_ready() -> bool:
        return await _group_exists(
            redis_client, "events:transitions", "fanout-group"
        ) and await _group_exists(redis_client, "events:deliveries", "delivery-group")

    with (
        start_worker("run-fanout", env=worker_env),
        start_worker("run-delivery", env=worker_env),
    ):
        await _wait_until(_both_groups_ready)
        await redis_client.flushdb()
        await _wait_until(_both_groups_ready)

        _configure_live_game(mlb_stub)
        run_worker("poller", "poll-once")

        async def _delivered_and_acked() -> bool:
            if len(webhook_capture.get_captured(webhook_id=webhook_id)) != 1:
                return False
            return (
                await _pending_count(redis_client, "events:transitions", "fanout-group")
                == 0
                and await _pending_count(
                    redis_client, "events:deliveries", "delivery-group"
                )
                == 0
            )

        await _wait_until(_delivered_and_acked)

    captured = webhook_capture.get_captured(webhook_id=webhook_id)
    assert len(captured) == 1
    title = captured[0]["body"]["embeds"][0]["title"]
    assert "AT BAT" in title
    assert _BATTER_NAME in title

    status = await db.fetchval(
        "SELECT status FROM notification_log WHERE user_id = $1", user_id
    )
    assert status == "sent"


async def test_notification_log_retention_pruning(redis_client, db, run_worker):
    """REQ-DELIV-6: `delivery-once` with pruning enabled deletes rows older than
    `NOTIFICATION_LOG_RETENTION_DAYS` while keeping recent rows."""
    user_id = await db.fetchval(
        "INSERT INTO users (email, notification_target_type, notification_target_id) "
        "VALUES ($1, 'discord', 'http://webhook-capture:9002/hooks/prune-test') "
        "RETURNING user_id",
        f"prune-{uuid.uuid4()}@example.com",
    )
    await db.execute(
        "INSERT INTO players (player_id, full_name) VALUES ($1, $2) "
        "ON CONFLICT DO NOTHING",
        _BATTER_ID,
        _BATTER_NAME,
    )

    old_event = str(uuid.uuid4())
    recent_event = str(uuid.uuid4())
    await db.execute(
        "INSERT INTO notification_log (event_id, user_id, player_id, state, status, sent_at) "
        "VALUES ($1, $2, $3, 'at_bat', 'sent', NOW() - INTERVAL '10 days')",
        old_event,
        user_id,
        _BATTER_ID,
    )
    await db.execute(
        "INSERT INTO notification_log (event_id, user_id, player_id, state, status, sent_at) "
        "VALUES ($1, $2, $3, 'at_bat', 'sent', NOW() - INTERVAL '1 day')",
        recent_event,
        user_id,
        _BATTER_ID,
    )

    run_worker(
        "delivery",
        "delivery-once",
        env={
            "NOTIFICATION_LOG_PRUNE_ON_START": "true",
            "NOTIFICATION_LOG_RETENTION_DAYS": "7",
        },
    )

    old_remaining = await db.fetchval(
        "SELECT COUNT(*) FROM notification_log WHERE event_id = $1", old_event
    )
    recent_remaining = await db.fetchval(
        "SELECT COUNT(*) FROM notification_log WHERE event_id = $1", recent_event
    )
    assert old_remaining == 0, "expected 10-day-old notification_log row to be pruned"
    assert recent_remaining == 1, "expected 1-day-old notification_log row to remain"


async def test_stale_events_dropped_without_alerting(
    mlb_stub, redis_client, webhook_capture, db, http, run_worker
):
    """REQ-DELIV-7: Events older than `DELIVERY_MAX_AGE_SECONDS` (default 600s)
    are dropped without alerting, ACKed, and leave 0 `notification_log` rows."""
    _, webhook_id = await _create_discord_follower(http, db, f"ok-{uuid.uuid4()}")
    _configure_live_game(mlb_stub)

    stale_ts = (datetime.now(timezone.utc) - timedelta(hours=2)).strftime(
        "%Y-%m-%dT%H:%M:%S.%f+00:00"
    )
    run_worker("poller", "poll-once", env={"ATBATWATCH_FIXED_NOW": stale_ts})
    run_worker("fanout", "fanout-once")
    run_worker("delivery", "delivery-once")

    assert webhook_capture.get_captured(webhook_id=webhook_id) == []
    assert await db.fetchval("SELECT COUNT(*) FROM notification_log") == 0
    assert (
        await _pending_count(redis_client, "events:deliveries", "delivery-group") == 0
    )
