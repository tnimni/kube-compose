# PROGRESS

Read this first. Gate rules are in [AGENTS.md](AGENTS.md#phase-gate-rules); full scope and assertions are in [PLAN.md](PLAN.md) §6.

Status values: `PENDING` | `IN_PROGRESS` | `DONE`. Tick a box only when its phase is `DONE`.

**Current phase:** 4 (`PENDING`)

## Checklist

- [x] **Phase 0: Repository bootstrap and fixture charts**
  - Status: `DONE`
  - Gate: `CGO_ENABLED=0 make build && make lint && ./bin/kube-compose --help`
  - Also verify: `bin/kube-compose` and `bin/kc-ctrl` are both static.
  - Gate result (2026-11-27, macOS arm64, go1.27.4, golangci-lint 2.15.0): `CGO_ENABLED=0 make build` ok; `make lint` 0 issues; `./bin/kube-compose --help` exit 0; `make check-static` ok (host binaries report `CGO_ENABLED=0`; linux/amd64 + linux/arm64 builds are statically linked ELF). `go test -race ./...` passes.
  - Last commit: `3704da8`

- [x] **Phase 1: Helm v4 renderer, K8s decoder and DAG planner**
  - Status: `DONE`
  - Gate: `go test -race ./internal/helm/... ./internal/k8s/...`
  - Also verify: tests decode all 5 fixtures, assert exact DAG order and hook weight sorting, and `WARN` on `lookup`.
  - Gate result (2026-11-27, macOS arm64, go1.27.4, helm.sh/helm/v4 v4.3.2, k8s.io/api v0.37.3): `CGO_ENABLED=1 go test -race ./internal/helm/... ./internal/k8s/...` ok. `TestDecodeAllFixtures` decodes all 5 fixtures into typed objects. `TestFixturePlans` and `TestAllStagesPlanOrder` assert exact DAG layers. `TestHookParsingAndWeightOrder`, `TestHookWeightOrderInPlan` and `TestSortHooksTieBreak` cover weight sorting. `TestLintLookupWarns` covers the `WARN` on `lookup`. `go test -race ./...` ok; `make lint` 0 issues; `make check-static` ok; `./bin/kube-compose --help` exit 0.
  - Last commit: `a382622`

- [x] **Phase 2: State store, spec hashing and volume materializer**
  - Status: `DONE`
  - Gate: `go test -race ./internal/state/... ./internal/materializer/... ./internal/k8s/...`
  - Also verify: no `ENOENT` for concurrent readers during symlink swaps; Secret mutation changes the spec hash; VIPs stable across upgrades.
  - Gate result (2026-11-27, macOS arm64 and linux/arm64 in `golang:1.27`, go1.27.4, go.etcd.io/bbolt v1.5.0): `go test -race ./internal/state/... ./internal/materializer/... ./internal/k8s/...` ok on both OSes. `TestConcurrentReadersNeverENOENT` (8 readers, continuous swaps, GC running) had 0 read errors (Linux: 573k reads / 347 swaps with the symlink layout). `TestSpecHashSecretMutation` and `TestHashPodTemplateReferences` cover Secret and ConfigMap mutation changing the hash. `TestVIPsStableAcrossUpgrades` covers VIPs kept across upgrade and reopen. `TestSecretsFailClosedOnDisk` and `TestRealFilesystemDetection` cover tmpfs enforcement (`/dev/shm` detected on Linux). `go test -race ./...` ok; `make lint` 0 issues (also with `GOOS=linux`); `make check-static` ok; `./bin/kube-compose --help` exit 0.
  - Last commit: `004d824`

- [x] **Phase 3: `kc-ctrl` management pod**
  - Status: `DONE`
  - Gate: `go test -race ./internal/ctrl/... && make build-ctrl-image`
  - Also verify: integration test covers DNS resolution, unhealthy backend removal within 2 probe intervals, and live reload with zero dropped requests; image < 15 MB.
  - Gate result (2026-11-27, macOS arm64 and linux/arm64 in `golang:1.27`, go1.27.4, miekg/dns v1.1.73, fsnotify v1.10.1, Docker 29.5.2): `CGO_ENABLED=1 go test -race ./internal/ctrl/... && make build-ctrl-image` exit 0. `TestIntegration` (`internal/ctrl/ctrl_test.go`) starts kc-ctrl against mock backends and checks three things. (1) DNS resolves `svc.default.svc.cluster.local`, short names, SRV, and headless ready-only IPs, with loopback upstreams stripped. (2) After `/readyz` flips 200 to 503, the backend leaves L4 and L7 routing in about 1 probe interval (93 to 100 ms at a 100 ms interval; the limit asserted is 2 intervals), and headless DNS and `/status` follow. (3) An fsnotify-driven reload to generation 2 adds a Service, with L4, Ingress and DNS all serving it. Across that reload, about 3,100 requests (pooled and fresh connections, L4 and L7), 2 slow in-flight requests and a long-lived L4 connection had 0 failures. Image: 8.9 MB uncompressed rootfs (limit 15 MB), user `65532:65532`. A smoke run with `--read-only --cap-drop=ALL` passed `-healthcheck`. `go test -race ./...` ok; `make lint` 0 issues (also with `GOOS=linux`); `make check-static` ok; `./bin/kube-compose --help` exit 0.
  - Last commit: (this commit)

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

- ~~2026-11-27: `go` and `golangci-lint` missing from `PATH`.~~ Resolved 2026-11-27: both installed via Homebrew.
- Phase 6 on macOS: the `quadlet` generator is Linux-only, so the dry run needs a Linux host or the Podman Machine VM.

## Notes

- Phase 0: module path is `github.com/kube-compose/kube-compose` (no git remote yet; change in one commit if a real path is chosen).
- Phase 0: macOS cannot produce fully static executables (libSystem is always dynamic), so `make check-static` verifies `CGO_ENABLED=0` on the host binaries and static linking on Linux cross-builds, which is what ships in `Containerfile.ctrl`.
- Phase 0: fixtures use only `docker.io/library/busybox:1.36.1` to keep E2E pulls small. Fixed object names (`web`, `app`, `db`, `api`, `bad`) match the DNS names PLAN.md §6 tests expect. `ingress-probes` declares hook Jobs out of weight order (`seed` 5 before `migrate` -5) for the Phase 1 sorting test, plus an HPA behind `autoscaling.enabled` for unsupported-resource tests. Phase 1 still needs a `lookup` fixture under its own testdata.
- Phase 1: `values.local.yaml` is auto-merged only for directory charts, from the chart directory, between the chart `values.yaml` and the `-f` files. Archives and `oci://` charts never auto-merge.
- Phase 1: the DAG uses stage barriers (Namespace -> Config -> PreHooks -> Workloads -> Services -> Ingress -> PostHooks) plus explicit reference edges in `Node.Refs` (ConfigMap/Secret/PVC use, Service selector -> workload, Ingress -> Service). Hooks for the selected event run as a sequential chain by weight, then name.
- Phase 1: `lint --strict` fails on `Unsupported` diagnostics, including scheduling fields such as affinity. Missing required references are always `ERROR`. `Degraded` findings and the `lookup` `WARN` never fail lint.
- Phase 1: hooks for events kube-compose does not execute (test, rollback, delete) are listed in `Plan.Ignored` and linted as `Degraded`. Revisit delete hooks when `down` lands in Phase 5.
- Phase 1: `internal/k8s/testdata/` holds the `lookup` and `all-stages` test charts.
- Phase 2: the state DB is opened per transaction (read-only opens take a shared flock), so a long `up` never blocks `ps`/`history`. Cross-command exclusion uses lease records in the `locks` bucket (`Store.Lock`/`TryLock`): 30s TTL refreshed every TTL/3, taken over when expired or when the holder PID is dead on the same host.
- Phase 2: VIPs are `sha256(release, ns/name)`-preferred offsets with linear probing. New keys are allocated in sorted order. Existing allocations never move, and removal is explicit via `PruneVIPs`. The network address and `.1` (reserved for kc-ctrl) are never allocated, nor is the IPv4 broadcast address. Changing the CIDR of a release that already has allocations fails with `ErrCIDRChanged`.
- Phase 2: the spec hash is sha256 over a length-prefixed encoding of the typed Pod template JSON plus `Kind/ns/name=<data hash>` for each referenced ConfigMap/Secret. An optional ref that is missing hashes as `absent`; a missing required ref is an error. The label uses `k8s.ShortHash` (16 hex chars). Secret `stringData` is merged over `data` before hashing.
- Phase 2: macOS APFS returns `EINVAL` from `open(2)` when a symlink in the path is renamed over during resolution (reproduced standalone), so the Kubelet `..data` symlink swap is unsafe there. On darwin `..data` is a real directory exchanged with `renamex_np(RENAME_SWAP)`; the superseded payload is renamed `..<time>_retired`. Linux keeps the exact Kubelet symlink layout. Superseded generations are kept for a 2s grace, and the latest one always; `AtomicWriter.Prune` drops them immediately.
- Phase 2: Secret files are capped at `0600` (owner-readable; `defaultMode: 0400` honored) in `0700` dirs. `DefaultSecretRoot` is `$XDG_RUNTIME_DIR/kube-compose`, falling back to `/run/user/$UID/kube-compose`, or `/run/kube-compose` as root. The tmpfs check runs before any secret byte is written. macOS has no tmpfs, so Secret volumes there fail closed without `--allow-disk-secrets`; Phase 4 must decide how Podman Machine gets Secrets (e.g. materialize inside the VM). SELinux `:z`/`:Z` relabeling is a bind-mount option and belongs to Phase 4.
- Phase 2: projected volumes support only `configMap`/`secret` sources; a projection containing any Secret is treated as a Secret volume (tmpfs, 0600).
- Phase 0: `make build-ctrl-image` and `make test-e2e` exist but are gated in Phases 3 and 4+. `test/e2e` has no tests yet.
- Phase 3: kc-ctrl defaults are DNS `:53`, Ingress `:8080`/`:8443` and admin `:19090`, all flags. With UID 65532 and `CAP_DROP=ALL`, `:53` needs `net.ipv4.ip_unprivileged_port_start<=53` inside the pod netns (Podman `--sysctl` works per netns). Otherwise Phase 4 must pass `-dns-addr` with a high port and point Pod resolv.conf at it. Ingress bind failures do not stop kc-ctrl: they appear in `/status` `ingress.error` with the sysctl hint, while DNS and L4 keep serving.
- Phase 3: reload keeps the fsnotify watch on the parent directory and also polls every 2s (`-poll-interval`), because inotify does not cross Podman Machine file sharing. Content is digested, so repeated events are no-ops. Invalid configs, and configs with a lower generation, are rejected and the active generation keeps serving; `/status` `config.lastError` shows why. An apply error such as a failed Service VIP bind is recorded as `applyWarning`. It is retried only when the next generation is applied, since unchanged content is never re-applied.
- Phase 3: L4 balances round-robin per connection; L7 balances per request. When a dial fails, the request moves to the next ready endpoint and the rotation advances, so a dead endpoint's share is split evenly. Listeners that survive a reload are kept and only their backend set is swapped. A removed listener stops accepting at once and drains for `-drain-timeout` (30s).
- Phase 3: an unprobed Pod counts as ready. A Pod with probes is ready only when every probed container has started and is ready. Pods are probed at their Pod IP through the bridge, so Phase 4 must put kc-ctrl on the project network. Liveness is not handled by kc-ctrl (runtime healthchecks, Phase 4).
- Phase 3: `/status` on `adminAddr` reports generation, per-Pod and per-container probe state, ready endpoints per Service, listeners, Ingress and DNS. `/readyz` returns 200 once a config is loaded. `kc-ctrl -healthcheck` exists because the scratch image has no curl, so the runtime healthcheck runs it. The image includes CA roots for ACME and HTTPS probes. gRPC probes speak h2c through stdlib `http.Transport`, so gRPC is a test-only dependency.
- Phase 3: `make build-ctrl-image` prefers a reachable podman, then a reachable docker. It measures the uncompressed rootfs (`build --output type=tar`), because containerd-backed Docker reports compressed size from `image inspect`. It also asserts the image user is `65532:65532`. Podman on this Mac has no machine, so the gate ran on Docker Desktop.
