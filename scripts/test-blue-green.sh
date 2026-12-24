#!/bin/bash
# Real Traefik and Compose regression: both directions and a rejected candidate.
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
TRAEFIK_IMAGE=$(docker compose -f "$root/deploy/compose.yaml" config --no-interpolate --no-env-resolution --images traefik)
export TRAEFIK_IMAGE
work=$(mktemp -d)
export COMPOSE_PROJECT_NAME="yukimiru-slot-test-$$"
export YUKIMIRU_HEALTH_URL=http://127.0.0.1:${SLOT_TEST_PORT:-18080}/healthz
manager="$root/deploy/yukimiru-api-slot"
monitor_pid=
stream_pid=
cleanup() {
    local result=$?
    if (( result != 0 )); then docker compose --profile green --profile realtime ps; docker compose --profile green --profile realtime logs --tail 40; fi
    if [[ -n $monitor_pid ]]; then kill "$monitor_pid" 2>/dev/null || true; wait "$monitor_pid" 2>/dev/null || true; fi
    if [[ -n $stream_pid ]]; then kill "$stream_pid" 2>/dev/null || true; wait "$stream_pid" 2>/dev/null || true; fi
    docker compose --profile green --profile realtime down --volumes --remove-orphans >/dev/null 2>&1 || true
    rm -rf -- "$work"
}
trap cleanup EXIT
cd "$work"
mkdir traefik
cat > compose.yaml <<'YAML'
services:
  api: &api
    image: "${API_IMAGE}"
    environment:
      MODE: "${MODE:-good}"
    command: ["python", "/server.py"]
    volumes: ["./server.py:/server.py:ro"]
    healthcheck:
      test: ["CMD", "wget", "-q", "--spider", "http://127.0.0.1:8080/healthz"]
      interval: 1s
      timeout: 1s
      retries: 3
  api-green:
    <<: *api
    profiles: [green]
  realtime:
    <<: *api
    image: "${REALTIME_IMAGE}"
    profiles: [realtime]
    environment:
      MODE: good
      REALTIME: "yes"
  traefik:
    image: "${TRAEFIK_IMAGE:?TRAEFIK_IMAGE required}"
    command: ["--configFile=/etc/traefik/traefik.yaml"]
    ports: ["127.0.0.1:${SLOT_TEST_PORT:-18080}:8080"]
    volumes: ["./traefik:/etc/traefik:ro"]
YAML
cat > server.py <<'PY'
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import os
import socket
import signal
import sys
import time

signal.signal(signal.SIGTERM, lambda signum, frame: sys.exit(0))

class Handler(BaseHTTPRequestHandler):
    def do_HEAD(self):
        self.do_GET()
    def do_OPTIONS(self):
        self.send_response(204)
        if os.environ.get("REALTIME"):
            self.send_header("X-Yukimiru-Realtime-Service", "realtime")
        self.end_headers()
    def do_GET(self):
        mode = os.environ["MODE"]
        if mode == "bad" or (mode == "unreachable" and not self.headers["Host"].startswith("127.0.0.1")):
            self.send_error(503)
            return
        self.send_response(200)
        if os.environ.get("REALTIME"):
            self.send_header("X-Yukimiru-Realtime-Service", "realtime")
            if self.path.startswith("/api/v1/events"):
                self.send_header("Content-Type", "text/event-stream")
        self.end_headers()
        if self.command == "HEAD":
            return
        if os.environ.get("REALTIME") and self.path.startswith("/api/v1/events"):
            try:
                for index in range(10000):
                    self.wfile.write(f"data: {index}\n\n".encode())
                    self.wfile.flush()
                    time.sleep(.05)
            except (BrokenPipeError, ConnectionResetError):
                pass
        else:
            self.wfile.write(socket.gethostname().encode())
    def log_message(self, *args):
        pass

ThreadingHTTPServer(("0.0.0.0", 8080), Handler).serve_forever()
PY
cat > traefik/traefik.yaml <<'YAML'
entryPoints:
  internal:
    address: ":8080"
providers:
  file:
    filename: /etc/traefik/dynamic.yaml
YAML
cat > traefik/dynamic.yaml <<'YAML'
http:
  routers:
    api-internal:
      rule: Host(`api.yukimiru.iy0306.com`)
      entryPoints: [internal]
      service: api
  services:
    api:
      loadBalancer:
        servers:
          - url: http://api:8080
YAML
printf 'API_IMAGE=python:3.14-alpine\nAPI_SERVICE_MODE=api\nREALTIME_IMAGE=python:3.14-alpine\nMODE=good\n' > .env
docker compose up -d --wait api traefik realtime
for _ in {1..40}; do
    if curl -fsS -H 'Host: api.yukimiru.iy0306.com' "$YUKIMIRU_HEALTH_URL" > before; then break; fi
    sleep 0.25
done
[[ -s before ]]
old_proxy=$(docker compose ps -q traefik)
gateway_id=$(docker compose --profile realtime ps -q realtime)
"$manager" enable-realtime .env
python3 -u - "${YUKIMIRU_HEALTH_URL%/healthz}/api/v1/events" > stream.log <<'PYTHON' &
import sys
import urllib.request

request = urllib.request.Request(sys.argv[1], headers={"Host": "api.yukimiru.iy0306.com"})
try:
    with urllib.request.urlopen(request, timeout=3) as response:
        assert response.headers["X-Yukimiru-Realtime-Service"] == "realtime"
        for line in response:
            if line.startswith(b"data: "):
                print(line.decode().strip(), flush=True)
    print("FAIL: SSE disconnected")
except Exception as error:
    print("FAIL:", error)
PYTHON
stream_pid=$!
for _ in {1..40}; do
    [[ -s stream.log ]] && break
    sleep .1
done
grep -q '^data: 0$' stream.log
python3 -u - "$YUKIMIRU_HEALTH_URL" > traffic.log <<'PY' &
import sys
import time
import urllib.request

while True:
    try:
        request = urllib.request.Request(sys.argv[1], headers={"Host": "api.yukimiru.iy0306.com"})
        with urllib.request.urlopen(request, timeout=2) as response:
            print(response.status, response.headers.get("X-Yukimiru-Deployment-Slot", "legacy"), response.read().decode(), flush=True)
    except Exception as error:
        print("FAIL", error, flush=True)
    time.sleep(.04)
PY
monitor_pid=$!

cp .env candidate
"$manager" deploy candidate
[[ $("$manager" active) == api-green ]]
"$manager" matches python:3.14-alpine
[[ -z $(docker compose --profile green ps -q api) ]]
cp .env candidate
"$manager" deploy candidate
[[ $("$manager" active) == api ]]
"$manager" matches python:3.14-alpine
[[ -z $(docker compose --profile green ps -q api-green) ]]
before_failure=$(docker compose --profile green ps -q api)
for mode in bad unreachable; do
    sed "s/MODE=good/MODE=$mode/" .env > candidate
    if "$manager" deploy candidate; then echo "Unhealthy candidate was accepted" >&2; exit 1; fi
    [[ $("$manager" active) == api ]]
    [[ $(docker compose --profile green ps -q api) == "$before_failure" ]]
    [[ -z $(docker compose --profile green ps -q api-green) ]]
    grep -Fxq MODE=good .env
done
[[ $(docker compose ps -q traefik) == "$old_proxy" ]]
[[ $(docker compose --profile realtime ps -q realtime) == "$gateway_id" ]]
kill -0 "$stream_pid"
kill "$stream_pid"
wait "$stream_pid" 2>/dev/null || true
stream_pid=
if grep '^FAIL' stream.log; then exit 1; fi
awk '$1 != "data:" || $2 != NR-1 { exit 1 } END { if (NR < 100) exit 1 }' stream.log
echo "Persistent SSE: $(wc -l < stream.log) sequential events without reconnecting"
kill "$monitor_pid"
wait "$monitor_pid" 2>/dev/null || true
monitor_pid=
if grep -v '^200 ' traffic.log; then exit 1; fi
grep -q '^200 legacy ' traffic.log
grep -q '^200 api-green ' traffic.log
grep -q '^200 api ' traffic.log
echo "Continuous traffic: $(wc -l < traffic.log) successful requests, zero failures"
