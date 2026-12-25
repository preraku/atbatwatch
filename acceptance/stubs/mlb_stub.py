"""Stub MLB Stats API server for acceptance tests.

Serves fixture files from /fixtures (volume-mounted from ./fixtures).
Test code controls which fixture is served via POST /admin/configure.
Inline JSON can be supplied via schedule_json (takes precedence over schedule_path).
Request counts are tracked per endpoint and exposed via GET /admin/stats.
"""

import json
from pathlib import Path
from typing import Optional

from fastapi import FastAPI, HTTPException
from fastapi.responses import JSONResponse, Response
from pydantic import BaseModel

app = FastAPI()

_FIXTURES_ROOT = Path("/fixtures")

_state: dict = {
    "schedule_path": None,
    "schedule_json": None,
    "games": {},
    "schedule_fail_count": 0,
    "live_feed_json_sequence": None,
    "live_feed_seq_idx": 0,
    "diff_patch_json_sequence": None,
    "diff_patch_seq_idx": 0,
    "people_search_json": None,
    "people_batch_json": None,
}

_counters: dict = {
    "schedule": 0,
    "live_feed": 0,
    "diff_patch": 0,
    "people_search": 0,
    "people_batch": 0,
    "diff_patch_timecodes": [],
    "schedule_dates": [],
}


class ConfigureRequest(BaseModel):
    game_pk: Optional[int] = None
    live_feed_path: Optional[str] = None
    diff_patch_path: Optional[str] = None
    schedule_path: Optional[str] = None
    schedule_json: Optional[str] = (
        None  # raw JSON string; takes precedence over schedule_path
    )
    schedule_fail_count: Optional[int] = None
    live_feed_json_sequence: Optional[list[str]] = None
    diff_patch_json_sequence: Optional[list[str]] = None
    people_search_json: Optional[str] = None
    people_batch_json: Optional[str] = None


def _serve(rel_path: str) -> Response:
    full_path = _FIXTURES_ROOT / rel_path
    if not full_path.exists():
        raise HTTPException(status_code=404, detail=f"Fixture not found: {rel_path}")
    return Response(content=full_path.read_bytes(), media_type="application/json")


@app.get("/health")
def health():
    return {"status": "ok"}


@app.post("/admin/configure")
def configure(req: ConfigureRequest):
    if req.schedule_json is not None:
        _state["schedule_json"] = req.schedule_json
        _state["schedule_path"] = None
    elif req.schedule_path is not None:
        _state["schedule_path"] = req.schedule_path
        _state["schedule_json"] = None
    if req.game_pk is not None:
        game = _state["games"].setdefault(req.game_pk, {})
        if req.live_feed_path is not None:
            game["live_feed_path"] = req.live_feed_path
        if req.diff_patch_path is not None:
            game["diff_patch_path"] = req.diff_patch_path
    if req.schedule_fail_count is not None:
        _state["schedule_fail_count"] = req.schedule_fail_count
    if req.live_feed_json_sequence is not None:
        _state["live_feed_json_sequence"] = req.live_feed_json_sequence
        _state["live_feed_seq_idx"] = 0
    if req.diff_patch_json_sequence is not None:
        _state["diff_patch_json_sequence"] = req.diff_patch_json_sequence
        _state["diff_patch_seq_idx"] = 0
    if req.people_search_json is not None:
        _state["people_search_json"] = req.people_search_json
    if req.people_batch_json is not None:
        _state["people_batch_json"] = req.people_batch_json
    return {"status": "ok"}


@app.post("/admin/reset")
def reset():
    _state["schedule_path"] = None
    _state["schedule_json"] = None
    _state["games"].clear()
    _state["schedule_fail_count"] = 0
    _state["live_feed_json_sequence"] = None
    _state["live_feed_seq_idx"] = 0
    _state["diff_patch_json_sequence"] = None
    _state["diff_patch_seq_idx"] = 0
    _state["people_search_json"] = None
    _state["people_batch_json"] = None
    _counters["schedule"] = 0
    _counters["live_feed"] = 0
    _counters["diff_patch"] = 0
    _counters["people_search"] = 0
    _counters["people_batch"] = 0
    _counters["diff_patch_timecodes"].clear()
    _counters["schedule_dates"].clear()
    return {"status": "ok"}


@app.get("/admin/stats")
def stats():
    return {k: list(v) if isinstance(v, list) else v for k, v in _counters.items()}


@app.get("/api/v1/schedule")
def get_schedule(date: Optional[str] = None):
    _counters["schedule"] += 1
    if date:
        _counters["schedule_dates"].append(date)
    if _state["schedule_fail_count"] > 0:
        _state["schedule_fail_count"] -= 1
        return JSONResponse(status_code=503, content={"message": "stub outage"})
    if _state["schedule_json"] is not None:
        return Response(content=_state["schedule_json"], media_type="application/json")
    path = _state["schedule_path"]
    if not path:
        raise HTTPException(status_code=404, detail="Schedule fixture not configured")
    return _serve(path)


@app.get("/api/v1.1/game/{game_pk}/feed/live")
def get_live_feed(game_pk: int):
    _counters["live_feed"] += 1
    seq = _state["live_feed_json_sequence"]
    if seq:
        idx = min(_state["live_feed_seq_idx"], len(seq) - 1)
        _state["live_feed_seq_idx"] += 1
        return Response(content=seq[idx], media_type="application/json")
    game = _state["games"].get(game_pk, {})
    path = game.get("live_feed_path")
    if not path:
        raise HTTPException(
            status_code=404, detail=f"No live feed configured for game {game_pk}"
        )
    return _serve(path)


@app.get("/api/v1.1/game/{game_pk}/feed/live/diffPatch")
def get_diff_patch(game_pk: int, startTimecode: Optional[str] = None):
    _counters["diff_patch"] += 1
    if startTimecode is not None:
        _counters["diff_patch_timecodes"].append(startTimecode)
    seq = _state["diff_patch_json_sequence"]
    if seq:
        idx = min(_state["diff_patch_seq_idx"], len(seq) - 1)
        _state["diff_patch_seq_idx"] += 1
        return Response(content=seq[idx], media_type="application/json")
    game = _state["games"].get(game_pk, {})
    path = game.get("diff_patch_path")
    if not path:
        raise HTTPException(
            status_code=404, detail=f"No diff patch configured for game {game_pk}"
        )
    return _serve(path)


@app.get("/api/v1/people/search")
def get_people_search():
    _counters["people_search"] += 1
    raw = _state["people_search_json"]
    if raw is None:
        raise HTTPException(
            status_code=404, detail="people_search fixture not configured"
        )
    return Response(content=raw, media_type="application/json")


@app.get("/api/v1/people")
def get_people_batch(personIds: Optional[str] = None):
    _counters["people_batch"] += 1
    raw = _state["people_batch_json"]
    if raw is None:
        raise HTTPException(
            status_code=404, detail="people_batch fixture not configured"
        )
    if personIds:
        wanted = {int(pid.strip()) for pid in personIds.split(",") if pid.strip()}
        data = json.loads(raw)
        data["people"] = [p for p in data.get("people", []) if p.get("id") in wanted]
        return JSONResponse(content=data)
    return Response(content=raw, media_type="application/json")
