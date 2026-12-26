# Convenience targets for building, testing and deploying SmokePing Go.
VERSION ?= dev

.PHONY: build test test-js up down logs ps health install

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/smokeping ./cmd/smokeping

test:
	go test ./...
	node --test internal/web/jstest/app.test.cjs

test-js:
	node --test internal/web/jstest/app.test.cjs

# One-command Docker deployment (build image, start service, keep data in a volume).
up:
	VERSION=$(VERSION) docker compose up -d --build

down:
	docker compose down

logs:
	docker compose logs -f --tail=200

ps:
	docker compose ps

health:
	curl -fsS "http://127.0.0.1:$${SMOKEPING_PORT:-8080}/healthz"

# Bare-metal install without Docker (requires root and systemd).
install:
	./deploy/install.sh
