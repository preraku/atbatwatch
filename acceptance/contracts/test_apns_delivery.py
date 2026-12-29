"""APNs push delivery & dual-channel contract tests (real workers, Postgres, Redis).

Uses class-scoped arrange fixtures so orthogonal per-user scenarios share a
single pipeline pass while each requirement executes and reports as its own
independent pytest test node:
  - `TestAPNsSinglePassContracts`:
      REQ-APNS-1..7 (app-only push, headers/expiration/collapse-id, idempotency,
      dual-channel single log row, 410 Unregistered, 400 DeviceTokenNotForTopic,
      403 ExpiredProviderToken inline retry)
  - `TestAPNsDualChannelPartialFailure`:
      REQ-APNS-8 (Discord 200 + APNs 503->200 retries only APNs)
      REQ-APNS-9 (APNs 200 + Discord 500->200 retries only Discord)

No atbatwatch imports.
"""

import asyncio
import time
import uuid
from dataclasses import dataclass

import asyncpg
import httpx
import pytest
import redis.asyncio as aioredis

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
_APNS_TOPIC = "com.prerak.upadhyaya.AtBatWatch"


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


async def _pending_count(redis_client) -> int:
    info = await redis_client.xpending("events:deliveries", "delivery-group")
    return int(info["pending"])


async def _create_follower(
    http,
    db,
    *,
    device_token: str,
    webhook_prefix: str | None = None,
) -> tuple[int, str | None, str]:
    """Create a user with an iOS device token (and optional Discord webhook)
    following the active batter. Returns (user_id, webhook_id, device_token)."""
    email = f"apns-{uuid.uuid4()}@example.com"
    signup_body: dict = {"email": email, "password": "testpass123"}
    webhook_id: str | None = None
    if webhook_prefix is not None:
        webhook_id = f"{webhook_prefix}{uuid.uuid4()}"
        signup_body["discord_webhook"] = (
            f"{_WEBHOOK_CAPTURE_INTERNAL}/hooks/{webhook_id}"
        )

    resp = await http.post("/auth/signup", json=signup_body)
    assert resp.status_code == 201, resp.text
    auth = {"Authorization": f"Bearer {resp.json()['token']}"}

    tok_resp = await http.patch(
        "/me/device-token",
        json={"device_token": device_token, "platform": "ios"},
        headers=auth,
    )
    assert tok_resp.status_code == 204, tok_resp.text

    follow_resp = await http.post(
        "/me/follows",
        json={"player_id": _BATTER_ID, "full_name": _BATTER_NAME},
        headers=auth,
    )
    assert follow_resp.status_code == 201, follow_resp.text

    user_id = await db.fetchval("SELECT user_id FROM users WHERE email = $1", email)
    return int(user_id), webhook_id, device_token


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
# Class 1: Single-pass APNs outcomes & idempotency (REQ-APNS-1..7)
# ---------------------------------------------------------------------------


@dataclass(frozen=True)
class _APNsSinglePassSnapshot:
    before_ts: int
    app_caps_pass1: list[dict]
    app_logs: list[dict]
    dual_discord_pass1: list[dict]
    dual_apns_pass1: list[dict]
    dual_logs: list[dict]
    gone_caps_pass1: list[dict]
    gone_user: dict
    gone_log_count: int
    wrong_caps_pass1: list[dict]
    wrong_user: dict
    wrong_log_count: int
    exp_caps_pass1: list[dict]
    exp_logs: list[dict]
    pending_pass1: int
    counts_after_pass2: dict[str, int]
    pending_pass2: int


async def _collect_apns_single_pass(worker_shell) -> _APNsSinglePassSnapshot:
    mlb_stub = MlbStubClient(MLB_STUB_BASE_URL)
    webhook_capture = WebhookCaptureClient(WEBHOOK_CAPTURE_BASE_URL)
    db = await asyncpg.connect(POSTGRES_DSN)
    redis_client = aioredis.from_url(REDIS_URL, decode_responses=True)
    try:
        mlb_stub.reset()
        webhook_capture.reset()

        async with httpx.AsyncClient(base_url=API_BASE_URL) as http:
            app_uid, _, app_tok = await _create_follower(
                http, db, device_token=f"ok{uuid.uuid4().hex}"
            )
            dual_uid, dual_wh, dual_tok = await _create_follower(
                http, db, device_token=f"dual{uuid.uuid4().hex}", webhook_prefix="ok-"
            )
            gone_uid, _, gone_tok = await _create_follower(
                http, db, device_token=f"gone{uuid.uuid4().hex}"
            )
            wrong_uid, _, wrong_tok = await _create_follower(
                http, db, device_token=f"wrongtopic{uuid.uuid4().hex}"
            )
            exp_uid, _, exp_tok = await _create_follower(
                http, db, device_token=f"expired{uuid.uuid4().hex}"
            )
        assert dual_wh is not None

        _configure_live_game(mlb_stub)
        before_ts = int(time.time())

        _run_worker_shell(worker_shell, "poll-once")
        _run_worker_shell(worker_shell, "fanout-once")
        _run_worker_shell(worker_shell, "delivery-once")

        app_caps_pass1 = webhook_capture.get_captured(device_token=app_tok)
        app_logs = [
            dict(r)
            for r in await db.fetch(
                "SELECT status, discord_sent, apns_sent FROM notification_log WHERE user_id = $1",
                app_uid,
            )
        ]
        dual_discord_pass1 = webhook_capture.get_captured(webhook_id=dual_wh)
        dual_apns_pass1 = webhook_capture.get_captured(device_token=dual_tok)
        dual_logs = [
            dict(r)
            for r in await db.fetch(
                "SELECT status, discord_sent, apns_sent FROM notification_log WHERE user_id = $1",
                dual_uid,
            )
        ]
        gone_caps_pass1 = webhook_capture.get_captured(device_token=gone_tok)
        gone_user = dict(
            await db.fetchrow(
                "SELECT device_token, device_platform FROM users WHERE user_id = $1",
                gone_uid,
            )
        )
        gone_log_count = int(
            await db.fetchval(
                "SELECT COUNT(*) FROM notification_log WHERE user_id = $1", gone_uid
            )
        )
        wrong_caps_pass1 = webhook_capture.get_captured(device_token=wrong_tok)
        wrong_user = dict(
            await db.fetchrow(
                "SELECT device_token, device_platform FROM users WHERE user_id = $1",
                wrong_uid,
            )
        )
        wrong_log_count = int(
            await db.fetchval(
                "SELECT COUNT(*) FROM notification_log WHERE user_id = $1", wrong_uid
            )
        )
        exp_caps_pass1 = webhook_capture.get_captured(device_token=exp_tok)
        exp_logs = [
            dict(r)
            for r in await db.fetch(
                "SELECT status, apns_sent FROM notification_log WHERE user_id = $1",
                exp_uid,
            )
        ]
        pending_pass1 = await _pending_count(redis_client)

        # Second pipeline pass verifies idempotency and no retries on cleared tokens.
        _run_worker_shell(worker_shell, "poll-once")
        _run_worker_shell(worker_shell, "fanout-once")
        _run_worker_shell(worker_shell, "delivery-once")

        counts_after_pass2 = {
            "app": len(webhook_capture.get_captured(device_token=app_tok)),
            "dual_discord": len(webhook_capture.get_captured(webhook_id=dual_wh)),
            "dual_apns": len(webhook_capture.get_captured(device_token=dual_tok)),
            "gone": len(webhook_capture.get_captured(device_token=gone_tok)),
            "wrong": len(webhook_capture.get_captured(device_token=wrong_tok)),
            "exp": len(webhook_capture.get_captured(device_token=exp_tok)),
        }
        pending_pass2 = await _pending_count(redis_client)

        return _APNsSinglePassSnapshot(
            before_ts=before_ts,
            app_caps_pass1=app_caps_pass1,
            app_logs=app_logs,
            dual_discord_pass1=dual_discord_pass1,
            dual_apns_pass1=dual_apns_pass1,
            dual_logs=dual_logs,
            gone_caps_pass1=gone_caps_pass1,
            gone_user=gone_user,
            gone_log_count=gone_log_count,
            wrong_caps_pass1=wrong_caps_pass1,
            wrong_user=wrong_user,
            wrong_log_count=wrong_log_count,
            exp_caps_pass1=exp_caps_pass1,
            exp_logs=exp_logs,
            pending_pass1=pending_pass1,
            counts_after_pass2=counts_after_pass2,
            pending_pass2=pending_pass2,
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
def apns_single_pass(stack, worker_shell) -> _APNsSinglePassSnapshot:
    return asyncio.run(_collect_apns_single_pass(worker_shell))


class TestAPNsSinglePassContracts:
    """Independent per-requirement assertions backed by one shared APNs pass."""

    def test_app_only_user_receives_apns_push(
        self, apns_single_pass: _APNsSinglePassSnapshot
    ):
        """REQ-APNS-1: App-only user gets APNs push with alert body, headers,
        bearer JWT, and 1 notification_log row."""
        s = apns_single_pass
        assert len(s.app_caps_pass1) == 1
        assert s.app_caps_pass1[0]["status"] == 200
        body_text = s.app_caps_pass1[0]["body"]["aps"]["alert"]["body"]
        assert "AT BAT" in body_text
        assert _BATTER_NAME in body_text

        hdrs = s.app_caps_pass1[0]["headers"]
        assert hdrs["apns-topic"] == _APNS_TOPIC
        assert hdrs["apns-push-type"] == "alert"
        auth_hdr = hdrs["authorization"]
        assert auth_hdr.startswith("bearer ")
        jwt_parts = auth_hdr.removeprefix("bearer ").split(".")
        assert len(jwt_parts) == 3 and all(jwt_parts)

        assert len(s.app_logs) == 1
        assert s.app_logs[0] == {
            "status": "sent",
            "discord_sent": False,
            "apns_sent": True,
        }

    def test_apns_headers_include_expiration_and_collapse_id(
        self, apns_single_pass: _APNsSinglePassSnapshot
    ):
        """REQ-APNS-2: APNs push sets per-game/player collapse-id and future expiration."""
        s = apns_single_pass
        assert len(s.app_caps_pass1) == 1
        hdrs = s.app_caps_pass1[0]["headers"]
        assert hdrs["apns-collapse-id"] == f"{_GAME_PK}-{_BATTER_ID}"
        assert int(hdrs["apns-expiration"]) > s.before_ts + 60

    def test_apns_delivery_is_idempotent(
        self, apns_single_pass: _APNsSinglePassSnapshot
    ):
        """REQ-APNS-3: Second pipeline pass sends no duplicate APNs/Discord alerts."""
        s = apns_single_pass
        assert s.counts_after_pass2 == {
            "app": 1,
            "dual_discord": 1,
            "dual_apns": 1,
            "gone": 1,
            "wrong": 1,
            "exp": 2,
        }
        assert s.pending_pass2 == 0

    def test_dual_channel_user_gets_both_with_one_log_row(
        self, apns_single_pass: _APNsSinglePassSnapshot
    ):
        """REQ-APNS-4: Dual-channel user receives 1 Discord + 1 APNs with 1 log row."""
        s = apns_single_pass
        assert len(s.dual_discord_pass1) == 1
        assert s.dual_discord_pass1[0]["status"] == 200
        assert _BATTER_NAME in s.dual_discord_pass1[0]["body"]["embeds"][0]["title"]
        assert len(s.dual_apns_pass1) == 1
        assert s.dual_apns_pass1[0]["status"] == 200
        assert _BATTER_NAME in s.dual_apns_pass1[0]["body"]["aps"]["alert"]["body"]

        assert len(s.dual_logs) == 1
        assert s.dual_logs[0] == {
            "status": "sent",
            "discord_sent": True,
            "apns_sent": True,
        }

    def test_unregistered_410_clears_token_and_acks(
        self, apns_single_pass: _APNsSinglePassSnapshot
    ):
        """REQ-APNS-5: 410 Unregistered clears token/platform, ACKs, never retries."""
        s = apns_single_pass
        assert [c["status"] for c in s.gone_caps_pass1] == [410]
        assert s.gone_user == {"device_token": None, "device_platform": None}
        assert s.gone_log_count == 0
        assert s.pending_pass1 == 0
        assert s.counts_after_pass2["gone"] == 1

    def test_wrong_topic_400_clears_token_and_acks(
        self, apns_single_pass: _APNsSinglePassSnapshot
    ):
        """REQ-APNS-6: 400 DeviceTokenNotForTopic clears token/platform, ACKs, never retries."""
        s = apns_single_pass
        assert [c["status"] for c in s.wrong_caps_pass1] == [400]
        assert s.wrong_user == {"device_token": None, "device_platform": None}
        assert s.wrong_log_count == 0
        assert s.pending_pass1 == 0
        assert s.counts_after_pass2["wrong"] == 1

    def test_expired_provider_token_403_retries_inline(
        self, apns_single_pass: _APNsSinglePassSnapshot
    ):
        """REQ-APNS-7: 403 ExpiredProviderToken retries immediately within same pass."""
        s = apns_single_pass
        assert [c["status"] for c in s.exp_caps_pass1] == [403, 200]
        assert s.exp_logs == [{"status": "sent", "apns_sent": True}]
        assert s.pending_pass1 == 0


# ---------------------------------------------------------------------------
# Class 2: Dual-channel partial failure PEL reclaim (REQ-APNS-8 & REQ-APNS-9)
# ---------------------------------------------------------------------------


@dataclass(frozen=True)
class _DualChannelPartialSnapshot:
    a_partial_row: dict
    b_partial_row: dict
    pending_after_pass1: int
    a_discord_final: list[dict]
    a_apns_final: list[dict]
    a_logs_final: list[dict]
    b_apns_final: list[dict]
    b_discord_final: list[dict]
    b_logs_final: list[dict]
    pending_final: int


async def _collect_dual_channel_partial(worker_shell) -> _DualChannelPartialSnapshot:
    mlb_stub = MlbStubClient(MLB_STUB_BASE_URL)
    webhook_capture = WebhookCaptureClient(WEBHOOK_CAPTURE_BASE_URL)
    db = await asyncpg.connect(POSTGRES_DSN)
    redis_client = aioredis.from_url(REDIS_URL, decode_responses=True)
    try:
        mlb_stub.reset()
        webhook_capture.reset()

        async with httpx.AsyncClient(base_url=API_BASE_URL) as http:
            uid_a, wh_a, tok_a = await _create_follower(
                http, db, device_token=f"flaky{uuid.uuid4().hex}", webhook_prefix="ok-"
            )
            uid_b, wh_b, tok_b = await _create_follower(
                http, db, device_token=f"ok{uuid.uuid4().hex}", webhook_prefix="flaky-"
            )
        assert wh_a is not None and wh_b is not None

        _configure_live_game(mlb_stub)
        _run_worker_shell(worker_shell, "poll-once")
        _run_worker_shell(worker_shell, "fanout-once")
        _run_worker_shell(worker_shell, "delivery-once")

        a_partial_row = dict(
            await db.fetchrow(
                "SELECT status, discord_sent, apns_sent FROM notification_log WHERE user_id = $1",
                uid_a,
            )
        )
        b_partial_row = dict(
            await db.fetchrow(
                "SELECT status, discord_sent, apns_sent FROM notification_log WHERE user_id = $1",
                uid_b,
            )
        )
        pending_after_pass1 = await _pending_count(redis_client)

        pid = worker_shell.start(
            "run-delivery",
            env={"PEL_MIN_IDLE_MS": "30", "PEL_RECLAIM_INTERVAL_MS": "30"},
        )
        try:

            async def _reclaimed_and_acked() -> bool:
                return (
                    len(webhook_capture.get_captured(device_token=tok_a)) >= 2
                    and len(webhook_capture.get_captured(webhook_id=wh_b)) >= 2
                    and await _pending_count(redis_client) == 0
                )

            await _wait_until(_reclaimed_and_acked)
        finally:
            worker_shell.stop(pid)

        return _DualChannelPartialSnapshot(
            a_partial_row=a_partial_row,
            b_partial_row=b_partial_row,
            pending_after_pass1=pending_after_pass1,
            a_discord_final=webhook_capture.get_captured(webhook_id=wh_a),
            a_apns_final=webhook_capture.get_captured(device_token=tok_a),
            a_logs_final=[
                dict(r)
                for r in await db.fetch(
                    "SELECT status, discord_sent, apns_sent FROM notification_log WHERE user_id = $1",
                    uid_a,
                )
            ],
            b_apns_final=webhook_capture.get_captured(device_token=tok_b),
            b_discord_final=webhook_capture.get_captured(webhook_id=wh_b),
            b_logs_final=[
                dict(r)
                for r in await db.fetch(
                    "SELECT status, discord_sent, apns_sent FROM notification_log WHERE user_id = $1",
                    uid_b,
                )
            ],
            pending_final=await _pending_count(redis_client),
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
def dual_channel_partial(stack, worker_shell) -> _DualChannelPartialSnapshot:
    return asyncio.run(_collect_dual_channel_partial(worker_shell))


class TestAPNsDualChannelPartialFailure:
    """Independent assertions for both partial-failure retry directions."""

    def test_flaky_apns_retries_without_duplicating_discord(
        self, dual_channel_partial: _DualChannelPartialSnapshot
    ):
        """REQ-APNS-8: Discord 200 + APNs 503 persists partial state and retries only APNs."""
        s = dual_channel_partial
        assert s.a_partial_row == {
            "status": "partial",
            "discord_sent": True,
            "apns_sent": False,
        }
        assert s.pending_after_pass1 == 2
        assert [c["status"] for c in s.a_discord_final] == [200]
        assert [c["status"] for c in s.a_apns_final] == [503, 200]
        assert s.a_logs_final == [
            {"status": "sent", "discord_sent": True, "apns_sent": True}
        ]
        assert s.pending_final == 0

    def test_flaky_discord_retries_without_duplicating_apns(
        self, dual_channel_partial: _DualChannelPartialSnapshot
    ):
        """REQ-APNS-9: APNs 200 + Discord 500 persists partial state and retries only Discord."""
        s = dual_channel_partial
        assert s.b_partial_row == {
            "status": "partial",
            "discord_sent": False,
            "apns_sent": True,
        }
        assert s.pending_after_pass1 == 2
        assert [c["status"] for c in s.b_apns_final] == [200]
        assert [c["status"] for c in s.b_discord_final] == [500, 200]
        assert s.b_logs_final == [
            {"status": "sent", "discord_sent": True, "apns_sent": True}
        ]
        assert s.pending_final == 0
