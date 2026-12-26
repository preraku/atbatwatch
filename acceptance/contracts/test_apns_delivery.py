"""APNs push delivery contract tests.

The delivery worker in the acceptance stack points APNS_BASE_URL at the
webhook-capture stub, which records POSTs to /3/device/{token} and returns
410 Unregistered for tokens starting with "gone".

No atbatwatch imports.
"""

import uuid

_GAME_PK = 823475
_SCHEDULE_PATH = "schedule/schedule_823475_live.json"
_LIVE_FEED_PATH = "live_feed/in_progress_game_823475.json"

# Known values from in_progress_game_823475.json
_BATTER_ID = 669016
_BATTER_NAME = "Brandon Marsh"

_APNS_TOPIC = "com.prerak.upadhyaya.AtBatWatch"


def _configure_stub(mlb_stub):
    mlb_stub.configure(
        schedule_path=_SCHEDULE_PATH,
        game_pk=_GAME_PK,
        live_feed_path=_LIVE_FEED_PATH,
    )


def _run_pipeline(run_worker):
    run_worker("poller", "poll-once")
    run_worker("fanout", "fanout-once")
    run_worker("delivery", "delivery-once")


async def _signup(http, discord_webhook: str | None = None) -> tuple[str, dict]:
    """Returns (email, auth headers)."""
    email = f"apns-{uuid.uuid4()}@example.com"
    payload: dict = {"email": email, "password": "pass"}
    if discord_webhook:
        payload["discord_webhook"] = discord_webhook
    resp = await http.post("/auth/signup", json=payload)
    assert resp.status_code == 201, f"signup failed: {resp.text}"
    return email, {"Authorization": f"Bearer {resp.json()['token']}"}


async def _register_and_follow(http, auth: dict, device_token: str):
    resp = await http.patch(
        "/me/device-token",
        json={"device_token": device_token, "platform": "ios"},
        headers=auth,
    )
    assert resp.status_code == 204
    resp = await http.post(
        "/me/follows",
        json={"player_id": _BATTER_ID, "full_name": _BATTER_NAME},
        headers=auth,
    )
    assert resp.status_code == 201


async def test_app_only_user_receives_apns_push(
    mlb_stub, redis_client, webhook_capture, db, http, run_worker
):
    """A user with only a device token (no Discord webhook) gets an APNs push
    with the notification text, correct topic, and a bearer-auth header."""
    token = uuid.uuid4().hex + uuid.uuid4().hex  # 64 hex chars
    email, auth = await _signup(http)
    await _register_and_follow(http, auth, token)
    _configure_stub(mlb_stub)

    _run_pipeline(run_worker)

    captured = webhook_capture.get_captured(device_token=token)
    assert len(captured) == 1
    push = captured[0]
    assert "AT BAT" in push["body"]["aps"]["alert"]["body"]
    assert _BATTER_NAME in push["body"]["aps"]["alert"]["body"]
    assert push["headers"]["apns-topic"] == _APNS_TOPIC
    assert push["headers"]["apns-push-type"] == "alert"
    assert push["headers"]["authorization"].startswith("bearer ")

    # Delivery is recorded in the idempotency log.
    row = await db.fetchrow(
        """SELECT count(*) AS n FROM notification_log nl
           JOIN users u ON u.user_id = nl.user_id WHERE u.email = $1""",
        email,
    )
    assert row["n"] == 1


async def test_apns_delivery_is_idempotent(
    mlb_stub, redis_client, webhook_capture, db, http, run_worker
):
    """A second pipeline run does not re-send the push."""
    token = uuid.uuid4().hex + uuid.uuid4().hex
    _, auth = await _signup(http)
    await _register_and_follow(http, auth, token)
    _configure_stub(mlb_stub)

    _run_pipeline(run_worker)
    _run_pipeline(run_worker)

    assert len(webhook_capture.get_captured(device_token=token)) == 1


async def test_dual_channel_user_gets_webhook_and_push_with_one_log_row(
    mlb_stub, redis_client, webhook_capture, db, http, run_worker
):
    """A user with both a Discord webhook and a device token gets both
    notifications but only one notification_log row."""
    from acceptance.conftest import _WEBHOOK_CAPTURE_INTERNAL

    webhook_id = str(uuid.uuid4())
    token = uuid.uuid4().hex + uuid.uuid4().hex
    email, auth = await _signup(
        http, discord_webhook=f"{_WEBHOOK_CAPTURE_INTERNAL}/hooks/{webhook_id}"
    )
    await _register_and_follow(http, auth, token)
    _configure_stub(mlb_stub)

    _run_pipeline(run_worker)

    assert len(webhook_capture.get_captured(webhook_id=webhook_id)) == 1
    assert len(webhook_capture.get_captured(device_token=token)) == 1

    row = await db.fetchrow(
        """SELECT count(*) AS n FROM notification_log nl
           JOIN users u ON u.user_id = nl.user_id WHERE u.email = $1""",
        email,
    )
    assert row["n"] == 1


async def test_unregistered_token_is_cleared_and_not_retried(
    mlb_stub, redis_client, webhook_capture, db, http, run_worker
):
    """When APNs answers 410 Unregistered, the stored token is cleared and the
    delivery is not retried forever."""
    token = "gone" + uuid.uuid4().hex
    email, auth = await _signup(http)
    await _register_and_follow(http, auth, token)
    _configure_stub(mlb_stub)

    _run_pipeline(run_worker)

    row = await db.fetchrow(
        "SELECT device_token, device_platform FROM users WHERE email = $1", email
    )
    assert row["device_token"] is None
    assert row["device_platform"] is None

    # Message was ACKed despite the failure — a second run sends nothing.
    run_worker("delivery", "delivery-once")
    assert len(webhook_capture.get_captured(device_token=token)) == 1


async def test_expired_provider_token_retries_immediately_within_single_delivery(
    mlb_stub, redis_client, webhook_capture, db, http, run_worker
):
    """When APNs responds 403 ExpiredProviderToken, delivery invalidates the
    cached JWT and retries once immediately in the same delivery pass."""
    token = "expired-" + uuid.uuid4().hex
    email, auth = await _signup(http)
    await _register_and_follow(http, auth, token)
    _configure_stub(mlb_stub)

    _run_pipeline(run_worker)

    captured = webhook_capture.get_captured(device_token=token)
    assert len(captured) == 2
    assert captured[0]["status"] == 403
    assert captured[1]["status"] == 200

    row = await db.fetchrow(
        """SELECT count(*) AS n FROM notification_log nl
           JOIN users u ON u.user_id = nl.user_id
           WHERE u.email = $1 AND nl.status = 'sent'""",
        email,
    )
    assert row["n"] == 1

    pending = await redis_client.xpending("events:deliveries", "delivery-group")
    assert pending["pending"] == 0


async def test_device_token_not_for_topic_is_cleared_and_not_retried(
    mlb_stub, redis_client, webhook_capture, db, http, run_worker
):
    """When APNs returns 400 DeviceTokenNotForTopic, the token is cleared from
    Postgres and the delivery is ACKed instead of retrying forever."""
    token = "wrongtopic-" + uuid.uuid4().hex
    email, auth = await _signup(http)
    await _register_and_follow(http, auth, token)
    _configure_stub(mlb_stub)

    _run_pipeline(run_worker)

    row = await db.fetchrow(
        "SELECT device_token, device_platform FROM users WHERE email = $1", email
    )
    assert row["device_token"] is None
    assert row["device_platform"] is None

    pending = await redis_client.xpending("events:deliveries", "delivery-group")
    assert pending["pending"] == 0

    run_worker("delivery", "delivery-once")
    assert len(webhook_capture.get_captured(device_token=token)) == 1
