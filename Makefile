BINARY   := takt
PKG      := ./cmd
DIST_DIR := dist
GO       := go
VERSION  ?= $(shell v=$$(git describe --tags --always --dirty 2>/dev/null); if [ -n "$$v" ]; then echo "$$v"; else echo dev; fi)

LDFLAGS     := -s -w -X main.version=$(VERSION) -X github.com/synt4xer/takt/cmd.version=$(VERSION)
BUILD_FLAGS := -trimpath -ldflags="$(LDFLAGS)"

PLATFORMS := darwin/arm64 darwin/amd64 linux/amd64 linux/arm64

.DEFAULT_GOAL := help
.PHONY: build build-pgo install release test test-race cover vet check clean help

## build: Build optimized stripped binary (./takt)
build:
	CGO_ENABLED=0 $(GO) build $(BUILD_FLAGS) -o $(BINARY) $(PKG)

## build-pgo: Build optimized binary using Profile-Guided Optimization (default.pgo if present)
build-pgo:
	CGO_ENABLED=0 $(GO) build $(BUILD_FLAGS) -pgo=auto -o $(BINARY) $(PKG)

## install: Install optimized binary to GOPATH/bin
install:
	CGO_ENABLED=0 $(GO) install $(BUILD_FLAGS) $(PKG)

## release: Cross-compile optimized static binaries into dist/
release:
	@mkdir -p $(DIST_DIR)
	@for target in $(PLATFORMS); do \
		os=$${target%/*}; \
		arch=$${target#*/}; \
		out="$(DIST_DIR)/$(BINARY)-$$os-$$arch"; \
		echo "Building $$out..."; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch $(GO) build $(BUILD_FLAGS) -o "$$out" $(PKG) || exit 1; \
	done

## test: Run Go test suite
test:
	$(GO) test -count=1 ./...

## test-race: Run Go test suite with race detector
test-race:
	$(GO) test -race -count=1 ./...

## cover: Generate coverage profile and print function summary
cover:
	$(GO) test -race -coverprofile=coverage.out -count=1 ./...
	$(GO) tool cover -func=coverage.out | tail -n 1

## vet: Run go vet
vet:
	$(GO) vet ./...

## check: Run vet and race-enabled tests
check: vet test-race

## clean: Remove built binary, coverage output, and dist artifacts
clean:
	rm -rf $(BINARY) coverage.out $(DIST_DIR)

## help: Show available Makefile targets
help:
	@awk 'BEGIN {FS = ":.*##"; printf "Usage: make <target>\n\nTargets:\n"} \
		/^## [a-zA-Z0-9_-]+:/ { \
			sub(/^## /, ""); \
			split($$0, parts, ": "); \
			printf "  %-12s %s\n", parts[1], parts[2] \
		}' $(MAKEFILE_LIST)
