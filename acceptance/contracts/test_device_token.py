"""Device token registration contract tests.

Verifies PATCH /me/device-token stores/clears the mobile push token, and that
app-signup users (no Discord webhook) do not disrupt webhook fanout for
Discord users following the same player.

No atbatwatch imports.
"""

import uuid

_GAME_PK = 823475
_SCHEDULE_PATH = "schedule/schedule_823475_live.json"
_LIVE_FEED_PATH = "live_feed/in_progress_game_823475.json"

# Known values from in_progress_game_823475.json
_BATTER_ID = 669016
_BATTER_NAME = "Brandon Marsh"

# A syntactically plausible APNs token (64 hex chars)
_TOKEN = "ab" * 32


async def _signup_app_user(http) -> tuple[str, dict]:
    """Sign up without a Discord webhook (mobile app flow). Returns (email, auth headers)."""
    email = f"device-{uuid.uuid4()}@example.com"
    resp = await http.post(
        "/auth/signup", json={"email": email, "password": "testpass123"}
    )
    assert resp.status_code == 201, f"signup failed: {resp.text}"
    return email, {"Authorization": f"Bearer {resp.json()['token']}"}


# ---------------------------------------------------------------------------
# PATCH /me/device-token contract
# ---------------------------------------------------------------------------


async def test_patch_device_token_stores_token(http, db):
    """PATCH /me/device-token persists token and platform on the user row."""
    email, auth = await _signup_app_user(http)

    resp = await http.patch(
        "/me/device-token",
        json={"device_token": _TOKEN, "platform": "ios"},
        headers=auth,
    )
    assert resp.status_code == 204

    row = await db.fetchrow(
        "SELECT device_token, device_platform FROM users WHERE email = $1", email
    )
    assert row["device_token"] == _TOKEN
    assert row["device_platform"] == "ios"


async def test_patch_device_token_platform_defaults_to_ios(http, db):
    """Omitting platform defaults to ios."""
    email, auth = await _signup_app_user(http)

    resp = await http.patch(
        "/me/device-token", json={"device_token": _TOKEN}, headers=auth
    )
    assert resp.status_code == 204

    row = await db.fetchrow("SELECT device_platform FROM users WHERE email = $1", email)
    assert row["device_platform"] == "ios"


async def test_patch_empty_device_token_clears_registration(http, db):
    """An empty device_token clears both token and platform."""
    email, auth = await _signup_app_user(http)

    await http.patch(
        "/me/device-token",
        json={"device_token": _TOKEN, "platform": "ios"},
        headers=auth,
    )
    resp = await http.patch("/me/device-token", json={"device_token": ""}, headers=auth)
    assert resp.status_code == 204

    row = await db.fetchrow(
        "SELECT device_token, device_platform FROM users WHERE email = $1", email
    )
    assert row["device_token"] is None
    assert row["device_platform"] is None


async def test_patch_device_token_rejects_unknown_platform(http, db):
    """Unknown platform values are rejected with 422."""
    _, auth = await _signup_app_user(http)

    resp = await http.patch(
        "/me/device-token",
        json={"device_token": _TOKEN, "platform": "blackberry"},
        headers=auth,
    )
    assert resp.status_code == 422


async def test_patch_device_token_requires_auth(http, db):
    """PATCH without a token is rejected."""
    resp = await http.patch(
        "/me/device-token", json={"device_token": _TOKEN, "platform": "ios"}
    )
    assert resp.status_code in (401, 403)


# ---------------------------------------------------------------------------
# Fanout regression: webhook-less app users must not poison the pipeline
# ---------------------------------------------------------------------------


async def test_webhookless_follower_does_not_block_discord_delivery(
    mlb_stub, redis_client, webhook_capture, db, http, run_worker
):
    """A no-webhook app user following the batter must not prevent a Discord
    follower of the same player from receiving their notification.

    Regression: fanout scanned NULL notification_target_id into a non-nullable
    string, erroring out the whole follower query and dropping the transition
    for everyone.
    """
    from acceptance.conftest import _WEBHOOK_CAPTURE_INTERNAL

    # Discord user follows the batter.
    webhook_id = str(uuid.uuid4())
    resp = await http.post(
        "/auth/signup",
        json={
            "email": f"discord-{uuid.uuid4()}@example.com",
            "password": "testpass123",
            "discord_webhook": f"{_WEBHOOK_CAPTURE_INTERNAL}/hooks/{webhook_id}",
        },
    )
    assert resp.status_code == 201
    discord_auth = {"Authorization": f"Bearer {resp.json()['token']}"}
    follow_resp = await http.post(
        "/me/follows",
        json={"player_id": _BATTER_ID, "full_name": _BATTER_NAME},
        headers=discord_auth,
    )
    assert follow_resp.status_code == 201

    # App user (no webhook, registered device token) follows the same batter.
    _, app_auth = await _signup_app_user(http)
    await http.patch(
        "/me/device-token",
        json={"device_token": _TOKEN, "platform": "ios"},
        headers=app_auth,
    )
    follow_resp = await http.post(
        "/me/follows",
        json={"player_id": _BATTER_ID, "full_name": _BATTER_NAME},
        headers=app_auth,
    )
    assert follow_resp.status_code == 201

    mlb_stub.configure(
        schedule_path=_SCHEDULE_PATH,
        game_pk=_GAME_PK,
        live_feed_path=_LIVE_FEED_PATH,
    )

    run_worker("poller", "poll-once")
    run_worker("fanout", "fanout-once")
    run_worker("delivery", "delivery-once")

    # The Discord follower still gets exactly one notification.
    captured = webhook_capture.get_captured(webhook_id=webhook_id)
    assert len(captured) == 1
    assert "AT BAT" in captured[0]["body"]["embeds"][0]["title"]


async def test_device_token_transfers_cleanly_when_second_user_logs_in_on_same_device(
    mlb_stub, redis_client, webhook_capture, db, http, run_worker
):
    """When User B registers a device token previously owned by User A, the
    token moves atomically to User B so the shared phone only receives User B's
    alerts and never leaks User A's follows."""
    shared_token = uuid.uuid4().hex + uuid.uuid4().hex

    email_a, auth_a = await _signup_app_user(http)
    assert (
        await http.patch(
            "/me/device-token",
            json={"device_token": shared_token, "platform": "ios"},
            headers=auth_a,
        )
    ).status_code == 204
    assert (
        await http.post(
            "/me/follows",
            json={"player_id": _BATTER_ID, "full_name": _BATTER_NAME},
            headers=auth_a,
        )
    ).status_code == 201

    email_b, auth_b = await _signup_app_user(http)
    assert (
        await http.patch(
            "/me/device-token",
            json={"device_token": shared_token, "platform": "ios"},
            headers=auth_b,
        )
    ).status_code == 204
    assert (
        await http.post(
            "/me/follows",
            json={"player_id": 664761, "full_name": "Alec Bohm"},
            headers=auth_b,
        )
    ).status_code == 201

    row_a = await db.fetchrow(
        "SELECT device_token, device_platform FROM users WHERE email = $1", email_a
    )
    row_b = await db.fetchrow(
        "SELECT device_token, device_platform FROM users WHERE email = $1", email_b
    )
    assert row_a["device_token"] is None
    assert row_a["device_platform"] is None
    assert row_b["device_token"] == shared_token
    assert row_b["device_platform"] == "ios"

    mlb_stub.configure(
        schedule_path=_SCHEDULE_PATH,
        game_pk=_GAME_PK,
        live_feed_path=_LIVE_FEED_PATH,
    )
    run_worker("poller", "poll-once")
    run_worker("fanout", "fanout-once")
    run_worker("delivery", "delivery-once")

    captured = webhook_capture.get_captured(device_token=shared_token)
    assert len(captured) == 1
    body = captured[0]["body"]["aps"]["alert"]["body"]
    assert "ON DECK: Alec Bohm" in body
    assert _BATTER_NAME not in body
