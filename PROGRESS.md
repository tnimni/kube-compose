# PROGRESS

Read this first. Gate rules are in [AGENTS.md](AGENTS.md#phase-gate-rules); full scope and assertions are in [PLAN.md](PLAN.md) §6.

Status values: `PENDING` | `IN_PROGRESS` | `DONE`. Tick a box only when its phase is `DONE`.

**Current phase:** 0 (`IN_PROGRESS`, blocked: Go toolchain missing)

## Checklist

- [ ] **Phase 0: Repository bootstrap and fixture charts**
  - Status: `IN_PROGRESS` (blocked, see Blockers)
  - Gate: `CGO_ENABLED=0 make build && make lint && ./bin/kube-compose --help`
  - Also verify: `bin/kube-compose` and `bin/kc-ctrl` are both static.
  - Last commit: —

- [ ] **Phase 1: Helm v4 renderer, K8s decoder and DAG planner**
  - Status: `PENDING`
  - Gate: `go test -race ./internal/helm/... ./internal/k8s/...`
  - Also verify: tests decode all 5 fixtures, assert exact DAG order and hook weight sorting, and `WARN` on `lookup`.
  - Last commit: —

- [ ] **Phase 2: State store, spec hashing and volume materializer**
  - Status: `PENDING`
  - Gate: `go test -race ./internal/state/... ./internal/materializer/... ./internal/k8s/...`
  - Also verify: no `ENOENT` for concurrent readers during symlink swaps; Secret mutation changes the spec hash; VIPs stable across upgrades.
  - Last commit: —

- [ ] **Phase 3: `kc-ctrl` management pod**
  - Status: `PENDING`
  - Gate: `go test -race ./internal/ctrl/... && make build-ctrl-image`
  - Also verify: integration test covers DNS resolution, unhealthy backend removal within 2 probe intervals, and live reload with zero dropped requests; image < 15 MB.
  - Last commit: —

- [ ] **Phase 4: Podman native driver**
  - Status: `PENDING`
  - Gate: `make test-e2e` †
  - Also verify: on real rootless Podman, `minimal-web`, `init-and-sidecar` and `stateful-headless` prove `localhost` sharing, init ordering, ordinal volumes and cross-pod DNS.
  - Last commit: —

- [ ] **Phase 5: Reconciler, hooks, zero-downtime rollouts and CLI UX**
  - Status: `PENDING`
  - Gate: `make test-e2e` †
  - Also verify: `ingress-probes` upgrade at 10 req/s has 0 HTTP 5xx; `bad-rollout --atomic` returns to revision 1 with healthy traffic.
  - Last commit: —

- [ ] **Phase 6: Systemd and Podman Quadlet compiler**
  - Status: `PENDING`
  - Gate: `go test -race ./internal/runtime/quadlet/...` †
  - Also verify: golden files pass Podman's `quadlet --dryrun` with zero warnings or errors.
  - Last commit: —

- [ ] **Phase 7: Docker driver parity and production hardening**
  - Status: `PENDING`
  - Gate: `make test-e2e RUNTIME=podman && make test-e2e RUNTIME=docker` †
  - Also verify: all 5 fixtures pass on both runtimes.
  - Last commit: —

† PLAN.md states these gates in prose only. The command was derived here, and the Makefile and tests must make it cover the full assertion (including the `RUNTIME` variable in Phase 7).

## Blockers

- 2026-11-27: `go` and `golangci-lint` were not found on `PATH`. Both are needed for the Phase 0 gate.
  - Re-checked 2026-11-27 (autopilot run): still missing from `PATH`, `/usr/local/go`, `~/go/bin` and Homebrew. Fix: `brew install go golangci-lint`, then re-run Phase 0. No code written yet; stopping per AGENTS.md gate rule 4.
- Phase 6 on macOS: the `quadlet` generator is Linux-only, so the dry run needs a Linux host or the Podman Machine VM.

## Notes
