# Build output goes to build/; the tracked launcher scripts live under launcher/.
GO      ?= go
INSTALL_DIR ?= $(HOME)/go/bin
VERSION := $(shell git describe --tags --match 'v[0-9]*.[0-9]*.[0-9]*' --always --dirty 2>/dev/null)
LDFLAGS := -X github.com/rustyeddy/agency/internal/version.gitDescribe=$(VERSION)
export PYTHONDONTWRITEBYTECODE := 1

.DEFAULT_GOAL := build
.PHONY: help build install test vet fmt-check test-python test-node check

help: ## List the targets
	@awk -F':.*## ' '/^[a-z-]+:.*## /{printf "%-12s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

build: ## Build build/agency
	$(GO) build -ldflags '$(LDFLAGS)' -o build/agency ./cmd/agency

install: build ## Copy build/agency to INSTALL_DIR (default ~/go/bin)
	mkdir -p "$(INSTALL_DIR)"
	install -m 0755 build/agency "$(INSTALL_DIR)/"

test: ## Run the Go tests
	$(GO) test -race -count=1 ./...

vet: ## Run go vet
	$(GO) vet ./...

fmt-check: ## Fail if gofmt would change files
	@out=$$(gofmt -l cmd internal); \
	if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

# The launcher tests, as documented in README.md. The plugin HTTP adapter tests
# need the fastapi package and are skipped, with a message, when it is missing.
test-python: ## Run the Python tests
	python3 -m unittest discover -s launcher -p 'test_*.py'
	@if python3 -c 'import fastapi' 2>/dev/null; then \
		python3 -m unittest discover -s runtimes/hermes/plugins/sdlc-launcher; \
	else echo "skipping sdlc-launcher Python tests: fastapi is not installed"; fi

test-node: ## Run the Node test
	node --experimental-vm-modules runtimes/hermes/plugins/sdlc-launcher/test_desktop.mjs

check: fmt-check vet test test-python test-node ## Run every check
