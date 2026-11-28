# PROGRESS

Read this first. Gate rules are in [AGENTS.md](AGENTS.md#phase-gate-rules); full scope and assertions are in [PLAN.md](PLAN.md) §6.

Status values: `PENDING` | `IN_PROGRESS` | `DONE`. Tick a box only when its phase is `DONE`.

**Current phase:** 6 (`PENDING`)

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
  - Last commit: `a8f9550`

- [x] **Phase 4: Podman native driver**
  - Status: `DONE`
  - Gate: `make test-e2e` †
  - Also verify: on real rootless Podman, `minimal-web`, `init-and-sidecar` and `stateful-headless` prove `localhost` sharing, init ordering, ordinal volumes and cross-pod DNS.
  - Gate result (2026-11-27, macOS arm64, go1.27.4, rootless Podman 6.2.1 in Podman Machine `kc-e2e` (libkrun, Fedora CoreOS, netavark 2.1.0, pasta, cgroup v2, SELinux enforcing)): `make test-e2e` (RUNTIME=podman) exit 0. It builds the kc-ctrl image into the Podman store (9.0 MB, user `65532:65532`) and then passes 5 tests in 89s:
    - `TestMinimalWeb`: `web`, `web.default` and `web.default.svc.cluster.local` resolve via kc-ctrl DNS to the VIP, and the request is served from another Pod. Both replicas served VIP traffic. Secret volume (mode `0400`) and Secret env are present, and the 32Mi memory limit reached the cgroup.
    - `TestInitAndSidecar`: `init-1` finished before `init-2` started, both exited 0, and both finished before the main containers. The order file is `init-1\ninit-2`, and the sidecar reads the server over `localhost`.
    - `TestStatefulHeadless`: `db-1` starts after `db-0` is Ready. Each ordinal owns `data-db-N` and keeps it across `down`/`up`. Headless DNS returns both ready Pod IPs, and `db-1.db:8080` is reachable from `db-0`.
    - `TestSecondaryIPMode`: the fallback without Netavark routes serves the Service from a secondary VIP in the project subnet.
    - `TestRefusesUnownedNetwork`: an unlabeled network is neither adopted nor deleted.

    Every test asserts that each pod, container, network and volume carries all five ownership labels, and that `down --volumes` leaves nothing behind. `CGO_ENABLED=1 go test -race ./...` ok on macOS and on linux/arm64 (`golang:1.27`); `make lint` 0 issues (also `GOOS=linux` and `--build-tags e2e`); `make check-static` ok; `./bin/kube-compose --help` exit 0.
  - Last commit: `78c7341`

- [x] **Phase 5: Reconciler, hooks, zero-downtime rollouts and CLI UX**
  - Status: `DONE`
  - Gate: `make test-e2e` †
  - Also verify: `ingress-probes` upgrade at 10 req/s has 0 HTTP 5xx; `bad-rollout --atomic` returns to revision 1 with healthy traffic.
  - Gate result (2026-11-28, macOS arm64, go1.27.4, rootless Podman 6.2.1 in Podman Machine `kc-e2e`): `make test-e2e` (RUNTIME=podman) exit 0. All 7 tests pass in 249s: the 5 Phase 4 tests plus 2 new ones in `test/e2e/rollout_test.go`. Load is sent from the host through kc-ctrl's published Ingress port, a fresh connection per request.
    - `TestIngressProbesRollout`: a rolling upgrade (`appVersion=v2`, maxSurge 1 / maxUnavailable 0) under 10 req/s got 622/622 HTTP 200, 0 5xx and 0 transport errors, with traffic moving v1 -> v2. pre-upgrade hooks ran migrate (-5) before seed (5); `api-migrate` (before-hook-creation) was kept and `api-seed` (hook-succeeded) deleted. kc-ctrl was kept across the upgrade even though the Ingress port flag was not repeated. Both new Pods were Ready in kc-ctrl, history was `1:superseded,2:deployed`, and `diff` showed nothing left to change.
    - `TestBadRolloutAtomic`: `up --atomic` with a never-ready readiness probe failed after progressDeadlineSeconds (30s) and rolled back. History was `1:superseded,2:failed,3:deployed` ("Rollback to 1"), and the error names the unready Pod. Under 10 req/s, 561/561 responses were HTTP 200 and all came from v1 (the surge Pod got no traffic). The surge Pod was removed, and the revision 1 Pods were untouched (same IDs, Ready). `rollback <rel> 1` then deployed revision 4 without replacing Pods.

    `CGO_ENABLED=1 go test -race ./...` ok on macOS and on linux/arm64 (`golang:1.27`); `make lint` 0 issues (also `GOOS=linux` and `--build-tags e2e`); `make check-static` ok; `./bin/kube-compose --help` exit 0.
  - Last commit: `b158646`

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
- E2E on macOS needs a running rootless Podman Machine. Phase 4 created `kc-e2e` (`podman machine init --cpus 4 --memory 4096 --disk-size 30 kc-e2e`). Start it with `podman machine start kc-e2e`; the driver finds its API socket under `$TMPDIR/podman/`.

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
- Phase 4: `internal/runtime/podman` is a pure net/http libpod client (`/v5.0.0/libpod`, which also works on Podman 6). Socket discovery order: `$CONTAINER_HOST` (`unix://` only), `$XDG_RUNTIME_DIR/podman/podman.sock`, `/run/user/$UID/...`, `/run/podman/podman.sock`, then the Podman Machine sockets on macOS. Every create validates the five ownership labels. Every inspect, stop or remove refuses resources without them (`runtime.ErrNotOwned`). Named volumes must exist before `CreatePod`, so Podman never creates unlabeled volumes implicitly.
- Phase 4: the network layout per release is `kc-<release>`, a /24 from `10.90.0.0/16` (hash-preferred, skipping used subnets), with Netavark DNS disabled. Addresses: `.1` gateway, `.2` kc-ctrl (static), Pod leases `.3`-`.127`, and `.128/25` for Service IPs in secondary mode. In route mode the network carries the static route `10.96.0.0/16 via .2`. The mode is recorded in the network label `io.kube-compose.vip-mode`. `--vip-mode auto` picks route mode when netavark is >= 1.9, and can be forced with `--vip-mode route|secondary`.
- Phase 4: kc-ctrl Pod. A short-lived `net-setup` initContainer (the kc-ctrl image, `-net-setup`, only `CAP_NET_ADMIN`, read-only rootfs) adds either a `local 10.96.0.0/16 dev lo` route or `/32` secondary IPs on `eth0`. It uses pure-Go netlink in `internal/ctrl/netsetup`. The long-running kc-ctrl container stays at UID 65532, `CAP_DROP=ALL`, read-only, and has no socket mount. The Pod sets `net.ipv4.ip_unprivileged_port_start=0` (it only affects its own netns), so kc-ctrl binds `:53` and VIP ports < 1024. Its liveness is a native healthcheck (`kc-ctrl -healthcheck`, `HealthOnFailure=restart`). kube-compose reads `/status` by running `kc-ctrl -status` through the exec API. The config lives in `$XDG_DATA_HOME/kube-compose/ctrl/<release>/` and is written via a temp file plus rename.
- Phase 4: App Pods get `--dns <kc-ctrl IP>`, the search domains `<ns>.svc.cluster.local svc.cluster.local cluster.local`, and `ndots:5`. Runtime names are `<release>_<ns>_<pod>` and `<pod>_<container>`; underscores cannot appear in Kubernetes names. Pod names follow Kubernetes: `web-<hash10>-<5>`, `db-0`. `StartPod` starts infra, runs the labeled initContainers in index order (each must exit 0, otherwise it returns `InitError` with a log tail), then starts the main containers. `RunOneShot` runs Jobs and hooks.
- Phase 4: Mapping. `livenessProbe` becomes a native healthcheck with `HealthOnFailure=restart`: exec maps directly, httpGet uses wget/curl and tcpSocket uses `nc` inside the container, and a startupProbe budget extends the start period. Limits map to cgroup limits; a limit is dropped with a warning when its controller is not delegated. `securityContext` maps to user, caps, read-only rootfs, no-new-privileges and seccomp. emptyDir becomes a per-Pod labeled volume (tmpfs for `medium: Memory`). PVCs and claim templates become `<release>_<ns>_<claim>`. ConfigMap, Secret and projected volumes are materialized bind mounts with `:Z` when SELinux is on. `--dev-mount` adds a rw bind with `:z` plus `keep-id` when rootless, and folds into the spec hash.
- Phase 4: on macOS, Secrets go to `$XDG_DATA_HOME/kube-compose/secrets`, because `/run` is neither present nor VM-shared there. They still fail closed without `--allow-disk-secrets`. The E2E suite passes that flag only on darwin. Follow-up: materialize Secrets on tmpfs inside the VM.
- Phase 4: `up` and `down` are minimal; Phase 5 owns diff, rolling updates and full hook semantics. `up` keeps Pods whose name and spec hash are unchanged, replaces the rest (create the new Pod, then remove the old one), removes Pods that left the chart, and runs Jobs and hooks synchronously (`backoffLimit` retries, Pod removed afterwards). `down` removes Pods (kc-ctrl last), emptyDir volumes, the network and the materialized and ctrl dirs, keeps PVC volumes unless `--volumes`, and prunes VIPs. CronJobs are skipped with a warning. `UnprivilegedPortStart` is -1 (unknown) for remote engines such as Podman Machine.
- Phase 4: `make build-ctrl-image` now measures size with `create` plus `export` of the rootfs, because `build --output` is unsupported on remote Podman. It works on both Podman and Docker.
- Phase 4 follow-up: after a full Pod restart (e.g. a VM reboot through `podman-restart`), the kc-ctrl `net-setup` init container does not re-run on its own. `up` re-runs it through `StartPod`.
- Phase 5: `internal/reconcile` covers diff (`Create`/`Update`/`Delete`/`Unchanged` plus `Run` for hooks and Jobs), hooks (weight order, `before-hook-creation`/`hook-succeeded`/`hook-failed`; a kept hook Pod without before-hook-creation blocks the next run, as in Helm) and rollouts. RollingUpdate creates maxSurge Pods as probe-only targets, waits for kc-ctrl Ready, shifts endpoints in one generation, waits for kc-ctrl to apply it, waits `DrainDelay` (2s), then sends SIGTERM with terminationGracePeriodSeconds. A Recreate strategy or a bare Pod is recreated in place. StatefulSets update from the highest ordinal down. `progressDeadlineSeconds` bounds each batch, capped by `--timeout`. Revisions store the structured render, so `rollback` and `--atomic` work without the chart. A failed install with `--atomic` is uninstalled.
- Phase 5: `--ingress-http-port`/`--ingress-https-port` that are not given keep the running kc-ctrl's published ports (`reconcile.IngressPortKeep`). An explicit `0` unpublishes. Without this, an upgrade without the flags replaced kc-ctrl and dropped all Ingress traffic.
- Phase 5: kube-compose reads kc-ctrl `/status` during waits from one `kc-ctrl -status -watch <interval>` exec per session, a JSON line per interval. The stream exits on stdin EOF, on a broken stdout, or after `-watch-for` (5m). If the stream is silent, kube-compose falls back to one-shot execs (e.g. an older kc-ctrl image). Reason: Podman keeps a conmon process alive for `exit_command_delay` (300s) after every exec. Polling every 250ms piled up about 2,300 conmons and got the rootless Podman service OOM-killed in the 4 GiB VM. The driver also removes finished exec sessions (`POST /exec/{id}/remove`). Otherwise they accumulate on the container until removal.
- Phase 5: the Podman driver reports a Pod as `Running` when Podman says `Degraded` only because completed initContainers exited 0. This applies to kc-ctrl's `net-setup` and to app initContainers. Before this, such Pods were skipped as endpoint seeds at the start of an upgrade, and `ps` showed no readiness for them.
- Phase 5: E2E temp dirs must live under `$TMPDIR` on macOS (Podman Machine shares it; `/tmp` is not shared).
- Phase 5 follow-ups: (1) `down` does not run `pre-delete`/`post-delete` hooks yet; they are still listed as ignored. (2) CronJobs are still skipped with a warning; PLAN.md puts their scheduling in kc-ctrl. (3) Most Phase 5 reconciler code landed in `0f00bfa` ("chore: update autopilot"), from an earlier session that stopped before the gate. Commit `b158646` adds the gate tests and fixes.
