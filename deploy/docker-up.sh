#!/usr/bin/env bash
# One-command Docker Compose deployment for SmokePing Go.
# Builds the image, starts the stack, waits for /healthz, and prints the URL.
# Usage: ./deploy/docker-up.sh
#        SMOKEPING_PORT=9090 ./deploy/docker-up.sh
set -euo pipefail

cd "$(dirname "$0")/.."

if ! command -v docker >/dev/null 2>&1; then
  echo "docker is required" >&2
  exit 1
fi
if ! docker compose version >/dev/null 2>&1; then
  echo "the docker compose plugin is required" >&2
  exit 1
fi

PORT="${SMOKEPING_PORT:-8080}"
export SMOKEPING_PORT="$PORT"
export VERSION="${VERSION:-dev}"

docker compose up -d --build

if ! command -v curl >/dev/null 2>&1; then
  echo "SmokePing Go started on 127.0.0.1:${PORT} (curl not found; skipping health check)"
  exit 0
fi

for _ in $(seq 1 30); do
  if curl -fsS "http://127.0.0.1:${PORT}/healthz" >/dev/null 2>&1; then
    echo "SmokePing Go is up: http://127.0.0.1:${PORT}/"
    exit 0
  fi
  sleep 2
done

echo "health check did not pass within 60s; recent logs:" >&2
docker compose logs --tail=50 >&2 || true
exit 1
