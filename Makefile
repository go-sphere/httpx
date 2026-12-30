# Without pipefail a failing `go list` in a pipe goes unnoticed.
SHELL := /usr/bin/env bash -o pipefail

# Pinned here so that CI and local runs use the same version.
GOLANGCI_LINT_VERSION ?= v2.15.0

GO ?= go
GOLANGCI_LINT ?= $(GO) run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)
# nilaway has no releases, so this follows its latest commit.
NILAWAY ?= $(GO) run go.uber.org/nilaway/cmd/nilaway@latest

# Build against the versions in go.mod, not a surrounding go.work.
export GOWORK := off

.DEFAULT_GOAL := check

.PHONY: deps-update tidy tidy-check fmt build test test-race lint check verify api-compat golden help

# GOPRIVATE skips the module proxy, which lags behind freshly pushed tags.
deps-update: export GOPRIVATE := github.com/go-sphere/*
deps-update:
	$(GO) mod tidy
	$(GO) list -m -f '{{if not (or .Main .Indirect .Replace)}}{{.Path}}{{end}}' all | xargs -r $(GO) get -u
	$(GO) mod tidy

tidy:
	$(GO) mod tidy

# Changes nothing: fails if go.mod or go.sum is not tidy.
tidy-check:
	$(GO) mod tidy -diff

fmt:
	$(GOLANGCI_LINT) fmt --no-config --enable gofmt --enable goimports

build:
	$(GO) build ./...

test:
	$(GO) test ./...

test-race:
	$(GO) test -race ./...

# Rewrites the shared response contracts from stdx, the reference adapter, then
# verifies it against what was written.
golden:
	HTTPX_UPDATE_GOLDEN=1 $(GO) test -run '^TestConformance$$' -count=1 ./stdx
	$(GO) test -run '^TestConformance$$' -count=1 ./stdx

lint:
	$(GOLANGCI_LINT) fmt --no-config --enable gofmt --enable goimports --diff
	$(GO) vet ./...
	$(GOLANGCI_LINT) run --no-config
	$(NILAWAY) ./...

check: tidy-check lint test test-race

verify: check api-compat

api-compat:
	GO="$(GO)" ./scripts/check-api-compat.sh

help:
	@printf '%s\n' \
	  'Targets:' \
	  '  deps-update                 update direct dependencies' \
	  '  tidy | tidy-check           tidy the module | check that it is tidy (no writes)' \
	  '  fmt                         format the code' \
	  '  build                       compile every package' \
	  '  test | test-race            run the tests' \
	  '  lint                        check formatting, vet, golangci-lint and nilaway' \
	  '  check                       run dependency, lint, test, and race checks' \
	  '  verify                      run check plus API compatibility validation' \
	  '  api-compat                  compare public APIs with the baseline tag' \
	  '  golden                      rewrite and verify the shared response contracts'
