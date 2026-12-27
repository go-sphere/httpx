GO ?= go
GOLANGCI_LINT ?= golangci-lint
NILAWAY ?= nilaway

# Build against the versions in go.mod, not a surrounding go.work.
export GOWORK := off

.DEFAULT_GOAL := check

.PHONY: deps-update tidy tidy-check fmt build test test-race lint check verify api-compat golden tag tag-delete help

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

tag:
	@test -n "$(TAG)" || { echo "TAG is required: make tag TAG=v0.0.1"; exit 1; }
	@test -z "$$(git status --porcelain)" || { echo "working tree is dirty; commit or stash changes before tagging"; exit 1; }
	git tag -s "$(TAG)" -m "$(TAG)"
	git push origin "$(TAG)"

tag-delete:
	@test -n "$(TAG)" || { echo "TAG is required: make tag-delete TAG=v0.0.1"; exit 1; }
	-git tag -d $(TAG)
	-git push origin --delete $(TAG)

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
	  '  golden                      rewrite and verify the shared response contracts' \
	  '  tag TAG=v0.0.1              create and push the release tag' \
	  '  tag-delete TAG=v0.0.1       delete the local and remote tag'
