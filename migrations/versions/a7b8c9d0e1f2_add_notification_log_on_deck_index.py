"""add composite index on notification_log for on_deck lookups

Revision ID: a7b8c9d0e1f2
Revises: f6a7b8c9d0e1
Create Date: 2026-12-24

"""

from typing import Sequence, Union

from alembic import op

revision: str = "a7b8c9d0e1f2"
down_revision: Union[str, None] = "f6a7b8c9d0e1"
branch_labels: Union[str, Sequence[str], None] = None
depends_on: Union[str, Sequence[str], None] = None


def upgrade() -> None:
    op.create_index(
        "ix_notification_log_user_player_game_state",
        "notification_log",
        ["user_id", "player_id", "game_id", "state"],
    )


def downgrade() -> None:
    op.drop_index(
        "ix_notification_log_user_player_game_state",
        table_name="notification_log",
    )
