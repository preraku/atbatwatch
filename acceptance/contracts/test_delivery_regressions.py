"""Delivery regression contract tests.

Tests retry/reclaim, permanent-failure dead-lettering/acking, and parallel
delivery using webhook_capture fault prefixes (flaky-, dead-, slow-).
No atbatwatch imports.
"""

import subprocess
import time
import uuid

from acceptance.conftest import (
    _COMPOSE_FILE,
    _PROJECT_ROOT,
    _WEBHOOK_CAPTURE_INTERNAL,
)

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


def _start_delivery(env: dict[str, str] | None = None) -> tuple[subprocess.Popen, str]:
    env_args: list[str] = []
    for k, v in (env or {}).items():
        env_args += ["-e", f"{k}={v}"]
    container_name = f"atbatwatch-test-delivery-{uuid.uuid4().hex[:8]}"

    proc = subprocess.Popen(
        [
            "docker",
            "compose",
            "-f",
            str(_COMPOSE_FILE),
            "--profile",
            "workers",
            "run",
            "--rm",
            "-T",
            "--name",
            container_name,
            *env_args,
            "delivery",
            "atbatwatch",
            "run-delivery",
        ],
        cwd=str(_PROJECT_ROOT),
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    return proc, container_name


def _stop_proc(proc: subprocess.Popen, container_name: str) -> None:
    subprocess.run(
        ["docker", "stop", "-t", "5", container_name],
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
        check=False,
    )
    proc.terminate()
    try:
        proc.wait(timeout=10)
    except subprocess.TimeoutExpired:
        proc.kill()
        proc.wait()
    subprocess.run(
        ["docker", "rm", "-f", container_name],
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
        check=False,
    )


async def test_flaky_webhook_retried_automatically_without_restart(
    mlb_stub, redis_client, webhook_capture, db, http, run_worker
):
    """A 500 response on attempt 1 is automatically reclaimed and retried by
    run-delivery without restarting the worker, leaving 0 pending entries."""
    webhook_id = f"flaky-{uuid.uuid4()}"
    await _create_follower_with_webhook_id(http, webhook_id)
    _configure_stub(mlb_stub)

    run_worker("poller", "poll-once")
    run_worker("fanout", "fanout-once")

    proc, container_name = _start_delivery(
        env={
            "PEL_MIN_IDLE_MS": "500",
            "PEL_RECLAIM_INTERVAL_MS": "500",
        }
    )
    try:
        deadline = time.monotonic() + 8.0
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
            time.sleep(0.2)
    finally:
        _stop_proc(proc, container_name)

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
    """Three slow webhooks (each sleeping 1.5s) are delivered concurrently so all
    three finish within ~1s of each other (sequential would span >= 3.0s)."""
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
    assert span < 1.0, (
        f"Expected concurrent delivery of 3 slow (1.5s) webhooks (span < 1.0s), got {span:.2f}s"
    )
