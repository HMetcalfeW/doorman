.DEFAULT_GOAL := help

.PHONY: help lint build test clean

help: ## Show available targets
	@awk 'BEGIN {FS = ":.*##[ \t]*"} /^[a-zA-Z0-9_-]+:.*##/ {printf "  %-10s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

bin/custom-gcl: .custom-gcl.yml
	@command -v golangci-lint >/dev/null 2>&1 || { echo "golangci-lint is required; install v2 from https://golangci-lint.run/docs/welcome/install/" >&2; exit 1; }
	mkdir -p bin
	golangci-lint custom

lint: bin/custom-gcl ## Build custom golangci-lint binary and run linters
	./bin/custom-gcl run

build: ## Build static binaries (CGO_ENABLED=0)
	CGO_ENABLED=0 go build ./...

test: ## Run tests with race detector and coverage
	go test -race -cover ./...

clean: ## Remove generated binaries and coverage artifacts
	rm -rf bin coverage.out
