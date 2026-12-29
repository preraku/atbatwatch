"""Stub webhook + APNs capture server for acceptance tests.

Records inbound Discord webhook POSTs and APNs push POSTs in memory so tests
can assert on them.
"""

import asyncio
import os
import time
from typing import Optional

from fastapi import FastAPI, Request, Response

app = FastAPI()

_SLOW_WEBHOOK_DELAY_S = float(os.environ.get("SLOW_WEBHOOK_DELAY_S", "0.4"))
_BARRIER_TIMEOUT_S = float(os.environ.get("BARRIER_TIMEOUT_S", "2.0"))

_captured: list[dict] = []
_attempts: dict[str, int] = {}
_barriers: dict[str, dict] = {}


@app.get("/health")
def health():
    return {"status": "ok"}


@app.post("/hooks/{webhook_id}")
async def capture(webhook_id: str, request: Request):
    try:
        body = await request.json()
    except Exception:
        body = (await request.body()).decode("utf-8", errors="replace")
    attempt = _attempts.get(webhook_id, 0) + 1
    _attempts[webhook_id] = attempt
    extra_headers: dict[str, str] = {}
    if webhook_id.startswith("flaky-"):
        status = 500 if attempt == 1 else 200
    elif webhook_id.startswith("ratelimit-"):
        if attempt == 1:
            status = 429
            extra_headers["Retry-After"] = "0.1"
        else:
            status = 200
    elif webhook_id.startswith("dead-"):
        status = 404
    elif webhook_id.startswith("slow-"):
        await asyncio.sleep(_SLOW_WEBHOOK_DELAY_S)
        status = 200
    elif webhook_id.startswith("barrier-"):
        # Format: barrier-<n>-<group>-<rest>. Holds until n concurrent requests
        # for <group> are simultaneously in flight, then releases immediately
        # (proving concurrency in milliseconds without wall-clock sleeps).
        parts = webhook_id.split("-", 3)
        expected = int(parts[1])
        group = parts[2]
        state = _barriers.setdefault(group, {"count": 0, "event": asyncio.Event()})
        state["count"] += 1
        if state["count"] >= expected:
            state["event"].set()
            status = 200
        else:
            try:
                await asyncio.wait_for(
                    state["event"].wait(), timeout=_BARRIER_TIMEOUT_S
                )
                status = 200
            except asyncio.TimeoutError:
                status = 504
    else:
        status = 200
    _captured.append(
        {
            "webhook_id": webhook_id,
            "body": body,
            "headers": dict(request.headers),
            "status": status,
            "timestamp": time.time(),
        }
    )
    if status != 200:
        return Response(
            status_code=status,
            content=f'{{"error":"stub status {status}"}}',
            media_type="application/json",
            headers=extra_headers,
        )
    return {"status": "ok"}


@app.post("/3/device/{device_token}")
async def capture_apns(device_token: str, request: Request):
    """Fake APNs endpoint with fault prefixes:
    - 'gone*': 410 Unregistered
    - 'wrongtopic*': 400 DeviceTokenNotForTopic
    - 'expired*': 403 ExpiredProviderToken on attempt 1, 200 on attempt 2+
    - 'flaky*': 503 ServiceUnavailable on attempt 1, 200 on attempt 2+
    """
    try:
        body = await request.json()
    except Exception:
        body = (await request.body()).decode("utf-8", errors="replace")
    attempt = _attempts.get(f"apns:{device_token}", 0) + 1
    _attempts[f"apns:{device_token}"] = attempt

    resp_body = ""
    if device_token.startswith("gone"):
        status = 410
        resp_body = '{"reason":"Unregistered"}'
    elif device_token.startswith("wrongtopic"):
        status = 400
        resp_body = '{"reason":"DeviceTokenNotForTopic"}'
    elif device_token.startswith("expired") and attempt == 1:
        status = 403
        resp_body = '{"reason":"ExpiredProviderToken"}'
    elif device_token.startswith("flaky") and attempt == 1:
        status = 503
        resp_body = '{"reason":"ServiceUnavailable"}'
    else:
        status = 200

    _captured.append(
        {
            "device_token": device_token,
            "body": body,
            "headers": dict(request.headers),
            "status": status,
            "timestamp": time.time(),
        }
    )
    if status != 200:
        return Response(
            status_code=status,
            content=resp_body,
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
    _attempts.clear()
    _barriers.clear()
    return {"status": "ok"}
