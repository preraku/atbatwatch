"""Stub webhook + APNs capture server for acceptance tests.

Records inbound Discord webhook POSTs and APNs push POSTs in memory so tests
can assert on them.
"""

import time
from typing import Optional

from fastapi import FastAPI, Request, Response

app = FastAPI()

_captured: list[dict] = []


@app.get("/health")
def health():
    return {"status": "ok"}


@app.post("/hooks/{webhook_id}")
async def capture(webhook_id: str, request: Request):
    try:
        body = await request.json()
    except Exception:
        body = (await request.body()).decode("utf-8", errors="replace")
    _captured.append(
        {
            "webhook_id": webhook_id,
            "body": body,
            "headers": dict(request.headers),
            "timestamp": time.time(),
        }
    )
    return {"status": "ok"}


@app.post("/3/device/{device_token}")
async def capture_apns(device_token: str, request: Request):
    """Fake APNs endpoint. Tokens starting with 'gone' get a 410 Unregistered
    response so tests can exercise token cleanup."""
    try:
        body = await request.json()
    except Exception:
        body = (await request.body()).decode("utf-8", errors="replace")
    unregistered = device_token.startswith("gone")
    _captured.append(
        {
            "device_token": device_token,
            "body": body,
            "headers": dict(request.headers),
            "status": 410 if unregistered else 200,
            "timestamp": time.time(),
        }
    )
    if unregistered:
        return Response(
            status_code=410,
            content='{"reason":"Unregistered"}',
            media_type="application/json",
        )
    return {"status": "ok"}


@app.get("/captured")
def get_captured(webhook_id: Optional[str] = None, device_token: Optional[str] = None):
    if webhook_id:
        return [c for c in _captured if c.get("webhook_id") == webhook_id]
    if device_token:
        return [c for c in _captured if c.get("device_token") == device_token]
    return _captured


@app.delete("/captured")
def delete_captured():
    _captured.clear()
    return {"status": "ok"}
