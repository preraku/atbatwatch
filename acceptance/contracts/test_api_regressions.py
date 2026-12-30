"""HTTP API regression contract tests.

Covers SSRF webhook validation, player name immutability across follows,
partial PATCH semantics, email normalization, and batched/cached player search.
No atbatwatch imports.
"""

import json
import uuid

import pytest


@pytest.mark.parametrize(
    "bad_url",
    [
        "http://prometheus:9090/-/quit",
        "http://169.254.169.254/latest/meta-data/",
        "http://localhost:8000/docs",
        "http://discord.com/api/webhooks/123/abc",
        "https://discord.com/evil",
    ],
)
async def test_signup_rejects_ssrf_webhook_urls(http, db, bad_url):
    email = f"ssrf-{uuid.uuid4()}@example.com"
    resp = await http.post(
        "/auth/signup",
        json={"email": email, "password": "testpass123", "discord_webhook": bad_url},
    )
    assert resp.status_code == 422, (
        f"Expected 422 for webhook URL {bad_url!r}, got {resp.status_code}: {resp.text}"
    )


async def test_signup_accepts_valid_discord_webhook(http, db):
    email = f"discord-{uuid.uuid4()}@example.com"
    resp = await http.post(
        "/auth/signup",
        json={
            "email": email,
            "password": "testpass123",
            "discord_webhook": "https://discord.com/api/webhooks/123456/abcdef",
        },
    )
    assert resp.status_code == 201, f"Expected 201, got {resp.status_code}: {resp.text}"


async def test_follow_cannot_overwrite_existing_player_name(http, db):
    _, token_a, _ = await _signup_user(http)
    _, token_b, _ = await _signup_user(http)
    auth_a = {"Authorization": f"Bearer {token_a}"}
    auth_b = {"Authorization": f"Bearer {token_b}"}

    r_a = await http.post(
        "/me/follows",
        json={"player_id": 669016, "full_name": "Brandon Marsh"},
        headers=auth_a,
    )
    assert r_a.status_code == 201

    r_b = await http.post(
        "/me/follows",
        json={"player_id": 669016, "full_name": "<img src=x onerror=alert(1)>"},
        headers=auth_b,
    )
    assert r_b.status_code == 201

    get_a = await http.get("/me/follows", headers=auth_a)
    assert get_a.status_code == 200
    follows = get_a.json()["follows"]
    assert len(follows) == 1
    assert follows[0]["full_name"] == "Brandon Marsh"


async def test_partial_patch_preserves_unspecified_pref(http, db):
    _, token, _ = await _signup_user(http)
    auth = {"Authorization": f"Bearer {token}"}

    r_follow = await http.post(
        "/me/follows",
        json={"player_id": 669016, "full_name": "Brandon Marsh"},
        headers=auth,
    )
    assert r_follow.status_code == 201

    # PATCHing only notify_on_deck leaves notify_at_bat=True
    p1 = await http.patch(
        "/me/follows/669016",
        json={"notify_on_deck": False},
        headers=auth,
    )
    assert p1.status_code == 204
    follow1 = (await http.get("/me/follows", headers=auth)).json()["follows"][0]
    assert follow1["notify_at_bat"] is True
    assert follow1["notify_on_deck"] is False

    # PATCHing only notify_at_bat leaves notify_on_deck=False
    p2 = await http.patch(
        "/me/follows/669016",
        json={"notify_at_bat": False},
        headers=auth,
    )
    assert p2.status_code == 204
    follow2 = (await http.get("/me/follows", headers=auth)).json()["follows"][0]
    assert follow2["notify_at_bat"] is False
    assert follow2["notify_on_deck"] is False

    # Empty PATCH payload is rejected
    p3 = await http.patch("/me/follows/669016", json={}, headers=auth)
    assert p3.status_code == 422


async def test_email_case_insensitive_and_trimmed(http, db):
    uid = uuid.uuid4()
    raw_email = f"  MixedCase-{uid}@Example.COM "
    normalized_email = f"mixedcase-{uid}@example.com"

    r_signup = await http.post(
        "/auth/signup",
        json={
            "email": raw_email,
            "password": "testpassword123",
            "discord_webhook": "http://x.invalid/hook",
        },
    )
    assert r_signup.status_code == 201

    r_login = await http.post(
        "/auth/login",
        json={"email": normalized_email, "password": "testpassword123"},
    )
    assert r_login.status_code == 200
    assert "token" in r_login.json()

    r_dup = await http.post(
        "/auth/signup",
        json={
            "email": normalized_email,
            "password": "otherpassword",
            "discord_webhook": "http://x.invalid/hook",
        },
    )
    assert r_dup.status_code == 409


async def test_player_search_batches_lookups_handles_7_digit_ids_and_caches(
    http, db, mlb_stub
):
    _, token, _ = await _signup_user(http)
    auth = {"Authorization": f"Bearer {token}"}

    query = f"TestBatch{uuid.uuid4().hex[:8]}"
    search_payload = {
        "people": [
            {"id": 1234567, "fullName": "Seven Digit Player", "active": True},
            {"id": 660271, "fullName": "Shohei Ohtani", "active": True},
            {"id": 700001, "fullName": "Minor Leaguer", "active": True},
            {"id": 700002, "fullName": "Inactive Player", "active": False},
        ]
    }
    batch_payload = {
        "people": [
            {
                "id": 1234567,
                "fullName": "Seven Digit Player",
                "currentTeam": {"id": 143, "name": "Philadelphia Phillies"},
                "primaryPosition": {"abbreviation": "CF"},
            },
            {
                "id": 660271,
                "fullName": "Shohei Ohtani",
                "currentTeam": {"id": 119, "name": "Los Angeles Dodgers"},
                "primaryPosition": {"abbreviation": "DH"},
            },
            {
                "id": 700001,
                "fullName": "Minor Leaguer",
                "currentTeam": {
                    "id": 500,
                    "name": "Triple-A Team",
                    "parentOrgId": 119,
                },
                "primaryPosition": {"abbreviation": "SS"},
            },
        ]
    }

    mlb_stub.configure(
        people_search_json=json.dumps(search_payload),
        people_batch_json=json.dumps(batch_payload),
    )

    r1 = await http.get("/players/search", params={"q": query}, headers=auth)
    assert r1.status_code == 200
    r2 = await http.get("/players/search", params={"q": query}, headers=auth)
    assert r2.status_code == 200

    for resp in (r1, r2):
        players = resp.json()["players"]
        ids = {p["player_id"] for p in players}
        assert ids == {1234567, 660271}, f"Unexpected players: {players}"

    stats = mlb_stub.stats()
    assert stats["people_search"] == 1, (
        f"Expected 1 people_search call across 2 requests, got {stats['people_search']}"
    )
    assert stats["people_batch"] == 1, (
        f"Expected 1 people_batch call across 2 requests, got {stats['people_batch']}"
    )


async def test_player_search_finds_mlb_star_past_50_minor_leaguers(http, db, mlb_stub):
    """When a common-name search returns >50 minor leaguers ahead of an MLB
    player, search keeps batching instead of truncating at index 50."""
    _, token, _ = await _signup_user(http)
    auth = {"Authorization": f"Bearer {token}"}

    query = f"Garcia{uuid.uuid4().hex[:6]}"
    minor_ids = list(range(800001, 800056))  # 55 minor leaguers
    star_id = 671277

    search_people = [
        {"id": pid, "fullName": f"Minor Player {pid}", "active": True}
        for pid in minor_ids
    ] + [{"id": star_id, "fullName": "Luis Garcia Jr.", "active": True}]

    batch_people = [
        {
            "id": pid,
            "fullName": f"Minor Player {pid}",
            "currentTeam": {"id": 500, "name": "AAA Club", "parentOrgId": 120},
            "primaryPosition": {"abbreviation": "SS"},
        }
        for pid in minor_ids
    ] + [
        {
            "id": star_id,
            "fullName": "Luis Garcia Jr.",
            "currentTeam": {"id": 120, "name": "Washington Nationals"},
            "primaryPosition": {"abbreviation": "2B"},
        }
    ]

    mlb_stub.configure(
        people_search_json=json.dumps({"people": search_people}),
        people_batch_json=json.dumps({"people": batch_people}),
    )

    resp = await http.get("/players/search", params={"q": query}, headers=auth)
    assert resp.status_code == 200
    players = resp.json()["players"]
    assert [p["player_id"] for p in players] == [star_id]
    assert players[0]["team"] == "Washington Nationals"


async def test_follow_updates_traded_player_team_without_changing_name(http, db):
    """Following a traded player updates team/position with fresh values while
    preserving the original player full_name."""
    _, token_a, _ = await _signup_user(http)
    _, token_b, _ = await _signup_user(http)
    auth_a = {"Authorization": f"Bearer {token_a}"}
    auth_b = {"Authorization": f"Bearer {token_b}"}

    r_a = await http.post(
        "/me/follows",
        json={
            "player_id": 669016,
            "full_name": "Brandon Marsh",
            "team": "Old Team",
            "position": "LF",
        },
        headers=auth_a,
    )
    assert r_a.status_code == 201

    r_b = await http.post(
        "/me/follows",
        json={
            "player_id": 669016,
            "full_name": "Spoofed Name",
            "team": "New Team",
            "position": "CF",
        },
        headers=auth_b,
    )
    assert r_b.status_code == 201

    follows = (await http.get("/me/follows", headers=auth_a)).json()["follows"]
    assert len(follows) == 1
    assert follows[0]["full_name"] == "Brandon Marsh"
    assert follows[0]["team"] == "New Team"
    assert follows[0]["position"] == "CF"


async def test_oversized_fields_return_422_not_500(http, db):
    """Inputs exceeding DB VARCHAR column limits are rejected with 422."""
    r_email = await http.post(
        "/auth/signup",
        json={"email": ("a" * 250) + "@ex.com", "password": "testpass123"},
    )
    assert r_email.status_code == 422

    r_hook = await http.post(
        "/auth/signup",
        json={
            "email": f"longhook-{uuid.uuid4()}@example.com",
            "password": "testpass123",
            "discord_webhook": "https://discord.com/api/webhooks/1/" + ("x" * 1020),
        },
    )
    assert r_hook.status_code == 422

    _, token, _ = await _signup_user(http)
    auth = {"Authorization": f"Bearer {token}"}

    r_team = await http.post(
        "/me/follows",
        json={"player_id": 669016, "full_name": "Brandon Marsh", "team": "T" * 101},
        headers=auth,
    )
    assert r_team.status_code == 422

    r_pos = await http.post(
        "/me/follows",
        json={
            "player_id": 669016,
            "full_name": "Brandon Marsh",
            "position": "P" * 21,
        },
        headers=auth,
    )
    assert r_pos.status_code == 422


async def _signup_user(http) -> tuple[str, str, str]:
    email = f"api-reg-{uuid.uuid4()}@example.com"
    resp = await http.post(
        "/auth/signup",
        json={
            "email": email,
            "password": "testpass123",
            "discord_webhook": "http://x.invalid/hook",
        },
    )
    assert resp.status_code == 201, f"signup failed: {resp.text}"
    return email, resp.json()["token"], "http://x.invalid/hook"
