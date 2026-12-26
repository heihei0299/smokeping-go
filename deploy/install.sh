#!/usr/bin/env bash
# One-command bare-metal install for SmokePing Go (no Docker).
# Usage: sudo ./deploy/install.sh
set -euo pipefail

ROOT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
BIN_DST=/usr/local/bin/smokeping
ETC_DIR=/etc/smokeping
CONFIG=$ETC_DIR/config.yaml
STATE_DIR=/var/lib/smokeping
SERVICE_USER=smokeping
UNIT_SRC=$ROOT_DIR/packaging/smokeping.service
UNIT_DST=/etc/systemd/system/smokeping.service

if [ "$(id -u)" -ne 0 ]; then
  echo "install.sh must run as root (sudo ./deploy/install.sh)" >&2
  exit 1
fi
if ! command -v systemctl >/dev/null 2>&1; then
  echo "systemctl not found; use the Docker deployment (make up) instead" >&2
  exit 1
fi
if [ ! -f "$ROOT_DIR/go.mod" ]; then
  echo "run install.sh from a SmokePing Go source checkout" >&2
  exit 1
fi

# Build the binary unless a fresh one was already produced by 'make build'.
if [ ! -x "$ROOT_DIR/bin/smokeping" ] || [ -n "$(find "$ROOT_DIR/cmd" "$ROOT_DIR/internal" -name '*.go' -newer "$ROOT_DIR/bin/smokeping" -print -quit 2>/dev/null)" ]; then
  if ! command -v go >/dev/null 2>&1; then
    echo "go toolchain not found; run 'make build' on a build host and copy bin/smokeping here" >&2
    exit 1
  fi
  echo "building bin/smokeping ..."
  (cd "$ROOT_DIR" && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION:-dev}" -o bin/smokeping ./cmd/smokeping)
fi

if ! id -u "$SERVICE_USER" >/dev/null 2>&1; then
  useradd --system --home-dir "$STATE_DIR" --shell /usr/sbin/nologin "$SERVICE_USER"
fi

install -d -m 0750 -o "$SERVICE_USER" -g "$SERVICE_USER" "$STATE_DIR"
install -d -m 0755 "$ETC_DIR"
if [ ! -f "$CONFIG" ]; then
  install -m 0640 -o "$SERVICE_USER" -g "$SERVICE_USER" "$ROOT_DIR/deploy/config.systemd.yaml" "$CONFIG"
  echo "installed default config at $CONFIG"
else
  echo "keeping existing config at $CONFIG"
fi

install -m 0755 "$ROOT_DIR/bin/smokeping" "$BIN_DST"
install -m 0644 "$UNIT_SRC" "$UNIT_DST"

"$BIN_DST" check --config "$CONFIG"
systemctl daemon-reload
systemctl enable --now smokeping.service
sleep 1
systemctl --no-pager --lines=5 status smokeping.service || true

if command -v curl >/dev/null 2>&1; then
  curl -fsS http://127.0.0.1:8080/healthz >/dev/null && echo "healthz: ok (http://127.0.0.1:8080/)"
else
  echo "service started; open http://127.0.0.1:8080/ (or check systemctl status smokeping.service)"
fi
