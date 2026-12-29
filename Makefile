SHELL := /usr/bin/env bash
.PHONY: all gen-types build-web build build-desktop build-bus build-all build-ios-sim test test-fast test-desktop test-bus test-ios check-privacy check-test-health check-attribution clean

GO ?= go
GO_RACE_FLAGS ?= -p 2 -parallel=3
GO_TEST_FLAGS ?=
PNPM ?= pnpm
BIN_DIR := bin

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo 0.2.0-dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
BUILT   ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w -X main.Version=$(VERSION) -X main.Commit=$(COMMIT) -X main.BuildDate=$(BUILT)

all: gen-types build-web build

gen-types:
	$(GO) generate ./internal/protocol/...

build-web: gen-types
	$(PNPM) --dir web build
	@touch web/dist/.gitkeep

build: build-web
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/h8o-hub ./cmd/h8o-hub
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/h8o-runner ./cmd/h8o-runner
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/h8o ./cmd/h8o
	cd busd && CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o ../$(BIN_DIR)/h8o-busd ./cmd/h8o-busd

build-desktop: build-web
	@mkdir -p $(BIN_DIR)
	cd desktop && CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o ../$(BIN_DIR)/h8o-client .

build-bus:
	@mkdir -p $(BIN_DIR)
	cd busd && CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o ../$(BIN_DIR)/h8o-busd ./cmd/h8o-busd

build-all: build-web
	@mkdir -p $(BIN_DIR)/linux-amd64 $(BIN_DIR)/darwin-arm64 $(BIN_DIR)/windows-amd64
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/linux-amd64/h8o-hub ./cmd/h8o-hub
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/linux-amd64/h8o-runner ./cmd/h8o-runner
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/linux-amd64/h8o ./cmd/h8o
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/darwin-arm64/h8o-hub ./cmd/h8o-hub
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/darwin-arm64/h8o-runner ./cmd/h8o-runner
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/darwin-arm64/h8o ./cmd/h8o
	cd desktop && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o ../$(BIN_DIR)/linux-amd64/h8o-client .
	cd desktop && CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o ../$(BIN_DIR)/darwin-arm64/h8o-client .
	cd desktop && CGO_ENABLED=0 GOOS=windows GOARCH=amd64 $(GO) build -trimpath -ldflags "$(LDFLAGS) -H=windowsgui" -o ../$(BIN_DIR)/windows-amd64/h8o-client.exe .
	cd busd && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o ../$(BIN_DIR)/linux-amd64/h8o-busd ./cmd/h8o-busd
	cd busd && CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o ../$(BIN_DIR)/darwin-arm64/h8o-busd ./cmd/h8o-busd
	cd busd && CGO_ENABLED=0 GOOS=windows GOARCH=amd64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o ../$(BIN_DIR)/windows-amd64/h8o-busd.exe ./cmd/h8o-busd

test:
	$(GO) vet ./...
	$(GO) test -race -count=1 $(GO_RACE_FLAGS) $(GO_TEST_FLAGS) ./...

test-fast:
	$(GO) test -count=1 $(GO_TEST_FLAGS) ./...
	cd busd && $(GO) test -count=1 $(GO_TEST_FLAGS) ./...
	cd desktop && $(GO) test -count=1 $(GO_TEST_FLAGS) ./...

test-desktop:
	cd desktop && $(GO) vet ./... && $(GO) test -race -count=1 ./...

test-bus:
	cd busd && $(GO) vet ./... && $(GO) test -race -count=1 ./...

build-ios-sim:
	@bash scripts/build-ios.sh sim

test-ios:
	@bash scripts/build-ios.sh test

check-privacy:
	@bash scripts/check-privacy.sh

check-test-health:
	@bash scripts/check-test-health.sh

BASE ?= origin/master
TIP ?= HEAD
check-attribution:
	@python3 scripts/check-attribution.py "$(BASE)" "$(TIP)"

clean:
	rm -rf $(BIN_DIR)
