# kube-compose build entrypoints. See AGENTS.md "Commands".
#
# CGO_ENABLED=0 is set per-recipe for shipped binaries only; it is deliberately
# not exported globally because the race detector needs cgo on Linux.

GO          ?= go
BIN_DIR     ?= bin
VERSION     ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT      ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
PKG         := github.com/kube-compose/kube-compose
LDFLAGS     := -s -w -X $(PKG)/internal/version.Version=$(VERSION) -X $(PKG)/internal/version.Commit=$(COMMIT)
GOFLAGS_BIN := -trimpath -ldflags '$(LDFLAGS)'

CTRL_IMAGE        ?= localhost/kube-compose/kc-ctrl:$(VERSION)
CTRL_IMAGE_MAX_MB ?= 15
CONTAINER_ENGINE  ?= $(shell command -v podman 2>/dev/null || command -v docker 2>/dev/null)

RUNTIME ?= podman

.PHONY: all build check-static build-ctrl-image lint test-unit test-race test-e2e tidy clean

all: build

build:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 $(GO) build $(GOFLAGS_BIN) -o $(BIN_DIR)/kube-compose ./cmd/kube-compose
	CGO_ENABLED=0 $(GO) build $(GOFLAGS_BIN) -o $(BIN_DIR)/kc-ctrl ./cmd/kc-ctrl

# Verifies shipped binaries are cgo-free and that Linux builds are fully
# statically linked ELF executables.
check-static: build
	./scripts/check-static.sh $(BIN_DIR)

build-ctrl-image:
	@test -n "$(CONTAINER_ENGINE)" || { echo "error: podman or docker is required" >&2; exit 1; }
	$(CONTAINER_ENGINE) build -f Containerfile.ctrl \
		--build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) \
		-t $(CTRL_IMAGE) .
	@size=$$($(CONTAINER_ENGINE) image inspect --format '{{.Size}}' $(CTRL_IMAGE)); \
	max=$$(( $(CTRL_IMAGE_MAX_MB) * 1000 * 1000 )); \
	echo "kc-ctrl image size: $$size bytes (limit $$max)"; \
	test "$$size" -lt "$$max" || { echo "error: kc-ctrl image exceeds $(CTRL_IMAGE_MAX_MB) MB" >&2; exit 1; }

lint:
	golangci-lint run ./...

test-unit:
	$(GO) test ./...

test-race:
	CGO_ENABLED=1 $(GO) test -race ./...

test-e2e: build
	KUBE_COMPOSE_BIN=$(abspath $(BIN_DIR))/kube-compose KUBE_COMPOSE_RUNTIME=$(RUNTIME) \
		$(GO) test -tags e2e -count=1 -v ./test/e2e/...

tidy:
	$(GO) mod tidy

clean:
	$(GO) clean
	rm -f $(BIN_DIR)/kube-compose $(BIN_DIR)/kc-ctrl
