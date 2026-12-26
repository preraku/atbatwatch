"""Account management, test notifications, rate limiting, and search cache workflows.

Exercises user-facing HTTP journeys without importing application code.
"""

import json
import uuid

from acceptance.conftest import _WEBHOOK_CAPTURE_INTERNAL


async def _signup(
    http,
    password: str = "initialpass123",
    discord_webhook: str | None = None,
) -> tuple[str, str, dict]:
    email = f"acct-{uuid.uuid4()}@example.com"
    payload: dict = {"email": email, "password": password}
    if discord_webhook is not None:
        payload["discord_webhook"] = discord_webhook
    resp = await http.post("/auth/signup", json=payload)
    assert resp.status_code == 201, f"signup failed: {resp.text}"
    token = resp.json()["token"]
    return email, token, {"Authorization": f"Bearer {token}"}


async def test_webhook_lifecycle_and_test_notification(http, db, webhook_capture):
    """iOS/webhook-less signup -> GET /me -> 400 on test alert -> add Discord
    webhook -> send test notification -> update webhook -> clear webhook."""
    email, _, auth = await _signup(http)

    me0 = await http.get("/me", headers=auth)
    assert me0.status_code == 200
    assert me0.json() == {
        "email": email,
        "discord_webhook": None,
        "has_discord": False,
        "has_push": False,
        "device_platform": None,
    }

    t0 = await http.post("/me/test-notification", headers=auth)
    assert t0.status_code == 400

    # Empty PATCH is rejected.
    bad_patch = await http.patch("/me", json={}, headers=auth)
    assert bad_patch.status_code == 422

    # Invalid webhook URL is rejected.
    ssrf_patch = await http.patch(
        "/me", json={"discord_webhook": "http://169.254.169.254/"}, headers=auth
    )
    assert ssrf_patch.status_code == 422

    # Set webhook and verify test alert delivery.
    wh1 = str(uuid.uuid4())
    url1 = f"{_WEBHOOK_CAPTURE_INTERNAL}/hooks/{wh1}"
    p1 = await http.patch("/me", json={"discord_webhook": url1}, headers=auth)
    assert p1.status_code == 200
    assert p1.json()["has_discord"] is True
    assert p1.json()["discord_webhook"] == url1

    t1 = await http.post("/me/test-notification", headers=auth)
    assert t1.status_code == 200
    assert t1.json()["delivered"] is True
    assert t1.json()["channels"]["discord"]["ok"] is True
    captured = webhook_capture.get_captured(webhook_id=wh1)
    assert len(captured) == 1
    assert "TEST ALERT" in captured[0]["body"]["embeds"][0]["title"]

    # Update webhook to a second destination.
    wh2 = str(uuid.uuid4())
    url2 = f"{_WEBHOOK_CAPTURE_INTERNAL}/hooks/{wh2}"
    p2 = await http.patch("/me", json={"discord_webhook": url2}, headers=auth)
    assert p2.status_code == 200
    assert p2.json()["discord_webhook"] == url2

    t2 = await http.post("/me/test-notification", headers=auth)
    assert t2.status_code == 200
    assert len(webhook_capture.get_captured(webhook_id=wh2)) == 1

    # Clear webhook.
    p3 = await http.patch("/me", json={"discord_webhook": None}, headers=auth)
    assert p3.status_code == 200
    assert p3.json()["has_discord"] is False
    assert p3.json()["discord_webhook"] is None


async def test_apns_test_notification(http, db, webhook_capture):
    """A user with a registered iOS device token can send a test APNs push."""
    _, _, auth = await _signup(http)
    device_token = uuid.uuid4().hex + uuid.uuid4().hex
    reg = await http.patch(
        "/me/device-token",
        json={"device_token": device_token, "platform": "ios"},
        headers=auth,
    )
    assert reg.status_code == 204

    me = await http.get("/me", headers=auth)
    assert me.status_code == 200
    assert me.json()["has_push"] is True
    assert me.json()["device_platform"] == "ios"

    resp = await http.post("/me/test-notification", headers=auth)
    assert resp.status_code == 200
    assert resp.json()["delivered"] is True
    assert resp.json()["channels"]["apns"]["ok"] is True

    captured = webhook_capture.get_captured(device_token=device_token)
    assert len(captured) == 1
    assert "TEST ALERT" in captured[0]["body"]["aps"]["alert"]["body"]


async def test_password_change_invalidates_old_jwt_and_rotates_token(http, db):
    """Changing password revokes existing JWTs immediately, rejects the old
    password, and allows login with the new password."""
    email, old_token, old_auth = await _signup(http, password="oldpassword123")

    bad_curr = await http.patch(
        "/me/password",
        json={"current_password": "wrong", "new_password": "newpassword456"},
        headers=old_auth,
    )
    assert bad_curr.status_code == 401

    too_short = await http.patch(
        "/me/password",
        json={"current_password": "oldpassword123", "new_password": "short"},
        headers=old_auth,
    )
    assert too_short.status_code == 422

    changed = await http.patch(
        "/me/password",
        json={"current_password": "oldpassword123", "new_password": "newpassword456"},
        headers=old_auth,
    )
    assert changed.status_code == 200
    new_token = changed.json()["token"]
    assert new_token != old_token

    # Old JWT is immediately revoked.
    stale_me = await http.get("/me", headers=old_auth)
    assert stale_me.status_code == 401

    # New JWT works.
    new_me = await http.get("/me", headers={"Authorization": f"Bearer {new_token}"})
    assert new_me.status_code == 200
    assert new_me.json()["email"] == email

    # Old password rejected; new password accepted.
    old_login = await http.post(
        "/auth/login", json={"email": email, "password": "oldpassword123"}
    )
    assert old_login.status_code == 401

    new_login = await http.post(
        "/auth/login", json={"email": email, "password": "newpassword456"}
    )
    assert new_login.status_code == 200


async def test_delete_account_cascades_and_revokes_token(http, db):
    """DELETE /me requires the current password, deletes user + follows +
    notification_log rows atomically, and invalidates the JWT."""
    email, _, auth = await _signup(http, password="deletepass123")
    await http.post(
        "/me/follows",
        json={"player_id": 669016, "full_name": "Brandon Marsh"},
        headers=auth,
    )
    user_id = await db.fetchval("SELECT user_id FROM users WHERE email = $1", email)
    await db.execute(
        "INSERT INTO notification_log (event_id, user_id, player_id, state, status) "
        "VALUES ($1, $2, 669016, 'at_bat', 'sent')",
        str(uuid.uuid4()),
        user_id,
    )

    bad_del = await http.request(
        "DELETE", "/me", json={"password": "wrong"}, headers=auth
    )
    assert bad_del.status_code == 401

    ok_del = await http.request(
        "DELETE", "/me", json={"password": "deletepass123"}, headers=auth
    )
    assert ok_del.status_code == 204

    assert (
        await db.fetchval("SELECT COUNT(*) FROM users WHERE user_id = $1", user_id) == 0
    )
    assert (
        await db.fetchval("SELECT COUNT(*) FROM follows WHERE user_id = $1", user_id)
        == 0
    )
    assert (
        await db.fetchval(
            "SELECT COUNT(*) FROM notification_log WHERE user_id = $1", user_id
        )
        == 0
    )
    assert (await http.get("/me", headers=auth)).status_code == 401


async def test_login_rate_limiting_isolates_targeted_email(http, db):
    """Repeated failed logins for one email return 429 with Retry-After while
    another email can still log in normally."""
    target_email, _, _ = await _signup(http, password="correctpassword")
    other_email, _, _ = await _signup(http, password="otherpassword")

    saw_429 = False
    for _ in range(15):
        resp = await http.post(
            "/auth/login", json={"email": target_email, "password": "wrong"}
        )
        if resp.status_code == 429:
            assert int(resp.headers.get("retry-after", "0")) >= 1
            saw_429 = True
            break
        assert resp.status_code == 401

    assert saw_429, "Expected HTTP 429 after repeated failed logins for same email"

    other_login = await http.post(
        "/auth/login", json={"email": other_email, "password": "otherpassword"}
    )
    assert other_login.status_code == 200


async def test_player_search_prefix_refinement_reuses_person_cache(http, db, mlb_stub):
    """Refining a search query reuses cached player details without re-calling
    /api/v1/people for players already fetched."""
    _, _, auth = await _signup(http)
    uid = uuid.uuid4().hex[:6]

    search_payload = {
        "people": [{"id": 671277, "fullName": "Luis Garcia Jr.", "active": True}]
    }
    batch_payload = {
        "people": [
            {
                "id": 671277,
                "fullName": "Luis Garcia Jr.",
                "currentTeam": {"id": 120, "name": "Washington Nationals"},
                "primaryPosition": {"abbreviation": "2B"},
            }
        ]
    }
    mlb_stub.configure(
        people_search_json=json.dumps(search_payload),
        people_batch_json=json.dumps(batch_payload),
    )

    r1 = await http.get("/players/search", params={"q": f"Gar{uid}"}, headers=auth)
    r2 = await http.get("/players/search", params={"q": f"Garcia{uid}"}, headers=auth)
    assert r1.status_code == 200
    assert r2.status_code == 200
    assert [p["player_id"] for p in r2.json()["players"]] == [671277]

    stats = mlb_stub.stats()
    assert stats["people_search"] == 2
    assert stats["people_batch"] == 1, (
        f"Expected cached player details on prefix refinement, got {stats['people_batch']} batch calls"
    )


async def test_add_follow_returns_canonical_player_name(http, db):
    """POST /me/follows returns the canonical stored full_name rather than
    echoing a spoofed name submitted by a second user."""
    _, _, auth_a = await _signup(http)
    _, _, auth_b = await _signup(http)

    r_a = await http.post(
        "/me/follows",
        json={"player_id": 669016, "full_name": "Brandon Marsh"},
        headers=auth_a,
    )
    assert r_a.status_code == 201
    assert r_a.json()["full_name"] == "Brandon Marsh"

    r_b = await http.post(
        "/me/follows",
        json={"player_id": 669016, "full_name": "Spoofed Name"},
        headers=auth_b,
    )
    assert r_b.status_code == 201
    assert r_b.json()["full_name"] == "Brandon Marsh"


async def test_cors_preflight_sets_max_age(http):
    """OPTIONS preflight for an allowed origin caches via Access-Control-Max-Age."""
    resp = await http.options(
        "/me/follows",
        headers={
            "Origin": "http://localhost:8001",
            "Access-Control-Request-Method": "GET",
            "Access-Control-Request-Headers": "Authorization, Content-Type",
        },
    )
    assert resp.status_code == 204
    assert resp.headers.get("access-control-allow-origin") == "http://localhost:8001"
    assert resp.headers.get("access-control-max-age") == "86400"
