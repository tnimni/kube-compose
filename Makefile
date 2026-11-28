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
# Prefer a podman that can reach its service (e.g. a running Podman Machine),
# then a reachable docker, then whichever binary exists so errors are explicit.
CONTAINER_ENGINE  ?= $(shell { podman info >/dev/null 2>&1 && command -v podman; } || \
                             { docker info >/dev/null 2>&1 && command -v docker; } || \
                             command -v podman 2>/dev/null || command -v docker 2>/dev/null)

RUNTIME ?= podman

.PHONY: all build check-static build-ctrl-image lint test-unit test-race test-quadlet test-e2e tidy clean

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
	@# Size limit applies to the uncompressed root filesystem, measured by
	@# exporting a created (never started) container. image inspect .Size
	@# is the compressed content size on containerd-backed Docker, and
	@# `build --output` is unavailable on remote Podman (Podman Machine).
	@cid=$$($(CONTAINER_ENGINE) create $(CTRL_IMAGE)) || exit 1; \
	size=$$($(CONTAINER_ENGINE) export $$cid | wc -c | tr -d ' '); \
	$(CONTAINER_ENGINE) container rm $$cid >/dev/null; \
	user=$$($(CONTAINER_ENGINE) image inspect --format '{{.Config.User}}' $(CTRL_IMAGE)); \
	max=$$(( $(CTRL_IMAGE_MAX_MB) * 1000 * 1000 )); \
	echo "kc-ctrl image: uncompressed rootfs $$size bytes (limit $$max), user $$user"; \
	test "$${size:-0}" -gt 1000000 || { echo "error: could not measure kc-ctrl image size" >&2; exit 1; }; \
	test "$$size" -lt "$$max" || { echo "error: kc-ctrl image exceeds $(CTRL_IMAGE_MAX_MB) MB" >&2; exit 1; }; \
	test "$$user" = "65532:65532" || { echo "error: kc-ctrl image must run as 65532:65532" >&2; exit 1; }

lint:
	golangci-lint run ./...

test-unit:
	$(GO) test ./...

test-race:
	CGO_ENABLED=1 $(GO) test -race ./...

# Quadlet golden files plus Podman's own `quadlet -dryrun` (local, or the
# running Podman Machine on macOS). Fails instead of skipping when no
# quadlet generator is available.
test-quadlet:
	KC_REQUIRE_QUADLET=1 CGO_ENABLED=1 $(GO) test -race -count=1 -v ./internal/runtime/quadlet/...

# Real-runtime suites: RUNTIME=podman (rootless Podman, default) or
# RUNTIME=docker. The kc-ctrl image is built into the selected runtime's
# own image store first (Podman Machine or Docker Desktop on macOS).
# E2E_RUN narrows the run to matching tests (go test -run) while
# iterating; the phase gates run the full suite.
E2E_TIMEOUT ?= 30m
E2E_RUN     ?=
test-e2e: build
	@case "$(RUNTIME)" in podman|docker) ;; *) echo "error: RUNTIME must be podman or docker" >&2; exit 1;; esac
	$(MAKE) build-ctrl-image CONTAINER_ENGINE=$(RUNTIME)
	KUBE_COMPOSE_BIN=$(abspath $(BIN_DIR))/kube-compose KUBE_COMPOSE_RUNTIME=$(RUNTIME) \
		KUBE_COMPOSE_CTRL_IMAGE=$(CTRL_IMAGE) \
		$(GO) test -tags e2e -count=1 -timeout $(E2E_TIMEOUT) $(if $(E2E_RUN),-run '$(E2E_RUN)') -v ./test/e2e/...

tidy:
	$(GO) mod tidy

clean:
	$(GO) clean
	rm -f $(BIN_DIR)/kube-compose $(BIN_DIR)/kc-ctrl
