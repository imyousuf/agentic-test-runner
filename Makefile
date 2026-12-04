.PHONY: build web extension extension-test install clean test lint fmt help \
	build-linux-amd64 build-linux-arm64 \
	build-darwin-amd64 build-darwin-arm64 \
	build-windows-amd64 build-windows-arm64 \
	build-all install-deps-linux

# Binary name
BINARY_NAME=atr
# Version information (all overridable by CI)
#
# A version that is not a tag -- a fork, or a clone without the "dev" tag --
# is a bare hash, which the updater would read as a stable release and replace
# with the latest one. So it is marked as a development build.
VERSION?=$(shell v=$$(git describe --tags --always --dirty 2>/dev/null) || v=; \
	case "$$v" in (v[0-9]*|dev*) echo "$$v";; ("") echo dev;; (*) echo "dev-$$v";; esac)
COMMIT?=$(shell git rev-parse HEAD 2>/dev/null || echo "unknown")
BUILD_DATE?=$(shell date -u +%Y-%m-%dT%H:%M:%SZ)
# Build directory
BUILD_DIR=bin

# Go parameters
GOCMD=go
GOBUILD=$(GOCMD) build
GOCLEAN=$(GOCMD) clean
GOTEST=$(GOCMD) test
GOGET=$(GOCMD) get
GOMOD=$(GOCMD) mod
GOFMT=gofmt

# Build flags
#
# The version variables live in internal/cli, not package main. Setting
# -X main.version here would be silently ignored by the linker.
CLI_PKG=github.com/imyousuf/agentic-test-runner/internal/cli
LDFLAGS=-ldflags "-s -w \
	-X $(CLI_PKG).Version=$(VERSION) \
	-X $(CLI_PKG).Commit=$(COMMIT) \
	-X $(CLI_PKG).BuildDate=$(BUILD_DATE)"

# bin/ as an order-only prerequisite. The Makefile needs a POSIX shell (on
# Windows, the sh of Git for Windows, which CI and the release run it under):
# the version stamping above, and the cross-compile targets below, use one.
$(BUILD_DIR):
	mkdir $(BUILD_DIR)

# Default target
all: build

## web: Build the live view web application into web/dist (needs Node 22+)
##      web/dist is committed: run this after changing web/src, and commit it.
#
# npm ci every time, not only when node_modules is missing: after a change to
# package-lock.json a build from the old modules differs from CI's, and the
# web-assets check fails for no visible reason.
web:
	cd web && npm ci --no-audit --no-fund
	cd web && npm run build

# web/dist is committed, so //go:embed is satisfied on a fresh clone with no
# Node, and it is built here only when it is missing. It is not rebuilt when
# web/src is newer: a checkout writes files in no useful order, so on a fresh
# clone the sources look newer than the build, and every build -- the release
# runners' included -- would run npm. After changing web/src, run "make web"
# and commit the result; CI's web-assets job fails if that was forgotten.
web/dist/index.html:
	@$(MAKE) web

## extension: Package the browser extension (extension/) into bin/atr-extension-<version>.zip
##            reproducibly: same sources, same bytes. Load extension/ unpacked for development.
extension: | $(BUILD_DIR)
	$(GOCMD) run ./internal/tools/packext extension $(BUILD_DIR)

## extension-test: Test the extension's own logic (needs Node 18+; no packages)
extension-test:
	node --test extension/test/*.test.js

## build: Build the binary (run "make web" first: web/dist is embedded)
build: web/dist/index.html | $(BUILD_DIR)
	$(GOBUILD) $(LDFLAGS) -o $(BUILD_DIR)/$(BINARY_NAME) ./cmd/atr

## install: Install the binary to GOPATH/bin
install: web/dist/index.html
	$(GOBUILD) $(LDFLAGS) -o $(shell go env GOPATH)/bin/$(BINARY_NAME) ./cmd/atr

## build-linux-amd64: Build for Linux x86_64
build-linux-amd64: web/dist/index.html
	@mkdir -p $(BUILD_DIR)/linux-amd64
	GOOS=linux GOARCH=amd64 $(GOBUILD) $(LDFLAGS) -o $(BUILD_DIR)/linux-amd64/$(BINARY_NAME) ./cmd/atr
	tar -czf $(BUILD_DIR)/$(BINARY_NAME)_linux_amd64.tar.gz -C $(BUILD_DIR)/linux-amd64 $(BINARY_NAME)
	@rm -rf $(BUILD_DIR)/linux-amd64

## build-linux-arm64: Build for Linux ARM64
build-linux-arm64: web/dist/index.html
	@mkdir -p $(BUILD_DIR)/linux-arm64
	GOOS=linux GOARCH=arm64 $(GOBUILD) $(LDFLAGS) -o $(BUILD_DIR)/linux-arm64/$(BINARY_NAME) ./cmd/atr
	tar -czf $(BUILD_DIR)/$(BINARY_NAME)_linux_arm64.tar.gz -C $(BUILD_DIR)/linux-arm64 $(BINARY_NAME)
	@rm -rf $(BUILD_DIR)/linux-arm64

## build-darwin-amd64: Build for macOS x86_64
build-darwin-amd64: web/dist/index.html
	@mkdir -p $(BUILD_DIR)/darwin-amd64
	GOOS=darwin GOARCH=amd64 $(GOBUILD) $(LDFLAGS) -o $(BUILD_DIR)/darwin-amd64/$(BINARY_NAME) ./cmd/atr
	tar -czf $(BUILD_DIR)/$(BINARY_NAME)_darwin_amd64.tar.gz -C $(BUILD_DIR)/darwin-amd64 $(BINARY_NAME)
	@rm -rf $(BUILD_DIR)/darwin-amd64

## build-darwin-arm64: Build for macOS ARM64 (Apple Silicon)
build-darwin-arm64: web/dist/index.html
	@mkdir -p $(BUILD_DIR)/darwin-arm64
	GOOS=darwin GOARCH=arm64 $(GOBUILD) $(LDFLAGS) -o $(BUILD_DIR)/darwin-arm64/$(BINARY_NAME) ./cmd/atr
	tar -czf $(BUILD_DIR)/$(BINARY_NAME)_darwin_arm64.tar.gz -C $(BUILD_DIR)/darwin-arm64 $(BINARY_NAME)
	@rm -rf $(BUILD_DIR)/darwin-arm64

## build-windows-amd64: Build for Windows x86_64
build-windows-amd64: web/dist/index.html
	@mkdir -p $(BUILD_DIR)/windows-amd64
	GOOS=windows GOARCH=amd64 $(GOBUILD) $(LDFLAGS) -o $(BUILD_DIR)/windows-amd64/$(BINARY_NAME).exe ./cmd/atr
	cd $(BUILD_DIR)/windows-amd64 && zip ../$(BINARY_NAME)_windows_amd64.zip $(BINARY_NAME).exe
	@rm -rf $(BUILD_DIR)/windows-amd64

## build-windows-arm64: Build for Windows ARM64
build-windows-arm64: web/dist/index.html
	@mkdir -p $(BUILD_DIR)/windows-arm64
	GOOS=windows GOARCH=arm64 $(GOBUILD) $(LDFLAGS) -o $(BUILD_DIR)/windows-arm64/$(BINARY_NAME).exe ./cmd/atr
	cd $(BUILD_DIR)/windows-arm64 && zip ../$(BINARY_NAME)_windows_arm64.zip $(BINARY_NAME).exe
	@rm -rf $(BUILD_DIR)/windows-arm64

## build-all: Build for all platforms
build-all: build-linux-amd64 build-linux-arm64 build-darwin-amd64 build-darwin-arm64 build-windows-amd64 build-windows-arm64
	@echo "Built archives for all platforms in $(BUILD_DIR)/"
	@ls -lh $(BUILD_DIR)/*.tar.gz $(BUILD_DIR)/*.zip 2>/dev/null || true

## clean: Clean build artifacts
clean:
	$(GOCLEAN)
	rm -rf $(BUILD_DIR)

## test: Run tests
test: web/dist/index.html
	$(GOTEST) -v ./...

## test-coverage: Run tests with coverage
test-coverage: web/dist/index.html
	$(GOTEST) -v -coverprofile=coverage.out ./...
	$(GOCMD) tool cover -html=coverage.out -o coverage.html

## lint: Run linter
lint: web/dist/index.html
	@which golangci-lint > /dev/null || (echo "Installing golangci-lint..." && go install github.com/golangci/golangci-lint/cmd/golangci-lint@latest)
	golangci-lint run ./...

## fmt: Format code
fmt:
	$(GOFMT) -s -w .

## tidy: Tidy and verify dependencies
tidy:
	$(GOMOD) tidy
	$(GOMOD) verify

## deps: Download dependencies
deps:
	$(GOMOD) download

## install-deps-linux: Install Linux system libraries required for desktop control (X11)
install-deps-linux:
	sudo apt-get update
	sudo apt-get install -y \
		libxtst-dev libxss-dev libpng-dev \
		libxkbcommon-dev libx11-dev xclip xsel

## help: Show this help
help:
	@echo "Usage: make [target]"
	@echo ""
	@echo "Targets:"
	@sed -n 's/^##//p' $(MAKEFILE_LIST) | column -t -s ':' | sed 's/^/ /'
