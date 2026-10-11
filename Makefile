# Reduit Makefile
#
# Common targets:
#   make build      compile the reduit binary into ./bin/reduit
#   make test       go test -race ./...
#   make fmt        gofmt + goimports (rewrites)
#   make fmtcheck   fail if any file is not gofmt-clean (CI gate)
#   make lint       gofmt check + go vet + pinned staticcheck
#   make ci         everything CI runs: lint + race tests
#   make check      alias for ci (lint + race tests)
#   make tidy       go mod tidy
#   make run        build and launch the TUI (./bin/reduit tui)
#   make docker     build the deployment Docker image

GO         ?= go
PKG         := github.com/joestump/reduit
BIN_DIR     := bin
BINARY      := $(BIN_DIR)/reduit
VERSION     ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "0.1.0-dev")
LDFLAGS     := -X $(PKG)/internal/cli.Version=$(VERSION)
DOCKER_IMG  ?= gitea.stump.rocks/stump.wtf/reduit
DOCKER_TAG  ?= $(VERSION)

# Static-analysis linter, pinned to match .github/workflows/ci.yml (the
# Gitea side runs this same target via `make ci`, so the pin lives here).
# STATICCHECK_TOOLCHAIN forces staticcheck to build with the go.mod
# toolchain; under GOTOOLCHAIN=auto it can build with an older Go than
# this module's floor and then refuse to analyze.
#
# The pin is a floor on the Go release staticcheck can READ, not just a
# version preference: staticcheck parses the compiler's export data, and
# a release predating the toolchain fails every package with "export data
# version N is greater than maximum supported version M" rather than
# reporting findings. 2025.1.1 cannot read Go 1.27's format, so the
# toolchain here may only advance when STATICCHECK_VERSION grows a
# reader for the new format's export data.
#
# @joestump-agent 10/11/2026 - go1.27.2 ships export data v5, which
#   2026.2.1 — still the newest staticcheck release — cannot read, so
#   the linter is held on go1.27.1 by hand instead of tracking go.mod's
#   toolchain line. Revisit when a staticcheck release parses v5.
STATICCHECK_VERSION   ?= 2026.2.1
STATICCHECK_TOOLCHAIN ?= go1.27.1

.PHONY: all
all: fmt lint test build

# ci reproduces the .gitea/workflows/ci.yaml gate locally: the same
# gofmt check, go vet, staticcheck, and race tests CI runs on every PR.
.PHONY: ci
ci: lint test

# check is the house-convention alias for ci so every repo exposes the
# same test/lint/check trio.
.PHONY: check
check: ci

.PHONY: build
build:
	@mkdir -p $(BIN_DIR)
	$(GO) build -ldflags '$(LDFLAGS)' -o $(BINARY) ./cmd/reduit

.PHONY: test
test:
	$(GO) test -race -count=1 ./...

.PHONY: cover
cover:
	$(GO) test -race -count=1 -coverprofile=coverage.out ./...
	$(GO) tool cover -func=coverage.out | tail -1

.PHONY: fmt
fmt:
	$(GO) fmt ./...
	@command -v goimports >/dev/null 2>&1 && goimports -w . || true

# fmtcheck is the read-only CI gate: it fails if any file is not
# gofmt-clean instead of rewriting. `make fmt` is the fix.
.PHONY: fmtcheck
fmtcheck:
	@unformatted=$$(gofmt -l .); \
	if [ -n "$$unformatted" ]; then \
	  echo "These files are not gofmt-formatted:"; \
	  echo "$$unformatted"; \
	  echo "Run 'make fmt' to fix."; \
	  exit 1; \
	fi

# lint mirrors .gitea/workflows/ci.yaml: gofmt check, go vet, and the
# pinned staticcheck. Uses `go run ...@version` so no separate install
# step is needed and the version stays pinned.
.PHONY: lint
lint: fmtcheck
	$(GO) vet ./...
	GOTOOLCHAIN=$(STATICCHECK_TOOLCHAIN) $(GO) run honnef.co/go/tools/cmd/staticcheck@$(STATICCHECK_VERSION) ./...

.PHONY: tidy
tidy:
	$(GO) mod tidy

.PHONY: run
run: build
	./$(BINARY) tui

.PHONY: clean
clean:
	rm -rf $(BIN_DIR) coverage.out

.PHONY: docker
docker:
	docker build -t $(DOCKER_IMG):$(DOCKER_TAG) -f deploy/docker/Dockerfile .

.PHONY: help
help:
	@grep -E '^\.PHONY|^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | grep -v '\.PHONY' || true
