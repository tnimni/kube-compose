# AGENTS.md

`kube-compose`: a single-binary `docker compose` replacement whose only input is Helm charts. It runs workloads as Podman Pods (primary) or Docker pause-linked groups, with an unprivileged management pod (`kc-ctrl`) for DNS, proxy, Ingress, probes and CronJobs.

[PLAN.md](PLAN.md) is the full spec. This file holds the rules every commit must satisfy. Progress lives in [PROGRESS.md](PROGRESS.md).

## Non-negotiable constraints

1. **Zero CGo.** `kube-compose` and `kc-ctrl` compile as static binaries with `CGO_ENABLED=0`.
2. **Pure-Go socket clients.** Talk to Podman's libpod REST API (`/v5.0.0/libpod/...`) and Docker's Engine API over Unix sockets using standard `net/http` with a custom `DialContext`. **Never import `github.com/containers/podman/v5/pkg/bindings`.**
3. **Helm v4 SDK.** Embed `helm.sh/helm/v4` (`slog` logging, full `apiVersion: v2` chart support). **Never shell out to `helm` or `kubectl`.**
4. **Typed Kubernetes decoding.** Deserialize manifests only through `k8s.io/api` and `k8s.io/apimachinery/pkg/runtime/serializer`. Never hand-roll structs for Kubernetes API objects.
5. **Unprivileged `kc-ctrl`.** `readOnlyRootFilesystem: true`, `CAP_DROP=ALL`, UID `65532`, and **no access** to `podman.sock` or `docker.sock`.
   - Config arrives only as `/etc/kc-ctrl/config/ctrl-config.json`: mounted read-only, written to a temp file then `os.Rename`d, watched via `fsnotify` on the parent directory. Reloads must not drop active connections.
   - Liveness restarts belong to the container runtime (native healthchecks, `HealthOnFailure=restart`).
6. **No Compose YAML.** Inputs are Helm charts (directory, `.tgz`, `oci://`) and `values*.yaml` files. No proprietary formats.
7. **Label ownership.** Every pod, container, network and volume created carries all of:
   - `io.kube-compose.managed=true`
   - `io.kube-compose.release=<release>`
   - `io.kube-compose.namespace=<namespace>`
   - `io.kube-compose.workload=<kind>/<name>`
   - `io.kube-compose.spec-hash=<sha256-16>`

   Never modify or delete a runtime resource that lacks these ownership labels.

## Frozen contracts

Defined in PLAN.md §5; create them verbatim in Phase 0. Do not change their semantics without updating both sides in the same commit.

- `internal/runtime/driver.go`: runtime `Driver` interface and `Capabilities`.
- `pkg/ctrlconfig/v1/schema.go`: JSON contract between `kube-compose` and `kc-ctrl`.

## Required behaviors

- **Secrets:** materialize on tmpfs (`/run/user/$UID/kube-compose/` or `/run/kube-compose/`) with `0700`/`0600`. Verify the mount type and fail closed unless `--allow-disk-secrets`.
- **ConfigMap/Secret volumes:** Kubelet atomic layout (`..<timestamp>/` plus atomic rename of the `..data` symlink). Readers must never see `ENOENT`.
- **Spec hash:** canonical SHA-256 of the Pod template **including** referenced ConfigMap and Secret data hashes.
- **Service VIPs:** deterministic per release (default `10.96.0.0/16`) and stable across upgrades.
- **Probes:** `kc-ctrl` evaluates startup and readiness (startup gates readiness); liveness maps to runtime healthchecks. Headless Services resolve only to ready Pod IPs.
- **Ordering:** initContainers run sequentially to exit `0` before main containers; StatefulSets start in ordinal order with stable per-ordinal volumes; Helm hooks run synchronously in weight order and honor `hook-delete-policy`.
- **Unsupported resources** (HPA, PDB, RBAC, PriorityClass, Affinity): logged no-op, visible in `lint --ignored`, error under `--strict`.

## High-risk edge cases

1. **Rootless Service CIDR routing:** detect Netavark static route support in `DetectCapabilities()`. Keep the tested secondary-IP-per-Service fallback on `kc-ctrl` working on rootless Linux and macOS Podman Machine.
2. **Ports 80/443:** if `net.ipv4.ip_unprivileged_port_start > 80`, detect it up front (no opaque bind errors), support `--ingress-http-port` / `--ingress-https-port`, and print the exact `sysctl` command.
3. **DNS loops:** strip `127.0.0.1`, `::1` and `kc-ctrl`'s own bridge IP from upstream resolvers.
4. **SELinux:** when enforcing, relabel ConfigMap, Secret and `--dev-mount` host paths with `:z` (shared) or `:Z` (private).
5. **Helm `lookup`:** returns empty maps offline. Detect it in `internal/k8s/` linting and warn clearly.

## Layout and dependencies

| Path | Contents |
| :--- | :--- |
| `cmd/kube-compose/`, `cmd/kc-ctrl/` | Entrypoints |
| `pkg/ctrlconfig/v1/` | Frozen config contract |
| `internal/{helm,k8s,state,materializer,reconcile}/` | Rendering, decoding/DAG/hashing, BoltDB state, volume writer, diff/rollout |
| `internal/runtime/{podman,docker,quadlet}/` | Drivers and Quadlet compiler |
| `internal/ctrl/{dns,proxy,ingress,probe,reload,status}/` | `kc-ctrl` internals |
| `test/charts/`, `test/e2e/` | Fixture charts and real-runtime tests |

Use these for their roles: `spf13/cobra`, `helm.sh/helm/v4`, `k8s.io/api` + `apimachinery`, `go.etcd.io/bbolt`, `miekg/dns`, `fsnotify/fsnotify`, `robfig/cron/v3`, `golang.org/x/crypto/acme/autocert`.

## Commands

The Makefile is created in Phase 0 and must provide these targets.

```bash
CGO_ENABLED=0 make build          # static bin/kube-compose and bin/kc-ctrl
make build-ctrl-image             # Containerfile.ctrl: scratch, UID 65532, < 15 MB
make push-ctrl-image              # publish CTRL_VERSION for amd64 + arm64 (needs a registry login)
make lint                         # golangci-lint, config in .golangci.yml
make test-unit                    # unit tests
make test-e2e                     # real rootless Podman / Docker suites
CGO_ENABLED=1 go test -race ./... # race detector; required before every commit with Go code
./bin/kube-compose --help         # smoke test
```

`CGO_ENABLED=0` governs shipped binaries. The race detector needs cgo on Linux, so do not export `CGO_ENABLED=0` globally in the Makefile or shell.

## Phase-gate rules

1. Execute Phases 0–7 strictly in order. **Do not start Phase N+1 until every check in Phase N's gate exits `0`.**
2. A gate is its command in PROGRESS.md **plus** every assertion listed for that phase in PLAN.md §6.
3. Never get a gate to pass by skipping, deleting or weakening tests, disabling linters, or editing the gate. A `t.Skip` or an empty test package is not a pass.
4. If a gate cannot run (missing tool, runtime or OS feature), leave the phase `IN_PROGRESS`, record the blocker in PROGRESS.md, and stop to report it.
5. On completion, set the phase to `DONE` in PROGRESS.md with the SHA of the commit that passed the gate.
6. Commit locally in small, coherent steps. Do not push unless the user asks.
