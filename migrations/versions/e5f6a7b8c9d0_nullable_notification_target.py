"""make notification_target columns nullable for app signup without Discord

Revision ID: e5f6a7b8c9d0
Revises: d4e5f6a7b8c9
Create Date: 2026-05-18

"""

from typing import Union

import sqlalchemy as sa
from alembic import op

revision: str = "e5f6a7b8c9d0"
down_revision: Union[str, None] = "d4e5f6a7b8c9"
branch_labels = None
depends_on = None


def upgrade() -> None:
    op.alter_column("users", "notification_target_type", nullable=True)
    op.alter_column("users", "notification_target_id", nullable=True)


def downgrade() -> None:
    op.execute(
        "UPDATE users SET notification_target_type = 'discord', notification_target_id = '' "
        "WHERE notification_target_type IS NULL OR notification_target_id IS NULL"
    )
    op.alter_column("users", "notification_target_type", nullable=False)
    op.alter_column("users", "notification_target_id", nullable=False)
