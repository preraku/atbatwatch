"""add device_token and device_platform to users for mobile push

Revision ID: f6a7b8c9d0e1
Revises: e5f6a7b8c9d0
Create Date: 2026-07-13

"""

from typing import Sequence, Union

import sqlalchemy as sa
from alembic import op

revision: str = "f6a7b8c9d0e1"
down_revision: Union[str, None] = "e5f6a7b8c9d0"
branch_labels: Union[str, Sequence[str], None] = None
depends_on: Union[str, Sequence[str], None] = None


def upgrade() -> None:
    op.add_column(
        "users",
        sa.Column("device_token", sa.String(512), nullable=True),
    )
    op.add_column(
        "users",
        sa.Column("device_platform", sa.String(20), nullable=True),
    )


def downgrade() -> None:
    op.drop_column("users", "device_platform")
    op.drop_column("users", "device_token")
