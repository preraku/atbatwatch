"""Acceptance test fixtures.

The stack (postgres, redis, api, worker, mlb-stub, webhook-capture) is started
once per session if not already running.  Per-test fixtures reset shared state
so tests are fully isolated.

Worker commands (poll-once, fanout-once, delivery-once, parse-diff-patch, and
background loops) are invoked inside the running `worker` container via
`docker exec` — see the `run_worker` and `start_worker` fixtures.
"""

import os
import platform
import select
import shlex
import shutil
import subprocess
import threading
import time
import uuid
from collections.abc import Generator
from contextlib import contextmanager
from pathlib import Path
from typing import Optional

import asyncpg
import httpx
import pytest
import redis.asyncio as aioredis

# ---------------------------------------------------------------------------
# Constants — mirror the port mappings in docker-compose.acceptance.yml
# ---------------------------------------------------------------------------

_PROJECT_ROOT = Path(__file__).parent.parent
_COMPOSE_FILE = _PROJECT_ROOT / "docker-compose.acceptance.yml"

POSTGRES_DSN = "postgresql://atbatwatch:atbatwatch_test@localhost:5433/atbatwatch"
REDIS_URL = "redis://localhost:6380/0"
API_BASE_URL = "http://localhost:8001"
MLB_STUB_BASE_URL = "http://localhost:9001"
WEBHOOK_CAPTURE_BASE_URL = "http://localhost:9002"

# Internal Docker-network address the delivery worker POSTs to
_WEBHOOK_CAPTURE_INTERNAL = "http://webhook-capture:9002"


# ---------------------------------------------------------------------------
# Stack management (session-scoped, sync)
# ---------------------------------------------------------------------------


def _compose(
    *args: str, env: Optional[dict[str, str]] = None
) -> subprocess.CompletedProcess:
    full_env = os.environ.copy()
    if env:
        full_env.update(env)
    return subprocess.run(
        ["docker", "compose", "-f", str(_COMPOSE_FILE), *args],
        cwd=str(_PROJECT_ROOT),
        capture_output=True,
        text=True,
        env=full_env,
    )


def _docker_linux_arch() -> str:
    res = subprocess.run(
        ["docker", "info", "--format", "{{.Architecture}}"],
        capture_output=True,
        text=True,
    )
    arch = res.stdout.strip().lower() if res.returncode == 0 else ""
    if not arch:
        arch = platform.machine().lower()
    if arch in ("aarch64", "arm64"):
        return "arm64"
    return "amd64"


def _maybe_prebuild_linux_binary() -> dict[str, str]:
    """Cross-compile the static Linux binary on the host when Go is available.

    Avoids compiling Go inside a resource-constrained Colima VM while still
    packaging the binary into the exact alpine:3.25 runtime image.
    """
    if os.environ.get("APP_DOCKERFILE") or os.environ.get("API_DOCKERFILE"):
        return {}
    if not shutil.which("go"):
        return {}

    out_path = _PROJECT_ROOT / ".build" / "atbatwatch"
    out_path.parent.mkdir(parents=True, exist_ok=True)
    build_env = os.environ.copy()
    build_env.update(
        {
            "CGO_ENABLED": "0",
            "GOOS": "linux",
            "GOARCH": _docker_linux_arch(),
        }
    )
    res = subprocess.run(
        [
            "go",
            "build",
            "-trimpath",
            "-ldflags=-s -w",
            "-o",
            str(out_path),
            "./cmd/atbatwatch",
        ],
        cwd=str(_PROJECT_ROOT),
        capture_output=True,
        text=True,
        env=build_env,
    )
    if res.returncode != 0:
        raise RuntimeError(
            f"host go cross-compile failed:\nSTDOUT:\n{res.stdout}\nSTDERR:\n{res.stderr}"
        )
    return {
        "APP_BUILD_CONTEXT": ".build",
        "APP_DOCKERFILE": str(_PROJECT_ROOT / "docker" / "app.prebuilt.Dockerfile"),
    }


def _api_is_up() -> bool:
    try:
        resp = httpx.get(f"{API_BASE_URL}/docs", timeout=3)
        return resp.status_code == 200
    except Exception:
        return False


@pytest.fixture(scope="session")
def stack():
    """Ensure the acceptance stack is running; tear it down only if we started it."""
    started_here = False
    if not _api_is_up():
        started_here = True
        compose_env = _maybe_prebuild_linux_binary()
        result = _compose("up", "-d", "--build", "--wait", env=compose_env)
        if result.returncode != 0:
            raise RuntimeError(
                f"docker compose up failed:\nSTDOUT:\n{result.stdout}\nSTDERR:\n{result.stderr}"
            )

    yield

    if started_here:
        _compose("down", "-v")


@pytest.fixture(scope="session")
def worker_container(stack) -> str:
    """Container ID of the long-lived `worker` container for fast `docker exec`."""
    res = _compose("ps", "-q", "worker")
    cid = res.stdout.strip()
    if not cid:
        up = _compose("up", "-d", "--no-build", "worker")
        if up.returncode != 0:
            raise RuntimeError(
                f"failed to start worker container:\nSTDOUT:\n{up.stdout}\nSTDERR:\n{up.stderr}"
            )
        cid = _compose("ps", "-q", "worker").stdout.strip()
    if not cid:
        raise RuntimeError("worker container is not running")
    return cid


# ---------------------------------------------------------------------------
# Per-test isolation fixtures
# ---------------------------------------------------------------------------


@pytest.fixture
async def db(stack):
    """asyncpg connection; truncates all tables in teardown."""
    conn = await asyncpg.connect(POSTGRES_DSN)
    yield conn
    await conn.execute(
        "TRUNCATE users, players, follows, notification_log RESTART IDENTITY CASCADE"
    )
    await conn.close()


@pytest.fixture
async def redis_client(stack):
    """redis.asyncio client; FLUSHDBs in teardown."""
    r = aioredis.from_url(REDIS_URL, decode_responses=True)
    yield r
    await r.flushdb()
    await r.aclose()


@pytest.fixture
async def http(stack):
    """httpx.AsyncClient pointing at the acceptance API."""
    async with httpx.AsyncClient(base_url=API_BASE_URL) as client:
        yield client


# ---------------------------------------------------------------------------
# Stub control fixtures
# ---------------------------------------------------------------------------


class MlbStubClient:
    """Thin wrapper around the mlb-stub /admin endpoints."""

    def __init__(self, base_url: str):
        self._base = base_url

    def configure(
        self,
        game_pk: Optional[int] = None,
        live_feed_path: Optional[str] = None,
        diff_patch_path: Optional[str] = None,
        schedule_path: Optional[str] = None,
        schedule_json: Optional[str] = None,
        schedule_fail_count: Optional[int] = None,
        live_feed_json_sequence: Optional[list[str]] = None,
        diff_patch_json_sequence: Optional[list[str]] = None,
        people_search_json: Optional[str] = None,
        people_batch_json: Optional[str] = None,
    ) -> None:
        payload: dict = {}
        if game_pk is not None:
            payload["game_pk"] = game_pk
        if live_feed_path is not None:
            payload["live_feed_path"] = live_feed_path
        if diff_patch_path is not None:
            payload["diff_patch_path"] = diff_patch_path
        if schedule_path is not None:
            payload["schedule_path"] = schedule_path
        if schedule_json is not None:
            payload["schedule_json"] = schedule_json
        if schedule_fail_count is not None:
            payload["schedule_fail_count"] = schedule_fail_count
        if live_feed_json_sequence is not None:
            payload["live_feed_json_sequence"] = live_feed_json_sequence
        if diff_patch_json_sequence is not None:
            payload["diff_patch_json_sequence"] = diff_patch_json_sequence
        if people_search_json is not None:
            payload["people_search_json"] = people_search_json
        if people_batch_json is not None:
            payload["people_batch_json"] = people_batch_json
        httpx.post(
            f"{self._base}/admin/configure", json=payload, timeout=5
        ).raise_for_status()

    def reset(self) -> None:
        httpx.post(f"{self._base}/admin/reset", timeout=5).raise_for_status()

    def stats(self) -> dict:
        return httpx.get(f"{self._base}/admin/stats", timeout=5).json()


class WebhookCaptureClient:
    """Thin wrapper around the webhook-capture endpoints."""

    def __init__(self, base_url: str):
        self._base = base_url

    def get_captured(
        self,
        webhook_id: Optional[str] = None,
        device_token: Optional[str] = None,
    ) -> list[dict]:
        params: dict = {}
        if webhook_id:
            params["webhook_id"] = webhook_id
        if device_token:
            params["device_token"] = device_token
        return httpx.get(f"{self._base}/captured", params=params, timeout=5).json()

    def reset(self) -> None:
        httpx.delete(f"{self._base}/captured", timeout=5).raise_for_status()


@pytest.fixture
def mlb_stub(stack) -> Generator[MlbStubClient, None, None]:
    client = MlbStubClient(MLB_STUB_BASE_URL)
    client.reset()
    yield client
    client.reset()


@pytest.fixture
def webhook_capture(stack) -> Generator[WebhookCaptureClient, None, None]:
    client = WebhookCaptureClient(WEBHOOK_CAPTURE_BASE_URL)
    client.reset()
    yield client
    client.reset()


# ---------------------------------------------------------------------------
# Worker runner
# ---------------------------------------------------------------------------


def _build_worker_cmd(
    cmd: str,
    *extra_args: str,
    env: Optional[dict[str, str]] = None,
) -> str:
    """Build a safely quoted shell command invoking `atbatwatch` with optional env."""
    parts: list[str] = []
    if env:
        parts.append("env")
        for k, v in env.items():
            assert "=" not in k, f"invalid env var name: {k!r}"
            parts.append(shlex.quote(f"{k}={v}"))
    parts.append("atbatwatch")
    parts.append(shlex.quote(cmd))
    parts.extend(shlex.quote(arg) for arg in extra_args)
    return " ".join(parts)


class _WorkerShell:
    """Persistent `/bin/sh` session inside the `worker` container.

    Amortizes `docker exec` startup across the entire acceptance suite while
    preserving exact stdout/stderr separation and exit codes.
    """

    def __init__(self, container_id: str) -> None:
        self._container_id = container_id
        self._lock = threading.Lock()
        self._proc = subprocess.Popen(
            ["docker", "exec", "-i", container_id, "/bin/sh", "+m"],
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
            bufsize=0,
        )
        assert self._proc.stdin is not None
        assert self._proc.stdout is not None
        self._proc.stdin.write(b"printf 'READY\\n'\n")
        self._proc.stdin.flush()
        while True:
            line = self._proc.stdout.readline()
            if not line:
                raise RuntimeError("worker shell closed during startup handshake")
            if line == b"READY\n":
                break

    @staticmethod
    def _read_exact(stream, n: int) -> bytes:
        buf = bytearray()
        while len(buf) < n:
            chunk = stream.read(n - len(buf))
            if not chunk:
                raise RuntimeError(
                    f"worker shell closed unexpectedly ({len(buf)}/{n} bytes read)"
                )
            buf.extend(chunk)
        return bytes(buf)

    def _read_line_with_timeout(self, deadline: float) -> Optional[bytes]:
        assert self._proc.stdout is not None
        buf = bytearray()
        while True:
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                return None
            ready, _, _ = select.select([self._proc.stdout], [], [], remaining)
            if not ready:
                return None
            ch = self._proc.stdout.read(1)
            if not ch:
                raise RuntimeError("worker shell closed unexpectedly")
            buf.extend(ch)
            if ch == b"\n":
                return bytes(buf)

    def run(
        self,
        cmd: str,
        *extra_args: str,
        env: Optional[dict[str, str]] = None,
    ) -> subprocess.CompletedProcess:
        cmd_str = _build_worker_cmd(cmd, *extra_args, env=env)
        tmp = f"/tmp/w_{uuid.uuid4().hex}"
        script = (
            f"{cmd_str} >{tmp}.out 2>{tmp}.err </dev/null; __rc=$?\n"
            f"printf 'RESULT %d %d %d\\n' \"$__rc\" $(wc -c < {tmp}.out) $(wc -c < {tmp}.err)\n"
            f"cat {tmp}.out {tmp}.err\n"
            f"rm -f {tmp}.out {tmp}.err\n"
        )
        with self._lock:
            assert self._proc.stdin is not None
            assert self._proc.stdout is not None
            self._proc.stdin.write(script.encode("utf-8"))
            self._proc.stdin.flush()
            header = self._proc.stdout.readline()
            if not header.startswith(b"RESULT "):
                raise RuntimeError(f"unexpected worker shell output: {header!r}")
            parts = header.decode("ascii").strip().split()
            if len(parts) != 4:
                raise RuntimeError(f"malformed worker shell header: {header!r}")
            rc, out_len, err_len = int(parts[1]), int(parts[2]), int(parts[3])
            out_bytes = self._read_exact(self._proc.stdout, out_len)
            err_bytes = self._read_exact(self._proc.stdout, err_len)
        return subprocess.CompletedProcess(
            args=["atbatwatch", cmd, *extra_args],
            returncode=rc,
            stdout=out_bytes.decode("utf-8", errors="replace"),
            stderr=err_bytes.decode("utf-8", errors="replace"),
        )

    def start(self, cmd: str, env: Optional[dict[str, str]] = None) -> int:
        cmd_str = _build_worker_cmd(cmd, env=env)
        script = (
            f"{cmd_str} >/dev/null 2>&1 </dev/null &\nprintf 'STARTED %d\\n' \"$!\"\n"
        )
        with self._lock:
            assert self._proc.stdin is not None
            assert self._proc.stdout is not None
            self._proc.stdin.write(script.encode("utf-8"))
            self._proc.stdin.flush()
            line = self._proc.stdout.readline()
            if not line.startswith(b"STARTED "):
                raise RuntimeError(f"unexpected worker shell start output: {line!r}")
            return int(line.decode("ascii").strip().split()[1])

    def stop(self, pid: int, timeout: float = 5.0) -> None:
        script = (
            f"kill -TERM {pid} 2>/dev/null || true\n"
            f"wait {pid} 2>/dev/null || true\n"
            "printf 'STOPPED\\n'\n"
        )
        with self._lock:
            assert self._proc.stdin is not None
            self._proc.stdin.write(script.encode("utf-8"))
            self._proc.stdin.flush()
            deadline = time.monotonic() + timeout
            while True:
                line = self._read_line_with_timeout(deadline)
                if line is None:
                    subprocess.run(
                        [
                            "docker",
                            "exec",
                            self._container_id,
                            "kill",
                            "-KILL",
                            str(pid),
                        ],
                        stdout=subprocess.DEVNULL,
                        stderr=subprocess.DEVNULL,
                        check=False,
                    )
                    kill_deadline = time.monotonic() + 5.0
                    while True:
                        line = self._read_line_with_timeout(kill_deadline)
                        if line is None or line == b"STOPPED\n":
                            break
                    break
                if line == b"STOPPED\n":
                    break

    def close(self) -> None:
        with self._lock:
            if self._proc.stdin is not None and not self._proc.stdin.closed:
                try:
                    self._proc.stdin.close()
                except OSError:
                    pass
            try:
                self._proc.wait(timeout=5)
            except subprocess.TimeoutExpired:
                self._proc.kill()
                self._proc.wait()


@pytest.fixture(scope="session")
def worker_shell(worker_container) -> Generator[_WorkerShell, None, None]:
    """Persistent shell inside `worker` for fast command execution."""
    shell = _WorkerShell(worker_container)
    try:
        yield shell
    finally:
        shell.close()


@pytest.fixture
def run_worker(worker_shell):
    """Run an atbatwatch worker subcommand once via the persistent worker shell.

    Usage::

        run_worker("poller", "poll-once")
        run_worker("fanout", "fanout-once")
        run_worker("delivery", "delivery-once")
        run_worker("poller", "parse-diff-patch", "/fixtures/...", "--start-timecode", tc)
    """

    def _run(
        service: str,
        cmd: str,
        *extra_args: str,
        env: Optional[dict[str, str]] = None,
    ) -> subprocess.CompletedProcess:
        result = worker_shell.run(cmd, *extra_args, env=env)
        if result.returncode != 0:
            raise RuntimeError(
                f"`atbatwatch {cmd}` in {service} failed (exit {result.returncode}):\n"
                f"STDOUT:\n{result.stdout}\nSTDERR:\n{result.stderr}"
            )
        return result

    return _run


@pytest.fixture
def start_worker(worker_shell):
    """Context manager to run a long-lived worker command inside the worker container.

    Starts the command inside the persistent worker shell and stops it cleanly
    with SIGTERM on exit.
    """

    @contextmanager
    def _start(cmd: str, env: Optional[dict[str, str]] = None):
        pid = worker_shell.start(cmd, env=env)
        try:
            yield pid
        finally:
            worker_shell.stop(pid)

    return _start


# ---------------------------------------------------------------------------
# User helper
# ---------------------------------------------------------------------------


@pytest.fixture
def signup_and_login(http, db):
    """Factory: creates a user and returns (user_id, token, webhook_id).

    The webhook URL stored in the DB uses the Docker-internal address of the
    webhook-capture service so the delivery worker can POST to it.
    """

    async def _make(
        email: Optional[str] = None, password: str = "testpass123"
    ) -> tuple[int, str, str]:
        if email is None:
            email = f"test-{uuid.uuid4()}@example.com"
        webhook_id = str(uuid.uuid4())
        webhook_url = f"{_WEBHOOK_CAPTURE_INTERNAL}/hooks/{webhook_id}"

        resp = await http.post(
            "/auth/signup",
            json={"email": email, "password": password, "discord_webhook": webhook_url},
        )
        assert resp.status_code == 201, f"signup failed: {resp.text}"
        token = resp.json()["token"]

        row = await db.fetchrow("SELECT user_id FROM users WHERE email = $1", email)
        assert row is not None, f"user not found in DB for {email}"
        return int(row["user_id"]), token, webhook_id

    return _make
