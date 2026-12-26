"""add hardening indexes, multi-channel delivery flags, and token versioning

Revision ID: b8c9d0e1f2a3
Revises: a7b8c9d0e1f2
Create Date: 2026-12-25

"""

from typing import Sequence, Union

import sqlalchemy as sa
from alembic import op

revision: str = "b8c9d0e1f2a3"
down_revision: Union[str, None] = "a7b8c9d0e1f2"
branch_labels: Union[str, Sequence[str], None] = None
depends_on: Union[str, Sequence[str], None] = None


def upgrade() -> None:
    op.add_column(
        "notification_log",
        sa.Column("discord_sent", sa.Boolean(), nullable=False, server_default="false"),
    )
    op.add_column(
        "notification_log",
        sa.Column("apns_sent", sa.Boolean(), nullable=False, server_default="false"),
    )
    op.add_column(
        "users",
        sa.Column("token_version", sa.Integer(), nullable=False, server_default="1"),
    )
    op.create_index(
        "ix_notification_log_sent_at",
        "notification_log",
        ["sent_at"],
    )
    op.create_index(
        "ix_users_device_token",
        "users",
        ["device_token"],
        postgresql_where=sa.text("device_token IS NOT NULL"),
    )


def downgrade() -> None:
    op.drop_index("ix_users_device_token", table_name="users")
    op.drop_index("ix_notification_log_sent_at", table_name="notification_log")
    op.drop_column("users", "token_version")
    op.drop_column("notification_log", "apns_sent")
    op.drop_column("notification_log", "discord_sent")
