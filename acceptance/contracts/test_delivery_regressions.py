"""Delivery regression contract tests.

Tests retry/reclaim, permanent-failure dead-lettering/acking, and parallel
delivery using webhook_capture fault prefixes (flaky-, dead-, slow-).
No atbatwatch imports.
"""

import time
import uuid

from acceptance.conftest import _WEBHOOK_CAPTURE_INTERNAL

_GAME_PK = 823475
_SCHEDULE_PATH = "schedule/schedule_823475_live.json"
_LIVE_FEED_PATH = "live_feed/in_progress_game_823475.json"
_BATTER_ID = 669016
_BATTER_NAME = "Brandon Marsh"


def _configure_stub(mlb_stub) -> None:
    mlb_stub.configure(
        schedule_path=_SCHEDULE_PATH,
        game_pk=_GAME_PK,
        live_feed_path=_LIVE_FEED_PATH,
    )


async def _create_follower_with_webhook_id(http, webhook_id: str) -> str:
    email = f"deliv-reg-{uuid.uuid4()}@example.com"
    webhook_url = f"{_WEBHOOK_CAPTURE_INTERNAL}/hooks/{webhook_id}"

    resp = await http.post(
        "/auth/signup",
        json={"email": email, "password": "pass", "discord_webhook": webhook_url},
    )
    assert resp.status_code == 201, f"signup failed: {resp.text}"
    token = resp.json()["token"]
    auth = {"Authorization": f"Bearer {token}"}

    follow_resp = await http.post(
        "/me/follows",
        json={"player_id": _BATTER_ID, "full_name": _BATTER_NAME},
        headers=auth,
    )
    assert follow_resp.status_code == 201, f"follow failed: {follow_resp.text}"
    return webhook_id


async def test_flaky_webhook_retried_automatically_without_restart(
    mlb_stub, redis_client, webhook_capture, db, http, run_worker, start_worker
):
    """A 500 response on attempt 1 is automatically reclaimed and retried by
    run-delivery without restarting the worker, leaving 0 pending entries."""
    webhook_id = f"flaky-{uuid.uuid4()}"
    await _create_follower_with_webhook_id(http, webhook_id)
    _configure_stub(mlb_stub)

    run_worker("poller", "poll-once")
    run_worker("fanout", "fanout-once")

    with start_worker(
        "run-delivery",
        env={
            "PEL_MIN_IDLE_MS": "100",
            "PEL_RECLAIM_INTERVAL_MS": "100",
        },
    ):
        deadline = time.monotonic() + 5.0
        captured: list[dict] = []
        pending_count = 1
        while time.monotonic() < deadline:
            captured = webhook_capture.get_captured(webhook_id=webhook_id)
            if len(captured) >= 2:
                pending = await redis_client.xpending(
                    "events:deliveries", "delivery-group"
                )
                pending_count = pending["pending"]
                if pending_count == 0:
                    break
            time.sleep(0.03)

    assert len(captured) == 2, (
        f"Expected 2 attempts for flaky webhook, got {len(captured)}"
    )
    assert captured[0]["status"] == 500
    assert captured[1]["status"] == 200

    log_count = await db.fetchval("SELECT COUNT(*) FROM notification_log")
    assert log_count == 1

    pending = await redis_client.xpending("events:deliveries", "delivery-group")
    assert pending["pending"] == 0, (
        f"Expected 0 pending entries after retry succeeded, got {pending['pending']}"
    )


async def test_permanent_404_webhook_not_retried_forever(
    mlb_stub, redis_client, webhook_capture, db, http, run_worker
):
    """A permanent 404 webhook is acked immediately (not left pending or retried)."""
    webhook_id = f"dead-{uuid.uuid4()}"
    await _create_follower_with_webhook_id(http, webhook_id)
    _configure_stub(mlb_stub)

    run_worker("poller", "poll-once")
    run_worker("fanout", "fanout-once")
    run_worker("delivery", "delivery-once")

    captured = webhook_capture.get_captured(webhook_id=webhook_id)
    assert len(captured) == 1, f"Expected 1 attempt, got {len(captured)}"
    assert captured[0]["status"] == 404

    pending = await redis_client.xpending("events:deliveries", "delivery-group")
    assert pending["pending"] == 0, (
        f"Expected 0 pending entries after 404, got {pending['pending']}"
    )

    # A second delivery-once must not send a retry.
    run_worker("delivery", "delivery-once")
    captured_after = webhook_capture.get_captured(webhook_id=webhook_id)
    assert len(captured_after) == 1, (
        f"Expected no retry after 404, got {len(captured_after)} total attempts"
    )


async def test_slow_webhook_does_not_block_fast_follower(
    mlb_stub, redis_client, webhook_capture, db, http, run_worker
):
    """Three slow webhooks (each sleeping 0.4s) are delivered concurrently so all
    three finish within 0.3s of each other (sequential would span >= 0.8s)."""
    webhook_ids = [f"slow-{uuid.uuid4()}" for _ in range(3)]
    for wid in webhook_ids:
        await _create_follower_with_webhook_id(http, wid)
    _configure_stub(mlb_stub)

    run_worker("poller", "poll-once")
    run_worker("fanout", "fanout-once")
    run_worker("delivery", "delivery-once")

    timestamps: list[float] = []
    for wid in webhook_ids:
        entries = webhook_capture.get_captured(webhook_id=wid)
        assert len(entries) == 1, f"Expected 1 POST for {wid}, got {len(entries)}"
        assert entries[0]["status"] == 200
        timestamps.append(entries[0]["timestamp"])

    span = max(timestamps) - min(timestamps)
    assert span < 0.3, (
        f"Expected concurrent delivery of 3 slow (0.4s) webhooks (span < 0.3s), got {span:.2f}s"
    )


async def test_discord_429_respects_retry_after_and_delivers_immediately(
    mlb_stub, redis_client, webhook_capture, db, http, run_worker
):
    """A Discord 429 with a short Retry-After header is retried inline within a
    single delivery pass instead of waiting for a 30s PEL reclaim."""
    webhook_id = f"ratelimit-{uuid.uuid4()}"
    await _create_follower_with_webhook_id(http, webhook_id)
    _configure_stub(mlb_stub)

    run_worker("poller", "poll-once")
    run_worker("fanout", "fanout-once")
    run_worker("delivery", "delivery-once")

    captured = webhook_capture.get_captured(webhook_id=webhook_id)
    assert len(captured) == 2
    assert captured[0]["status"] == 429
    assert captured[1]["status"] == 200

    log_count = await db.fetchval(
        "SELECT COUNT(*) FROM notification_log WHERE status = 'sent'"
    )
    assert log_count == 1

    pending = await redis_client.xpending("events:deliveries", "delivery-group")
    assert pending["pending"] == 0


async def test_workers_self_heal_after_redis_flush_nogroup(
    mlb_stub, redis_client, webhook_capture, db, http, run_worker, start_worker
):
    """If Redis is flushed while fanout and delivery workers are running, both
    recreate their consumer groups on NOGROUP and resume delivering alerts."""
    webhook_id = str(uuid.uuid4())
    await _create_follower_with_webhook_id(http, webhook_id)
    _configure_stub(mlb_stub)

    with (
        start_worker("run-fanout", env={"PEL_RECLAIM_INTERVAL_MS": "100"}),
        start_worker("run-delivery", env={"PEL_RECLAIM_INTERVAL_MS": "100"}),
    ):
        time.sleep(0.2)
        await redis_client.flushdb()
        time.sleep(0.3)

        run_worker("poller", "poll-once")

        deadline = time.monotonic() + 5.0
        captured: list[dict] = []
        while time.monotonic() < deadline:
            captured = webhook_capture.get_captured(webhook_id=webhook_id)
            if captured:
                break
            time.sleep(0.05)

    assert len(captured) == 1
    assert captured[0]["status"] == 200
    assert "AT BAT" in captured[0]["body"]["embeds"][0]["title"]


async def test_notification_log_prunes_old_rows(db, run_worker):
    """Old notification_log rows beyond retention days are pruned while recent
    rows are preserved."""
    user_id = await db.fetchval(
        "INSERT INTO users (email, notification_target_type, notification_target_id) "
        "VALUES ($1, 'discord', 'http://x.invalid') RETURNING user_id",
        f"prune-{uuid.uuid4()}@example.com",
    )
    await db.execute(
        "INSERT INTO players (player_id, full_name) VALUES ($1, $2) ON CONFLICT DO NOTHING",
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

    remaining = await db.fetch("SELECT event_id FROM notification_log")
    assert [r["event_id"] for r in remaining] == [recent_event]
