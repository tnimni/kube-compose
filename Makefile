# kube-compose build entrypoints. See AGENTS.md "Commands".
#
# CGO_ENABLED=0 is set per-recipe for shipped binaries only; it is deliberately
# not exported globally because the race detector needs cgo on Linux.

GO          ?= go
BIN_DIR     ?= bin
VERSION     ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT      ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
PKG         := github.com/kube-compose/kube-compose
# The published kc-ctrl image that kube-compose pulls by default. Keep
# CTRL_VERSION and CTRL_REPOSITORY in step with internal/version.
CTRL_VERSION       ?= 0.0.2-beta
CTRL_REPOSITORY    ?= docker.io/tnimni/kc-ctrl
CTRL_RELEASE_IMAGE  = $(CTRL_REPOSITORY):$(CTRL_VERSION)
CTRL_PLATFORMS     ?= linux/amd64,linux/arm64

LDFLAGS      = -s -w -X $(PKG)/internal/version.Version=$(VERSION) -X $(PKG)/internal/version.Commit=$(COMMIT) \
	-X $(PKG)/internal/version.CtrlImage=$(CTRL_RELEASE_IMAGE)
GOFLAGS_BIN  = -trimpath -ldflags '$(LDFLAGS)'

CTRL_IMAGE        ?= localhost/kube-compose/kc-ctrl:$(VERSION)
CTRL_IMAGE_MAX_MB ?= 15
# Prefer a podman that can reach its service (e.g. a running Podman Machine),
# then a reachable docker, then whichever binary exists so errors are explicit.
CONTAINER_ENGINE  ?= $(shell { podman info >/dev/null 2>&1 && command -v podman; } || \
                             { docker info >/dev/null 2>&1 && command -v docker; } || \
                             command -v podman 2>/dev/null || command -v docker 2>/dev/null)

RUNTIME ?= podman

# LOCAL_CTRL=1 makes the demo-install and shop-install targets build kc-ctrl
# from this checkout instead of pulling the published image.
LOCAL_CTRL ?=

# Example release deployed by the demo-* targets.
DIST_DIR       ?= dist
DEMO_CHART     ?= examples/two-tier
DEMO_RELEASE   ?= two-tier
DEMO_HTTP_PORT ?= 18080
DEMO_ARGS      ?=
DEMO_PACKAGE    = $(DIST_DIR)/$(notdir $(DEMO_CHART))-$(shell awk '/^version:/{print $$2}' $(DEMO_CHART)/Chart.yaml).tgz

# Example frontend + API + PostgreSQL release deployed by the shop-* targets.
# The backend tag follows its sources, so a code change rolls the Pods.
SHOP_CHART      ?= examples/shop
SHOP_RELEASE    ?= shop
SHOP_HTTP_PORT  ?= 18082
SHOP_ARGS       ?=
SHOP_REPOSITORY := localhost/kube-compose-examples/shop-backend
SHOP_TAG         = $(shell cat $(SHOP_CHART)/backend/app.py $(SHOP_CHART)/backend/Containerfile | git hash-object --stdin | cut -c1-12)
SHOP_PACKAGE     = $(DIST_DIR)/$(notdir $(SHOP_CHART))-$(shell awk '/^version:/{print $$2}' $(SHOP_CHART)/Chart.yaml).tgz

.PHONY: all build check-static release-binaries print-ctrl-image build-ctrl-image build-ctrl-release push-ctrl-image lint test-unit test-race test-quadlet test-e2e \
	demo-package demo-install demo-test demo-uninstall \
	shop-image shop-install shop-test shop-uninstall tidy clean

all: build

build:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 $(GO) build $(GOFLAGS_BIN) -o $(BIN_DIR)/kube-compose ./cmd/kube-compose
	CGO_ENABLED=0 $(GO) build $(GOFLAGS_BIN) -o $(BIN_DIR)/kc-ctrl ./cmd/kc-ctrl

# Verifies shipped binaries are cgo-free and that Linux builds are fully
# statically linked ELF executables.
check-static: build
	./scripts/check-static.sh $(BIN_DIR)

# Cross-compiles the kube-compose archives of a GitHub release into
# $(RELEASE_DIR), with their SHA-256 checksums.
RELEASE_VERSION   ?= v$(CTRL_VERSION)
RELEASE_PLATFORMS ?= linux/amd64 linux/arm64 darwin/amd64 darwin/arm64
RELEASE_DIR        = $(DIST_DIR)/release
# Keep the builder's user and group out of the archives.
TAR_OWNER = $(shell tar --version | grep -q bsdtar && echo --uid 0 --gid 0 --uname root --gname root || echo --owner=0 --group=0 --numeric-owner)

release-binaries: VERSION = $(RELEASE_VERSION)
release-binaries:
	rm -f $(RELEASE_DIR)/*.tar.gz $(RELEASE_DIR)/checksums.txt
	@set -e; for platform in $(RELEASE_PLATFORMS); do \
		os=$${platform%/*}; arch=$${platform#*/}; \
		name=kube-compose_$(RELEASE_VERSION)_$${os}_$${arch}; \
		mkdir -p $(RELEASE_DIR)/$$name; \
		echo "building $$name"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch $(GO) build $(GOFLAGS_BIN) -o $(RELEASE_DIR)/$$name/kube-compose ./cmd/kube-compose; \
		cp README.md USAGE.md $(RELEASE_DIR)/$$name/; \
		COPYFILE_DISABLE=1 tar $(TAR_OWNER) -C $(RELEASE_DIR) -czf $(RELEASE_DIR)/$$name.tar.gz $$name; \
	done
	cd $(RELEASE_DIR) && shasum -a 256 *.tar.gz > checksums.txt && cat checksums.txt

# The published image that release binaries pull by default.
print-ctrl-image:
	@echo $(CTRL_RELEASE_IMAGE)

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
	@echo "use it with: kube-compose install RELEASE CHART --ctrl-image $(CTRL_IMAGE)"

RELEASE_BUILD_ARGS = -f Containerfile.ctrl --platform $(CTRL_PLATFORMS) \
	--build-arg VERSION=$(CTRL_VERSION) --build-arg COMMIT=$(COMMIT)

# Builds the release image for every platform into the local Podman store.
# (Docker builds and pushes in one step, in push-ctrl-image.)
build-ctrl-release:
	-@$(CONTAINER_ENGINE) manifest rm $(CTRL_RELEASE_IMAGE) >/dev/null 2>&1
	$(CONTAINER_ENGINE) build $(RELEASE_BUILD_ARGS) --manifest $(CTRL_RELEASE_IMAGE) .

# Publishes the release image. Log in first: `podman login docker.io` or
# `docker login`. Published tags should not be reused: raise CTRL_VERSION.
push-ctrl-image:
	@test -n "$(CONTAINER_ENGINE)" || { echo "error: podman or docker is required" >&2; exit 1; }
ifeq ($(notdir $(CONTAINER_ENGINE)),docker)
	$(CONTAINER_ENGINE) buildx build $(RELEASE_BUILD_ARGS) -t $(CTRL_RELEASE_IMAGE) --push .
else
	$(MAKE) build-ctrl-release CONTAINER_ENGINE=$(CONTAINER_ENGINE)
	$(CONTAINER_ENGINE) manifest push --all $(CTRL_RELEASE_IMAGE) docker://$(CTRL_RELEASE_IMAGE)
endif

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

# Lints the example chart and packages it into $(DIST_DIR). Needs the helm
# CLI for packaging only; kube-compose itself never calls it.
demo-package: build
	$(BIN_DIR)/kube-compose lint $(DEMO_CHART) --strict
	@mkdir -p $(DIST_DIR)
	helm package $(DEMO_CHART) -d $(DIST_DIR)

# Builds the binaries, then installs or upgrades the packaged chart. Extra `upgrade` flags go in DEMO_ARGS; without value
# flags the previous values are reused, as with Helm.
demo-install: demo-package
	$(if $(LOCAL_CTRL),$(MAKE) build-ctrl-image CONTAINER_ENGINE=$(RUNTIME))
	$(BIN_DIR)/kube-compose upgrade --install $(DEMO_RELEASE) $(DEMO_PACKAGE) \
		--runtime $(RUNTIME) $(if $(LOCAL_CTRL),--ctrl-image $(CTRL_IMAGE)) \
		--ingress-http-port $(DEMO_HTTP_PORT) --wait $(DEMO_ARGS)

# One request through the Ingress; passes only if the frontend reached the
# backend and the backend reached the frontend.
demo-test:
	@out=$$(curl -fsS --max-time 10 http://localhost:$(DEMO_HTTP_PORT)/) || exit 1; \
	echo "$$out"; \
	echo "$$out" | grep -q '^backend message:' && echo "$$out" | grep -q '^backend->frontend: ok' \
		|| { echo "error: the services are not talking to each other" >&2; exit 1; }

demo-uninstall:
	$(BIN_DIR)/kube-compose uninstall $(DEMO_RELEASE) --runtime $(RUNTIME)

# Builds the backend image into the selected runtime's own image store.
shop-image:
	$(RUNTIME) build -f $(SHOP_CHART)/backend/Containerfile \
		-t $(SHOP_REPOSITORY):$(SHOP_TAG) $(SHOP_CHART)/backend

# Builds everything, packages the chart and deploys (or upgrades) it. The
# database volume survives upgrades and shop-uninstall.
shop-install: build shop-image
	$(if $(LOCAL_CTRL),$(MAKE) build-ctrl-image CONTAINER_ENGINE=$(RUNTIME))
	$(BIN_DIR)/kube-compose lint $(SHOP_CHART) --strict
	@mkdir -p $(DIST_DIR)
	helm package $(SHOP_CHART) -d $(DIST_DIR)
	$(BIN_DIR)/kube-compose upgrade --install $(SHOP_RELEASE) $(SHOP_PACKAGE) \
		--runtime $(RUNTIME) $(if $(LOCAL_CTRL),--ctrl-image $(CTRL_IMAGE)) \
		--set-string backend.image.tag=$(SHOP_TAG) \
		--ingress-http-port $(SHOP_HTTP_PORT) --wait $(SHOP_ARGS)

# Reads, writes and deletes a database row through the exposed frontend.
shop-test:
	@bash $(SHOP_CHART)/test.sh http://localhost:$(SHOP_HTTP_PORT)

# Add SHOP_ARGS=--volumes to delete the database as well.
shop-uninstall:
	$(BIN_DIR)/kube-compose uninstall $(SHOP_RELEASE) --runtime $(RUNTIME) $(SHOP_ARGS)

tidy:
	$(GO) mod tidy

clean:
	$(GO) clean
	rm -f $(BIN_DIR)/kube-compose $(BIN_DIR)/kc-ctrl $(DIST_DIR)/*.tgz
