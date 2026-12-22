# Common tasks. Run `make help` for the list.
COMPOSE := docker compose -f deploy/docker-compose.yml
DEMO_COMPOSE := $(COMPOSE) -f deploy/docker-compose.demo.yml
LOADTEST_COMPOSE := $(COMPOSE) -f loadtest/docker-compose.loadtest.yml

KIND_CLUSTER := llm-gateway
K8S_NS := llm-gateway
KUBECTL := kubectl --context kind-$(KIND_CLUSTER)
HELM := helm --kube-context kind-$(KIND_CLUSTER)
ADAPTER_CHART_VERSION := 5.4.4

.PHONY: help build test lint up down seed demo real real-down loadtest web openapi k8s-images k8s-up k8s-down

help: ## Show this help
	@grep -E '^[a-z0-9-]+:.*##' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-10s %s\n", $$1, $$2}'

build: ## Build all Go packages
	go build ./...

test: ## Vet, then run all tests with the race detector (integration tests need Docker)
	go vet ./...
	go test -race -count=1 ./...

lint: ## Run golangci-lint in Docker (same as CI)
	docker run --rm -v "$(CURDIR)":/app -w /app golangci/golangci-lint:latest golangci-lint run ./...

web: ## Lint, test, type-check and build the console in Docker
	docker run --rm -v "$(CURDIR)/web":/app -w /app node:22-alpine sh -c "npm ci --no-audit --no-fund && npm run lint && npm run format:check && npm test && npm run build"

openapi: ## Lint docs/openapi.yaml in Docker (same as CI)
	docker run --rm -e REDOCLY_TELEMETRY=off -v "$(CURDIR)/docs":/docs -w /docs node:22-alpine npx -y @redocly/cli@2.98.0 lint --config redocly.yaml openapi.yaml

up: ## Start the whole stack (gateway, console, MySQL, Redis, mock provider, Prometheus, Grafana, Jaeger)
	$(COMPOSE) up --build -d
	@echo "gateway http://localhost:8080  console http://localhost:3000  grafana http://localhost:3001  jaeger http://localhost:16686"

demo: ## Start the stack in demo mode: backup provider, chaos panel and a traffic generator (display only)
	$(DEMO_COMPOSE) up --build -d
	@echo "console http://localhost:3000 (admin / admin123)  grafana http://localhost:3001  jaeger http://localhost:16686"
	@echo "Try: Requests, Topology, then Chaos > 503 outage on mock-a and watch traffic move to mock-b."

real: ## Start the gateway for real use: your own secrets, no demo data, data that survives (docs/real-provider.md)
	@deploy/real.sh up

real-down: ## Stop it and keep its data
	@deploy/real.sh down

down: ## Stop the stack and the load test extras
	$(DEMO_COMPOSE) -f loadtest/docker-compose.loadtest.yml down

seed: ## Re-run the development seed (demo org, key and providers) by restarting the gateway
	$(COMPOSE) restart gateway

loadtest: ## Run a short k6 smoke scenario (5 req/s for 20 s) against the running stack; see loadtest/results.md for the full drills
	docker run --rm -i --network llm-gateway_default -v "$(CURDIR)/loadtest:/loadtest" grafana/k6:latest run \
		-e BASE_URLS=http://gateway:8080 -e RATE=5 -e DURATION=20s /loadtest/chat.js

k8s-images: ## Build the gateway, mock provider and console images for the kind cluster
	docker build -t llm-gateway/gateway:dev --build-arg TARGET=gateway .
	docker build -t llm-gateway/mockprovider:dev --build-arg TARGET=mockprovider .
	docker build -t llm-gateway/console:dev web

k8s-up: k8s-images ## Create a local kind cluster and deploy the Helm chart and the Prometheus Adapter (no cloud services)
	kind get clusters | grep -qx $(KIND_CLUSTER) || kind create cluster --config deploy/kind/kind-config.yaml
	kind load docker-image --name $(KIND_CLUSTER) llm-gateway/gateway:dev llm-gateway/mockprovider:dev llm-gateway/console:dev
	$(HELM) repo add prometheus-community https://prometheus-community.github.io/helm-charts --force-update
	$(HELM) upgrade --install llm-gateway deploy/helm/llm-gateway -n $(K8S_NS) --create-namespace -f deploy/kind/values.yaml
	$(HELM) upgrade --install prometheus-adapter prometheus-community/prometheus-adapter --version $(ADAPTER_CHART_VERSION) \
		-n $(K8S_NS) -f deploy/helm/prometheus-adapter-values.yaml
	$(KUBECTL) -n $(K8S_NS) rollout restart deployment/gateway  # pick up rebuilt images with the same tag
	$(KUBECTL) -n $(K8S_NS) rollout status deployment/gateway --timeout=300s
	@echo "gateway http://localhost:18080  console http://localhost:13000 (placeholder login admin / admin123)"

k8s-down: ## Delete the local kind cluster and everything in it
	kind delete cluster --name $(KIND_CLUSTER)
