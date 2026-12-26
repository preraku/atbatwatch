"""Database schema contract tests.

Introspects the live Postgres instance via information_schema and tests
constraint enforcement.  No atbatwatch imports.
"""

import uuid

import asyncpg
import pytest

# ---------------------------------------------------------------------------
# Table / column presence
# ---------------------------------------------------------------------------


async def test_all_four_tables_exist(db):
    rows = await db.fetch(
        "SELECT table_name FROM information_schema.tables "
        "WHERE table_schema = 'public' AND table_type = 'BASE TABLE'"
    )
    tables = {r["table_name"] for r in rows}
    assert {"users", "players", "follows", "notification_log"} <= tables


async def test_users_columns(db):
    rows = await db.fetch(
        "SELECT column_name FROM information_schema.columns "
        "WHERE table_schema = 'public' AND table_name = 'users'"
    )
    cols = {r["column_name"] for r in rows}
    assert {
        "user_id",
        "email",
        "password_hash",
        "notification_target_type",
        "notification_target_id",
        "token_version",
        "created_at",
    } <= cols


async def test_players_columns(db):
    rows = await db.fetch(
        "SELECT column_name FROM information_schema.columns "
        "WHERE table_schema = 'public' AND table_name = 'players'"
    )
    cols = {r["column_name"] for r in rows}
    assert {"player_id", "full_name"} <= cols


async def test_follows_columns(db):
    rows = await db.fetch(
        "SELECT column_name FROM information_schema.columns "
        "WHERE table_schema = 'public' AND table_name = 'follows'"
    )
    cols = {r["column_name"] for r in rows}
    assert {"user_id", "player_id"} <= cols


async def test_notification_log_columns(db):
    rows = await db.fetch(
        "SELECT column_name FROM information_schema.columns "
        "WHERE table_schema = 'public' AND table_name = 'notification_log'"
    )
    cols = {r["column_name"] for r in rows}
    assert {
        "id",
        "event_id",
        "user_id",
        "player_id",
        "state",
        "status",
        "discord_sent",
        "apns_sent",
    } <= cols


# ---------------------------------------------------------------------------
# Constraint enforcement
# ---------------------------------------------------------------------------


async def test_users_email_unique(db):
    email = f"dup-schema-{uuid.uuid4()}@example.com"
    await db.execute(
        "INSERT INTO users (email, notification_target_type, notification_target_id) "
        "VALUES ($1, 'discord', 'http://x.invalid')",
        email,
    )
    with pytest.raises(asyncpg.UniqueViolationError):
        await db.execute(
            "INSERT INTO users (email, notification_target_type, notification_target_id) "
            "VALUES ($1, 'discord', 'http://x.invalid')",
            email,
        )


async def test_follows_primary_key_is_user_and_player(db):
    """Duplicate (user_id, player_id) insert into follows must raise."""
    user_id = await db.fetchval(
        "INSERT INTO users (email, notification_target_type, notification_target_id) "
        "VALUES ($1, 'discord', 'http://x.invalid') RETURNING user_id",
        f"follows-pk-{uuid.uuid4()}@example.com",
    )
    await db.execute(
        "INSERT INTO players (player_id, full_name) VALUES ($1, $2) ON CONFLICT DO NOTHING",
        999998,
        "Schema Test Player",
    )
    await db.execute(
        "INSERT INTO follows (user_id, player_id) VALUES ($1, $2)",
        user_id,
        999998,
    )
    with pytest.raises(asyncpg.UniqueViolationError):
        await db.execute(
            "INSERT INTO follows (user_id, player_id) VALUES ($1, $2)",
            user_id,
            999998,
        )


async def test_notification_log_unique_on_event_id_and_user_id(db):
    user_id = await db.fetchval(
        "INSERT INTO users (email, notification_target_type, notification_target_id) "
        "VALUES ($1, 'discord', 'http://x.invalid') RETURNING user_id",
        f"notif-uniq-{uuid.uuid4()}@example.com",
    )
    await db.execute(
        "INSERT INTO players (player_id, full_name) VALUES ($1, $2) ON CONFLICT DO NOTHING",
        999997,
        "Notif Test Player",
    )
    event_id = str(uuid.uuid4())
    await db.execute(
        "INSERT INTO notification_log (event_id, user_id, player_id, state, status) "
        "VALUES ($1, $2, $3, 'at_bat', 'sent')",
        event_id,
        user_id,
        999997,
    )
    with pytest.raises(asyncpg.UniqueViolationError):
        await db.execute(
            "INSERT INTO notification_log (event_id, user_id, player_id, state, status) "
            "VALUES ($1, $2, $3, 'at_bat', 'sent')",
            event_id,
            user_id,
            999997,
        )


async def test_notification_log_status_is_set_after_delivery(db):
    """notification_log.status column exists and can hold 'sent'."""
    user_id = await db.fetchval(
        "INSERT INTO users (email, notification_target_type, notification_target_id) "
        "VALUES ($1, 'discord', 'http://x.invalid') RETURNING user_id",
        f"status-{uuid.uuid4()}@example.com",
    )
    await db.execute(
        "INSERT INTO players (player_id, full_name) VALUES ($1, $2) ON CONFLICT DO NOTHING",
        999996,
        "Status Test Player",
    )
    event_id = str(uuid.uuid4())
    await db.execute(
        "INSERT INTO notification_log (event_id, user_id, player_id, state, status) "
        "VALUES ($1, $2, $3, 'at_bat', 'sent')",
        event_id,
        user_id,
        999996,
    )
    status = await db.fetchval(
        "SELECT status FROM notification_log WHERE event_id = $1 AND user_id = $2",
        event_id,
        user_id,
    )
    assert status == "sent"


async def test_notification_log_on_deck_lookup_index_exists(db):
    """Index supporting on-deck lookup exists on notification_log."""
    row = await db.fetchrow(
        "SELECT indexname, indexdef FROM pg_indexes "
        "WHERE schemaname = 'public' AND tablename = 'notification_log' "
        "AND indexname = 'ix_notification_log_user_player_game_state'"
    )
    assert row is not None, (
        "Expected index ix_notification_log_user_player_game_state on notification_log"
    )
    assert "(user_id, player_id, game_id, state)" in row["indexdef"], (
        f"Unexpected index definition: {row['indexdef']}"
    )


async def test_hardening_indexes_exist(db):
    """Indexes for notification pruning and device token transfers exist."""
    sent_at_idx = await db.fetchrow(
        "SELECT indexdef FROM pg_indexes "
        "WHERE schemaname = 'public' AND tablename = 'notification_log' "
        "AND indexname = 'ix_notification_log_sent_at'"
    )
    assert sent_at_idx is not None, (
        "Expected index ix_notification_log_sent_at on notification_log"
    )
    assert "(sent_at)" in sent_at_idx["indexdef"]

    device_idx = await db.fetchrow(
        "SELECT indexdef FROM pg_indexes "
        "WHERE schemaname = 'public' AND tablename = 'users' "
        "AND indexname = 'ix_users_device_token'"
    )
    assert device_idx is not None, "Expected index ix_users_device_token on users"
    assert "(device_token)" in device_idx["indexdef"]
    assert "WHERE (device_token IS NOT NULL)" in device_idx["indexdef"]
