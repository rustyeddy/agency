# Build output goes to build/.
GO      ?= go
INSTALL_DIR ?= $(HOME)/go/bin
VERSION := $(shell git describe --tags --match 'v[0-9]*.[0-9]*.[0-9]*' --always --dirty 2>/dev/null)
LDFLAGS := -X github.com/rustyeddy/agency/internal/version.gitDescribe=$(VERSION)

.DEFAULT_GOAL := build
.PHONY: help build install test vet fmt-check check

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
	@out=$$(gofmt -l accounting cmd internal engine examples github workflows); \
	if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

check: fmt-check vet test ## Run every check
