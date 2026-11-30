# Local development entry points. See docs/design.md §12.3.

SHELL := /bin/bash
GO    ?= go
DC    := docker compose -f deploy/compose.yaml --env-file .env
VERSION ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo dev)
# Load .env into the environment of host-run commands.
WITH_ENV := set -a && source ./.env && set +a &&

.PHONY: help deps up down clean logs ps migrate run-api run-notify run-worker \
        build image test test-integration vet fmt fmt-check

help: ## List targets
	@grep -hE '^[a-zA-Z_-]+:.*## ' $(MAKEFILE_LIST) | awk 'BEGIN{FS=":.*## "}{printf "  %-17s %s\n",$$1,$$2}'

.env:
	cp .env.example .env
	@echo "created .env from .env.example"

deps: .env ## Start postgres, redis, minio and apply migrations (services run on the host)
	$(DC) up -d --wait postgres redis minio
	$(DC) run --rm --build migrate

up: .env ## Start everything in containers, including api / notify / worker
	$(DC) --profile app up -d --build --wait

down: ## Stop all containers (data volumes are kept)
	$(DC) --profile app down

clean: ## Stop all containers and delete data volumes
	$(DC) --profile app down -v

logs: ## Follow container logs
	$(DC) --profile app logs -f

ps: ## Show container status
	$(DC) --profile app ps

migrate: .env ## Apply migrations from the host
	$(WITH_ENV) $(GO) run ./cmd/server migrate up

run-api: .env ## Run the api role on the host (needs `make deps`)
	$(WITH_ENV) DBX_HTTP_ADDR=:8080 $(GO) run ./cmd/server api

run-notify: .env ## Run the notify role on the host
	$(WITH_ENV) DBX_HTTP_ADDR=:8081 $(GO) run ./cmd/server notify

run-worker: .env ## Run all worker jobs on the host
	$(WITH_ENV) DBX_HTTP_ADDR=:8082 $(GO) run ./cmd/server worker all

build: ## Build the server binary into bin/
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "-X main.version=$(VERSION)" -o bin/server ./cmd/server

image: ## Build the server container image
	docker build --build-arg VERSION=$(VERSION) -t dropboxlike-server:$(VERSION) .

test: ## Unit tests (no external services)
	$(GO) test -race ./...

# Integration tests run against the `make deps` containers. Migrations are
# tested in a separate throwaway database because the test drops all tables.
test-integration: .env ## Unit + integration tests against `make deps`
	$(DC) exec -T postgres sh -c 'psql -U dbx -d dbx -tAc "SELECT 1 FROM pg_database WHERE datname = '\''dbx_test'\''" | grep -q 1 || createdb -U dbx dbx_test'
	$(WITH_ENV) DBX_TEST_S3=1 DBX_TEST_DATABASE_URL=postgres://dbx:dbx@localhost:5432/dbx_test \
		$(GO) test -race -count=1 ./...

vet: ## go vet
	$(GO) vet ./...

fmt: ## gofmt all files
	gofmt -w .

fmt-check: ## Fail if any file is not gofmt-ed
	@out=$$(gofmt -l .); if [ -n "$$out" ]; then echo "not gofmt-ed:"; echo "$$out"; exit 1; fi
