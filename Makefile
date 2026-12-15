# Common tasks. Run `make help` for the list.
COMPOSE := docker compose -f deploy/docker-compose.yml
LOADTEST_COMPOSE := $(COMPOSE) -f loadtest/docker-compose.loadtest.yml

.PHONY: help build test lint up down seed loadtest web

help: ## Show this help
	@grep -E '^[a-z-]+:.*##' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-10s %s\n", $$1, $$2}'

build: ## Build all Go packages
	go build ./...

test: ## Vet, then run all tests with the race detector (integration tests need Docker)
	go vet ./...
	go test -race -count=1 ./...

lint: ## Run golangci-lint in Docker (same as CI)
	docker run --rm -v "$(CURDIR)":/app -w /app golangci/golangci-lint:latest golangci-lint run ./...

web: ## Type-check and build the console in Docker
	docker run --rm -v "$(CURDIR)/web":/app -w /app node:22-alpine sh -c "npm ci --no-audit --no-fund && npm run lint && npm run format:check && npm run build"

up: ## Start the whole stack (gateway, console, MySQL, Redis, mock provider, Prometheus, Jaeger)
	$(COMPOSE) up --build -d
	@echo "gateway http://localhost:8080  console http://localhost:3000  jaeger http://localhost:16686"

down: ## Stop the stack and the load test extras
	$(LOADTEST_COMPOSE) down

seed: ## Re-run the development seed (demo org, key and providers) by restarting the gateway
	$(COMPOSE) restart gateway

loadtest: ## Run the default k6 scenario (200 req/s for 20 s) against the running stack
	$(LOADTEST_COMPOSE) up --build -d gateway-2 gateway-3 mockprovider-b
	docker run --rm -i --network deploy_default -v "$(CURDIR)/loadtest:/loadtest" grafana/k6:latest run \
		-e BASE_URLS=http://gateway:8080 -e RATE=200 -e DURATION=20s /loadtest/chat.js
