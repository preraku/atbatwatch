# Agent frontend testing

How the agent should verify frontend changes against the running local stack.

## 1. Ensure Colima is running

Record whether Colima was already running before starting it so you only stop it
at teardown if you started it for this task:

```bash
COLIMA_WAS_RUNNING=true
docker info > /dev/null 2>&1 || { COLIMA_WAS_RUNNING=false; colima start; }
```

## 2. Ensure .env exists

```bash
[ -f .env ] || cp .env.example .env
```

## 3. Bring up Docker services

Build once and start with `--wait` (`.dockerignore` excludes `frontend/` and
BuildKit caches Go layers, so `--build` is fast on HTML/JS-only edits while
always rebuilding deterministically after Go changes):

```bash
docker compose -f docker-compose.prod.yml build api migrate
docker compose -f docker-compose.prod.yml up -d --no-build --wait postgres redis migrate poller fanout delivery api
```

## 4. Start the frontend HTTP server

The frontend uses ES modules and must be served over HTTP, not `file://`.

```bash
lsof -ti :8080 | xargs kill -9 2>/dev/null || true
cd frontend && uv run -m http.server 8080 &
FRONTEND_PID=$!
cd ..
for i in $(seq 1 10); do curl -s http://localhost:8080 > /dev/null && break; sleep 1; done
```

After testing, shut it down:

```bash
kill $FRONTEND_PID 2>/dev/null || lsof -ti :8080 | xargs kill -9 2>/dev/null || true
```

## 5. Test with playwright-cli

Use a named session so commands share one browser tab. Run `playwright-cli --help` for command reference.

Typical flow: open → snapshot to inspect → fill/click to interact → snapshot to verify.

Test accounts created during a run persist in Postgres until `down -v`.

## 6. Tear down

```bash
docker compose -f docker-compose.prod.yml down      # keeps volumes
docker compose -f docker-compose.prod.yml down -v   # full wipe
[ "$COLIMA_WAS_RUNNING" = "false" ] && colima stop
```
