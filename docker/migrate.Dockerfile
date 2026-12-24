FROM python:3.11-slim
RUN pip install --no-cache-dir alembic==1.20.1 asyncpg==0.32.0 "sqlalchemy[asyncio]==2.1.10"
WORKDIR /app
COPY migrations/ ./migrations/
COPY alembic.ini ./
CMD ["alembic", "upgrade", "head"]
