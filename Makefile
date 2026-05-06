# ===== net-tools build =====

# ---- 自动元信息 ----
VERSION    := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT     := $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
BUILD_TIME := $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
BUILD_USER := $(shell whoami 2>/dev/null || echo ci)

# ---- 环境敏感参数（构建时通过 OPS_API=... 覆盖）----
# 用法: make build OPS_API=https://ops-api.staging.example.com
OPS_API    ?= https://ops-api.internal.example.com
MIN_TLS    ?= 1.2

# ---- ldflags ----
PKG     := net-tools/internal/version
GO      ?= /Users/alex/.g/go/bin/go
LDFLAGS := -s -w \
  -X '$(PKG).Version=$(VERSION)' \
  -X '$(PKG).Commit=$(COMMIT)' \
  -X '$(PKG).BuildTime=$(BUILD_TIME)' \
  -X '$(PKG).BuildUser=$(BUILD_USER)' \
  -X '$(PKG).OpsAPIURL=$(OPS_API)' \
  -X '$(PKG).MinTLS=$(MIN_TLS)'

GOFLAGS := -trimpath

.PHONY: build build-amd64 build-arm64 build-all version vet clean tidy

build: build-amd64

build-amd64:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
	  $(GO) build $(GOFLAGS) -ldflags="$(LDFLAGS)" \
	  -o bin/net-tools-linux-amd64 ./cmd/net-tools

build-arm64:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
	  $(GO) build $(GOFLAGS) -ldflags="$(LDFLAGS)" \
	  -o bin/net-tools-linux-arm64 ./cmd/net-tools

build-all: build-amd64 build-arm64

# 本机构建（开发调试用，不指定 GOOS/GOARCH）
build-host:
	$(GO) build $(GOFLAGS) -ldflags="$(LDFLAGS)" \
	  -o bin/net-tools ./cmd/net-tools

vet:
	$(GO) vet ./...

tidy:
	$(GO) mod tidy

version:
	@echo "version    = $(VERSION)"
	@echo "commit     = $(COMMIT)"
	@echo "build_time = $(BUILD_TIME)"
	@echo "build_user = $(BUILD_USER)"
	@echo "ops_api    = $(OPS_API)"
	@echo "min_tls    = $(MIN_TLS)"

clean:
	rm -rf bin/
