# Build output goes to build/ because bin/ holds tracked scripts.
GO      ?= go
VERSION := $(shell git describe --tags --match 'v[0-9]*.[0-9]*.[0-9]*' --always --dirty 2>/dev/null)
LDFLAGS := -X github.com/rustyeddy/agency/internal/version.gitDescribe=$(VERSION)
export PYTHONDONTWRITEBYTECODE := 1

.PHONY: build test vet fmt-check test-python test-node check

build:
	$(GO) build -ldflags '$(LDFLAGS)' -o build/agency ./cmd/agency

test:
	$(GO) test -race -count=1 ./...

vet:
	$(GO) vet ./...

fmt-check:
	@out=$$(gofmt -l cmd internal); \
	if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

# The launcher tests, as documented in README.md. The plugin HTTP adapter tests
# need the fastapi package and are skipped, with a message, when it is missing.
test-python:
	python3 -m unittest discover -s bin -p 'test_sdlc*.py'
	@if python3 -c 'import fastapi' 2>/dev/null; then \
		python3 -m unittest discover -s plugins/sdlc-launcher; \
	else echo "skipping plugins/sdlc-launcher Python tests: fastapi is not installed"; fi

test-node:
	node --experimental-vm-modules plugins/sdlc-launcher/test_desktop.mjs

check: fmt-check vet test test-python test-node
