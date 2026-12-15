# Common tasks. Run `make help` for the list.
COMPOSE := docker compose -f deploy/docker-compose.yml
DEMO_COMPOSE := $(COMPOSE) -f deploy/docker-compose.demo.yml
LOADTEST_COMPOSE := $(COMPOSE) -f loadtest/docker-compose.loadtest.yml

.PHONY: help build test lint up down seed demo loadtest web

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

demo: ## Start the stack in demo mode: backup provider, chaos panel and a traffic generator (display only)
	$(DEMO_COMPOSE) up --build -d
	@echo "console http://localhost:3000 (admin / admin123)  jaeger http://localhost:16686"
	@echo "Try: Live Traffic, Topology, then Chaos > 503 outage on mock-a and watch traffic move to mock-b."

down: ## Stop the stack and the load test extras
	$(DEMO_COMPOSE) -f loadtest/docker-compose.loadtest.yml down

seed: ## Re-run the development seed (demo org, key and providers) by restarting the gateway
	$(COMPOSE) restart gateway

loadtest: ## Run a short k6 smoke scenario (5 req/s for 20 s) against the running stack; see loadtest/results.md for the full drills
	docker run --rm -i --network deploy_default -v "$(CURDIR)/loadtest:/loadtest" grafana/k6:latest run \
		-e BASE_URLS=http://gateway:8080 -e RATE=5 -e DURATION=20s /loadtest/chat.js
