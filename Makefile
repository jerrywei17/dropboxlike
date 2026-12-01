# Local development entry points. See docs/design.md §12.3.

SHELL := /bin/bash
GO    ?= go
DC    := docker compose -f deploy/compose.yaml --env-file .env
VERSION ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo dev)
# Load .env into the environment of host-run commands.
WITH_ENV := set -a && source ./.env && set +a &&

.PHONY: help deps up down clean logs ps migrate run-api run-notify run-worker build-admin admin \
        build build-client image test test-integration vet fmt fmt-check proto proto-tools \
        web-install web-dev web-build test-web \
        kind-up kind-down k8s-render k8s-forward smoke \
        demo-config demo-creds demo-deploy demo-forward demo-start demo-stop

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

# Web client (design.md §7.9). The server embeds web/dist, so run web-build
# before build / run-api to get the current app; web-dev serves it with hot
# reload on :5173 and proxies /api to run-api.
web/node_modules: web/package.json web/pnpm-lock.yaml
	cd web && pnpm install --frozen-lockfile
	@touch $@

web-install: web/node_modules ## Install the web client's npm dependencies (pnpm)

web-dev: web/node_modules ## Vite dev server on :5173 (needs make run-api, run-notify)
	cd web && pnpm dev

web-build: web/node_modules ## Build the web client into web/dist (embedded by the api role)
	cd web && pnpm build

test-web: web/node_modules ## Web client tests (FastCDC against the Go golden file, paths)
	cd web && pnpm test

build: ## Build the server binary into bin/
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "-X main.version=$(VERSION)" -o bin/server ./cmd/server

build-client: ## Build the desktop client into bin/
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "-X main.version=$(VERSION)" -o bin/client ./cmd/client

build-admin: ## Build the operators' CLI into bin/
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "-X main.version=$(VERSION)" -o bin/admin ./cmd/admin

admin: .env ## Run the admin CLI on the host, e.g. make admin ARGS="user show a@example.com"
	$(WITH_ENV) $(GO) run ./cmd/admin $(ARGS)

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

# Generated code in proto/ is committed, so only changing a .proto needs this.
proto-tools: ## Install buf and the protoc-gen-go / grpc-gateway plugins into $(go env GOPATH)/bin
	$(GO) install github.com/bufbuild/buf/cmd/buf@v1.75.0
	$(GO) install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.12
	$(GO) install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.6.2
	$(GO) install github.com/grpc-ecosystem/grpc-gateway/v2/protoc-gen-grpc-gateway@v2.34.0

proto: ## Lint and regenerate Go code from proto/ (needs `make proto-tools`)
	PATH="$$($(GO) env GOPATH)/bin:$$PATH" buf lint
	PATH="$$($(GO) env GOPATH)/bin:$$PATH" buf generate

fmt-check: ## Fail if any file is not gofmt-ed
	@out=$$(gofmt -l .); if [ -n "$$out" ]; then echo "not gofmt-ed:"; echo "$$out"; exit 1; fi

# Kubernetes (design.md §12.8). kind (`go install sigs.k8s.io/kind@latest`)
# checks the manifests locally; demo is the low-cost GKE environment (§12.7).
# Both are reached through port-forwards on compose's ports: run `make down`
# and stop run-api / run-notify first.
KIND_CLUSTER ?= dbx
KIND_CONTEXT := kind-$(KIND_CLUSTER)
# A dirty tree gets a fresh tag, so a redeploy really rolls out the new image.
IMAGE_TAG    := $(VERSION)$(shell git diff --quiet HEAD 2>/dev/null || echo "-dirty-$$(date +%s)")
TF_DEMO      := terraform -chdir=deploy/terraform/demo
tf_out        = $(shell $(TF_DEMO) output -raw $(1))

k8s-render: ## Render every overlay (checks the manifests; demo with example names)
	kubectl kustomize deploy/k8s/overlays/local >/dev/null
	@# demo reads gcp.env / backup.env (not committed): render a copy that has the examples.
	@mkdir -p .dev/k8s-render && cp -r deploy/k8s/. .dev/k8s-render/ && \
	  for f in gcp backup; do src=deploy/k8s/overlays/demo/$$f.env; \
	    if [ -f $$src ]; then cp $$src .dev/k8s-render/overlays/demo/; else cp $$src.example .dev/k8s-render/overlays/demo/$$f.env; fi; done && \
	  kubectl kustomize .dev/k8s-render/overlays/demo >/dev/null
	@echo "overlays render"

kind-up: ## Create the kind cluster (if needed), build and load the image, deploy overlays/local
	kind get clusters | grep -qx $(KIND_CLUSTER) || kind create cluster --name $(KIND_CLUSTER) --wait 2m
	docker build --build-arg VERSION=$(VERSION) -t dbx-server:$(IMAGE_TAG) .
	kind load docker-image --name $(KIND_CLUSTER) dbx-server:$(IMAGE_TAG)
	KUBE_CONTEXT=$(KIND_CONTEXT) deploy/k8s/deploy.sh local dbx-server:$(IMAGE_TAG)

kind-down: ## Delete the kind cluster
	kind delete cluster --name $(KIND_CLUSTER)

k8s-forward: ## Port-forward the kind deployment to localhost (8080, 8443, 8081, 9000)
	KUBE_CONTEXT=$(KIND_CONTEXT) deploy/k8s/forward.sh local

smoke: build-client ## Two-device smoke test against whatever runs on localhost (up, k8s-forward, demo-forward)
	deploy/smoke.sh bin/client

demo-config: ## Write overlays/demo/{gcp,backup}.env from the Terraform outputs
	printf 'DBX_BLOB_BUCKET=%s\nDBX_BLOB_SIGNER=%s\n' "$(call tf_out,blocks_bucket)" "$(call tf_out,server_sa)" > deploy/k8s/overlays/demo/gcp.env
	printf 'BACKUP_BUCKET=%s\nBACKUP_SA=%s\n' "$(call tf_out,backup_bucket)" "$(call tf_out,backup_sa)" > deploy/k8s/overlays/demo/backup.env

demo-creds: ## Add the demo cluster to kubectl (context name: see `kubectl config get-contexts`)
	gcloud container clusters get-credentials $(call tf_out,cluster_name) --zone $(call tf_out,zone) --project $(call tf_out,project_id)

demo-deploy: ## Build and push the image to Artifact Registry, deploy overlays/demo
	@test -f deploy/k8s/overlays/demo/gcp.env || { echo "run make demo-config first"; exit 1; }
	$(eval REPO := $(call tf_out,image_repo))
	gcloud auth configure-docker $(firstword $(subst /, ,$(REPO))) --quiet
	docker build --build-arg VERSION=$(VERSION) -t $(REPO):$(IMAGE_TAG) .
	docker push $(REPO):$(IMAGE_TAG)
	KUBE_CONTEXT=$(call tf_out,kube_context) GCP_PROJECT=$(call tf_out,project_id) deploy/k8s/deploy.sh demo $(REPO):$(IMAGE_TAG)

demo-forward: ## Port-forward the demo deployment to localhost (8080, 8443, 8081)
	KUBE_CONTEXT=$(call tf_out,kube_context) deploy/k8s/forward.sh demo

demo-start: ## Scale the demo node pool to 1 node (takes 3-5 minutes to be ready)
	gcloud container clusters resize $(call tf_out,cluster_name) --node-pool $(call tf_out,node_pool) --num-nodes 1 --zone $(call tf_out,zone) --project $(call tf_out,project_id) --quiet

demo-stop: ## Scale the demo node pool to 0 (only disks and storage are billed)
	gcloud container clusters resize $(call tf_out,cluster_name) --node-pool $(call tf_out,node_pool) --num-nodes 0 --zone $(call tf_out,zone) --project $(call tf_out,project_id) --quiet
