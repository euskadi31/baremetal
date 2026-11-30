# Developer entry points. Everything here runs locally with no credentials.
# Tools (golangci-lint, govulncheck) are installed separately; see docs/development.md.

GO        ?= go
BIN       ?= bin/baremetal
VERSION   ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT    ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE      ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS   := -s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.date=$(DATE)

.PHONY: all gates build test race cover lint vet fmt fmt-check vuln e2e tidy verify cross shell-test help

all: fmt-check vet lint test

gates: ## every CI gate, locally (run before pushing; see CLAUDE.md)
	./scripts/gates.sh

help: ## list targets
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | sed 's/:.*## /\t/'

build: ## build ./bin/baremetal for this machine (CGO disabled)
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $(BIN) ./cmd/baremetal

test: ## unit and local integration tests (no network, no credentials)
	$(GO) test ./...

race: ## tests with the race detector
	$(GO) test -race ./...

e2e: ## end-to-end tests against the local fake GitHub service
	$(GO) test -race -count=1 ./test/e2e/...

cover: ## tests + coverage thresholds (scripts/coverage.sh)
	./scripts/coverage.sh

lint: ## golangci-lint (v2)
	golangci-lint run ./...

vet: ## go vet
	$(GO) vet ./...

fmt: ## format code
	gofmt -w .
	goimports -w -local github.com/euskadi31/baremetal .

fmt-check: ## fail if code is not formatted
	@out="$$(gofmt -l .)"; if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

vuln: ## govulncheck
	govulncheck ./...

tidy: ## go mod tidy
	$(GO) mod tidy

verify: ## go mod verify
	$(GO) mod verify

cross: ## compile for every release platform
	@for t in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64; do \
	  os=$${t%/*}; arch=$${t#*/}; echo "build $$os/$$arch"; \
	  CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch $(GO) build -trimpath -o /dev/null ./cmd/baremetal || exit 1; \
	done

shell-test: ## installer script tests (needs python3 for a local HTTP server)
	./scripts/test-install.sh
