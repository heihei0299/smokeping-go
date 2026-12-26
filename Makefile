# Convenience targets for building, testing and deploying SmokePing Go.
VERSION ?= dev

.PHONY: build test up down logs ps health install \
	web-build web-typecheck web-test web-e2e web-dev web-clean

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/smokeping ./cmd/smokeping

test:
	go test ./...
	$(MAKE) web-test

web-build:
	cd web && npm run build

web-typecheck:
	cd web && npm run typecheck

web-test:
	cd web && npm run test

web-e2e:
	cd web && npm run test:e2e

web-dev:
	cd web && npm run dev

web-clean:
	rm -rf web/node_modules internal/web/static/dist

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
