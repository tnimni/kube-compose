# `kube-compose` — Coding Agent Implementation Plan

## 1. Mission & Product Goals

`kube-compose` is a production-grade, single-binary replacement for `docker compose` that uses **Helm charts** as the sole source of truth—no proprietary Compose YAML files.

* **Zero-Migration Path:** Teams start on a laptop or single production VPS with a standard Helm chart (`values.yaml`, `values.local.yaml`, `values.prod.yaml`) and later graduate directly to Kubernetes (EKS, GKE, OpenShift, k3s) via `helm install` with zero manifest rewrites.
* **No Embedded Cluster Overhead:** Runs workloads directly as native **Podman Pods** (primary runtime, including rootless mode and systemd Quadlets for production) and **Docker** pause-linked container groups—without `kube-apiserver`, `etcd`, or CNI bloat.
* **Data-Plane Parity via `kc-ctrl`:** Instead of stripping Kubernetes primitives that applications rely on, a lightweight, unprivileged management pod (`kc-ctrl`) provides in-stack Service DNS (`*.svc.cluster.local`), L4/L7 Service proxying, Ingress with TLS, readiness/startup probing, and CronJob scheduling.

---

## 2. Agent Directives & Non-Negotiable Constraints

Copy these constraints into `AGENTS.md` / `CLAUDE.md` before beginning Phase 0. Every PR and commit must satisfy all of them:

1. **Zero CGo (`CGO_ENABLED=0`):** Both `kube-compose` and `kc-ctrl` must compile as static Go binaries.
   * **DO NOT** import `github.com/containers/podman/v5/pkg/bindings` (introduces CGo/GPGME/Btrfs system header dependencies).
   * Communicate directly with Podman's **libpod REST API** and Docker's **Engine API** over Unix sockets using Go's standard `net/http` with a custom `DialContext`.
2. **Embedded Helm SDK (v4):** Embed `helm.sh/helm/v4` directly (`slog`-based logging, full `apiVersion: v2` chart support). Never shell out to external `helm` or `kubectl` binaries.
3. **Typed Kubernetes Decoding:** Deserialize manifests exclusively via `k8s.io/api` and `k8s.io/apimachinery/pkg/runtime/serializer`. Never hand-roll structs for Kubernetes API objects.
4. **Zero Privileged Socket Mounts in `kc-ctrl`:** `kc-ctrl` must run completely unprivileged (`readOnlyRootFilesystem: true`, `CAP_DROP=ALL`, non-root UID `65532`) with **no access** to `podman.sock` or `docker.sock`.
   * All configuration updates flow through an atomically swapped, read-only mounted JSON file (`/etc/kc-ctrl/config/ctrl-config.json`) watched via `fsnotify`.
   * Liveness restarts are delegated natively to the container runtime (`HealthOnFailure=restart` / native healthchecks).
5. **Zero Proprietary Compose YAML:** Standard Helm charts, OCI chart references, and `values*.yaml` files are the only input contract.
6. **Strict Label Ownership:** Every created runtime resource (pod, container, network, volume) must carry:
   * `io.kube-compose.managed=true`
   * `io.kube-compose.release=<release>`
   * `io.kube-compose.namespace=<namespace>`
   * `io.kube-compose.workload=<kind>/<name>`
   * `io.kube-compose.spec-hash=<sha256-16>`

---

## 3. System Architecture Overview

```text
+-------------------------------------------------------------------+
|                      kube-compose CLI (Go)                        |
|  [Embedded Helm SDK] -> [K8s DAG Planner] -> [State Store (Bolt)] |
+-----------------------------------+-------------------------------+
                                    |
         +--------------------------+--------------------------+
         | (Dev / Direct API)                                  | (Prod / Systemd)
         v                                                     v
+------------------------+                          +---------------------+
| Runtime Driver Layer   |                          | Quadlet Compiler    |
| - Podman (libpod API)  |                          | (.pod, .container,  |
| - Docker (Moby API)    |                          |  .network, .volume) |
+-----------+------------+                          +----------+----------+
            |                                                  |
            v                                                  v
+-------------------------------------------------------------------------+
|                     Isolated Project Bridge Network                     |
|                                                                         |
|  +---------------------------+     +---------------------------------+  |
|  | kc-ctrl (Management Pod)  |     | App Pod (Native Podman Pod)     |  |
|  | - Embedded DNS (*.svc)    |<--->| - infra/pause (shared localhost)|  |
|  | - L4/L7 Service Proxy     |     | - initContainers (sequential)   |  |
|  | - Ingress (HTTP/TLS)      |     | - app + sidecar containers      |  |
|  | - Probe & CronJob Runner  |     | - tmpfs Secrets / CM mounts     |  |
|  +---------------------------+     +---------------------------------+  |
+-------------------------------------------------------------------------+
```

### Kubernetes Resource Support Matrix

| Kubernetes Resource / Field | Handling Tier | Implementation Strategy |
| :--- | :--- | :--- |
| `Deployment`, `StatefulSet`, `DaemonSet` | Native Runtime | Mapped to native Podman Pods (or Docker pause-linked container groups). `StatefulSet` enforces ordered startup (`app-0`, `app-1`) and stable per-ordinal volumes. |
| `InitContainer` | Native Runtime | Executed sequentially to exit code `0` inside the target Pod's network/volume namespaces before main containers start. |
| `ConfigMap`, `Secret` | Native Runtime | Rendered using Kubelet's atomic `..data` symlink layout. `Secret` volumes use RAM-backed `tmpfs` (`0700`/`0600`) to prevent plaintext disk persistence. |
| `PersistentVolumeClaim` | Native Runtime | Mapped to labeled Podman/Docker named volumes. Supports `subPath` and `readOnly` mounts. |
| `Service` (`ClusterIP`, `NodePort`, `Headless`) | `kc-ctrl` | Embedded DNS for `<svc>`, `<svc>.<ns>`, `<svc>.<ns>.svc.cluster.local`. L4 TCP/UDP proxy handles `port -> targetPort` mapping and multi-replica load balancing. Headless returns direct ready Pod IPs. |
| `Ingress` / `HTTPRoute` | `kc-ctrl` | Embedded HTTP/HTTPS reverse proxy with Host/Path routing, WebSockets, dev self-signed TLS, and prod ACME (`autocert`). |
| `startupProbe`, `readinessProbe`, `livenessProbe` | Hybrid | `startupProbe` & `readinessProbe` evaluated over bridge network by `kc-ctrl` to gate traffic. `livenessProbe` translated to native runtime healthchecks + restart policy. |
| `Job`, `CronJob`, Helm Hooks | CLI / `kc-ctrl` | Helm `pre-*`/`post-*` hooks run synchronously by CLI in weight order. `CronJob` schedules managed cleanly. |
| `resources.limits`, `securityContext` | Native Runtime | Translated to cgroup v2 CPU/memory limits, `--user`, `--read-only`, `--cap-drop`, and `seccomp`. |
| `HPA`, `PDB`, `RBAC`, `PriorityClass`, `Affinity` | Graceful No-Op | Logged cleanly as degraded/ignored via `kube-compose lint --ignored` (errors under `--strict`). |

---

## 4. Repository Structure & Pinned Dependencies

### Core Go Dependencies

| Responsibility | Package |
| :--- | :--- |
| CLI framework | `github.com/spf13/cobra` |
| Chart rendering & OCI pull | `helm.sh/helm/v4` (`pkg/action`, `pkg/chart/v2`, `pkg/engine`, `pkg/registry`) |
| Kubernetes typed object model | `k8s.io/api`, `k8s.io/apimachinery` |
| Local release state & IPAM | `go.etcd.io/bbolt` |
| Embedded DNS (`kc-ctrl`) | `github.com/miekg/dns` |
| Config hot-reload (`kc-ctrl`) | `github.com/fsnotify/fsnotify` |
| CronJob scheduler (`kc-ctrl`) | `github.com/robfig/cron/v3` |
| Auto-TLS / ACME (`kc-ctrl`) | `golang.org/x/crypto/acme/autocert` |

### Directory Layout

```text
kube-compose/
├── AGENTS.md                       # Hard rules & test commands for the coding agent
├── PLAN.md                         # This implementation plan
├── Makefile                        # build, build-ctrl-image, test-unit, test-e2e, lint
├── Containerfile.ctrl              # FROM scratch static image for kc-ctrl
├── cmd/
│   ├── kube-compose/main.go        # CLI entrypoint (Cobra commands)
│   └── kc-ctrl/main.go             # Management pod entrypoint
├── pkg/
│   └── ctrlconfig/v1/schema.go     # Frozen JSON contract between kube-compose and kc-ctrl
├── internal/
│   ├── helm/                       # Chart loader, OCI client, values.local.yaml merge, renderer
│   ├── k8s/                        # YAML multi-doc decoder, compatibility linter, DAG, hashing
│   ├── state/                      # BoltDB store (revisions, Service VIP IPAM, release locks)
│   ├── materializer/               # ConfigMap/Secret atomic ..data symlink writer (tmpfs Secrets)
│   ├── runtime/
│   │   ├── driver.go               # Frozen Driver interface & normalized runtime models
│   │   ├── podman/                 # Pure-Go libpod Unix socket client + pasta/Netavark helpers
│   │   ├── docker/                 # Pure-Go Moby Unix socket client + pause-pod emulation
│   │   └── quadlet/                # Systemd Quadlet (.pod, .container, .network, .volume) compiler
│   ├── reconcile/                  # Diff engine, Helm hook runner, rolling update & atomic rollback
│   └── ctrl/                       # kc-ctrl internals: dns/, proxy/, ingress/, probe/, reload/, status/
└── test/
    ├── charts/                     # Fixture Helm charts for deterministic integration & E2E tests
    └── e2e/                        # Real Podman (rootless) & Docker test suites
```

---

## 5. Frozen Internal Contracts (Implement Before Phase 1)

These two contracts lock the boundaries between the reconciler, runtime drivers, and `kc-ctrl`. Do not alter their semantics without updating both sides atomically.

### 5.1 Runtime Driver Interface (`internal/runtime/driver.go`)

```go
package runtime

import (
	"context"
	"io"
)

type Capabilities struct {
	RuntimeName            string // "podman" | "docker"
	Version                string
	Rootless               bool
	CgroupV2               bool
	UnprivilegedPortStart  int
	SupportsNetavarkRoutes bool
	SELinuxEnforcing       bool
}

type Driver interface {
	Name() string
	DetectCapabilities(ctx context.Context) (Capabilities, error)

	// Network & Volumes
	EnsureNetwork(ctx context.Context, spec NetworkSpec) (NetworkInfo, error)
	RemoveNetwork(ctx context.Context, name string) error
	EnsureVolume(ctx context.Context, spec VolumeSpec) error
	RemoveVolume(ctx context.Context, name string) error

	// Pod Lifecycle (Native Podman Pod or Docker pause-linked group)
	CreatePod(ctx context.Context, spec PodSpec) (PodStatus, error)
	StartPod(ctx context.Context, podID string) error
	StopPod(ctx context.Context, podID string, graceSeconds int) error
	RemovePod(ctx context.Context, podID string, force bool) error
	ListPods(ctx context.Context, release string) ([]PodStatus, error)

	// One-shot Jobs & InitContainers (blocks until exit or context cancel).
	// The exited container stays in the Pod, for its logs.
	RunOneShot(ctx context.Context, podID string, spec ContainerSpec) (int, error)

	// Inspection & Operations
	StreamLogs(ctx context.Context, podID, container string, opts LogOpts, out io.Writer) error
	Exec(ctx context.Context, podID, container string, cmd []string, opts ExecOpts) (int, error)
}
```

### 5.2 Management Pod Config Contract (`pkg/ctrlconfig/v1/schema.go`)

`kube-compose` writes a temporary file and atomically calls `os.Rename` to `/etc/kc-ctrl/config/ctrl-config.json` (mounted read-only inside `kc-ctrl`). `kc-ctrl` watches the parent directory and applies reloads atomically without dropping active connections.

```go
package v1

type Config struct {
	Generation  int64           `json:"generation"`
	Release     string          `json:"release"`
	Namespace   string          `json:"namespace"`
	UpstreamDNS []string        `json:"upstreamDNS"`
	AdminAddr   string          `json:"adminAddr"` // e.g., ":19090" for /status polling
	Services    []ServiceConfig `json:"services"`
	Ingresses   []IngressConfig `json:"ingresses"`
	Probes      []ProbeTarget   `json:"probes"`
}

type ServiceConfig struct {
	Name      string        `json:"name"`
	Namespace string        `json:"namespace"`
	ClusterIP string        `json:"clusterIP"` // Virtual IP on kc-ctrl or "None" (headless)
	Ports     []ServicePort `json:"ports"`
	Endpoints []Endpoint    `json:"endpoints"`
}

type ServicePort struct {
	Name       string `json:"name,omitempty"`
	Protocol   string `json:"protocol"` // "TCP" | "UDP"
	Port       int32  `json:"port"`
	TargetPort int32  `json:"targetPort"`
	NodePort   int32  `json:"nodePort,omitempty"`
}

type Endpoint struct {
	PodID   string `json:"podID"`
	PodIP   string `json:"podIP"`
	PodName string `json:"podName"`
}

type IngressConfig struct {
	Name        string        `json:"name"`
	Namespace   string        `json:"namespace"`
	TLSEnabled  bool          `json:"tlsEnabled"`
	TLSMode     string        `json:"tlsMode"` // "selfsigned" | "acme" | "secret"
	TLSCertPath string        `json:"tlsCertPath,omitempty"`
	TLSKeyPath  string        `json:"tlsKeyPath,omitempty"`
	Rules       []IngressRule `json:"rules"`
}

type IngressRule struct {
	Host        string `json:"host"`
	Path        string `json:"path"`
	PathType    string `json:"pathType"` // "Prefix" | "Exact"
	ServiceName string `json:"serviceName"`
	ServicePort int32  `json:"servicePort"`
}

type ProbeTarget struct {
	PodID         string     `json:"podID"`
	PodIP         string     `json:"podIP"`
	ContainerName string     `json:"containerName"`
	Startup       *ProbeSpec `json:"startup,omitempty"`
	Readiness     *ProbeSpec `json:"readiness,omitempty"`
}

type ProbeSpec struct {
	Type                string            `json:"type"` // "httpGet" | "tcpSocket" | "grpc"
	Host                string            `json:"host,omitempty"`
	Port                int32             `json:"port"`
	Path                string            `json:"path,omitempty"`
	Scheme              string            `json:"scheme,omitempty"` // "HTTP" | "HTTPS"
	HTTPHeaders         map[string]string `json:"httpHeaders,omitempty"`
	GRPCService         string            `json:"grpcService,omitempty"`
	InitialDelaySeconds int32             `json:"initialDelaySeconds"`
	PeriodSeconds       int32             `json:"periodSeconds"`
	TimeoutSeconds      int32             `json:"timeoutSeconds"`
	SuccessThreshold    int32             `json:"successThreshold"`
	FailureThreshold    int32             `json:"failureThreshold"`
}
```

---

## 6. Phased Implementation Plan & Verification Gates

Execute phases strictly in order. **Do not begin Phase $N+1$ until every check in Phase $N$'s gate exits with code `0`.**

### Phase 0: Repository Bootstrap & Fixture Charts
* **Scope:**
  * Initialize `go.mod`, `Makefile`, `.golangci.yml`, `AGENTS.md`, and `Containerfile.ctrl`.
  * Create Cobra CLI skeleton in `cmd/kube-compose/main.go` and `kc-ctrl` skeleton in `cmd/kc-ctrl/main.go`.
  * Define frozen contract files: `pkg/ctrlconfig/v1/schema.go` and `internal/runtime/driver.go`.
  * Author 5 deterministic fixture Helm charts under `test/charts/`:
    1. `minimal-web`: `Deployment` (2 replicas) + `Service` + `ConfigMap` + `Secret`.
    2. `init-and-sidecar`: Pod with sequential `initContainers`, shared `emptyDir`, and sidecar talking over `localhost`.
    3. `stateful-headless`: `StatefulSet` (2 replicas) + Headless `Service` + `volumeClaimTemplates` PVC.
    4. `ingress-probes`: `Deployment` with `startupProbe`/`readinessProbe`/`livenessProbe` + `Ingress` + Helm `pre-install` hook `Job`.
    5. `bad-rollout`: Value-togglable failing readiness probe to validate `--atomic` rollback.
* **Verification Gate:**
  * `CGO_ENABLED=0 make build` produces static `bin/kube-compose` and `bin/kc-ctrl`.
  * `make lint` passes cleanly.
  * `./bin/kube-compose --help` exits `0`.

### Phase 1: Helm v4 Renderer, K8s Decoder & DAG Planner
* **Scope:**
  * `internal/helm/`: Load local chart dirs, `.tgz` archives, and `oci://` charts via Helm v4 SDK; merge `-f` files, `--set` flags, and auto-detect `values.local.yaml` (unless `--no-local-values`); render templates with release/namespace metadata; parse `helm.sh/hook`, `helm.sh/hook-weight`, and `helm.sh/hook-delete-policy`.
  * `internal/k8s/`: Multi-doc YAML splitter and typed `k8s.io/api` decoder; compatibility linter producing `Supported` / `Degraded` / `Unsupported` diagnostics (with `--strict` exit code `1`); topological DAG planner ordering `Namespace` -> `ConfigMap`/`Secret`/`PVC` -> `PreHooks` -> `StatefulSet`/`Deployment`/`DaemonSet` -> `Service` -> `Ingress` -> `PostHooks`.
  * Wire CLI commands: `kube-compose template <chart>` and `kube-compose lint <chart> [--strict]`.
* **Verification Gate:**
  * `go test -race ./internal/helm/... ./internal/k8s/...` passes.
  * Unit tests decode all 5 fixture charts, assert exact DAG dependency ordering, validate hook weight sorting, and emit a `WARN` if a chart uses Helm's `lookup` function.

### Phase 2: State Store, Spec Hashing & Volume Materializer
* **Scope:**
  * `internal/state/`: BoltDB store at `$XDG_DATA_HOME/kube-compose/state.db` (rootless) or `/var/lib/kube-compose/state.db` (root). Implements release revision history, per-release advisory locking, and deterministic Service Virtual IP allocation (default CIDR `10.96.0.0/16` per release).
  * `internal/k8s/hash.go`: Canonical SHA-256 hashing of Pod templates **including** referenced `ConfigMap` and `Secret` data hashes so config mutations automatically trigger rolling updates.
  * `internal/materializer/`: Writes `ConfigMap` and `Secret` directories using Kubelet's atomic `..data` symlink swap (`..<timestamp>/` + atomic `rename` of symlink). For `Secret` volumes, place files under RAM-backed `tmpfs` (`/run/user/$UID/kube-compose/` or `/run/kube-compose/`) with `0700`/`0600` permissions; verify `tmpfs` mount type and fail closed unless `--allow-disk-secrets` is set.
* **Verification Gate:**
  * `go test -race ./internal/state/... ./internal/materializer/... ./internal/k8s/...` passes.
  * Concurrency test verifies atomic symlink swaps never produce `ENOENT` for concurrent readers.
  * Tests confirm Secret mutation alters the Pod spec hash and Service VIPs remain stable across upgrades.

### Phase 3: `kc-ctrl` Management Pod
* **Scope:**
  * `internal/ctrl/dns/`: `miekg/dns` UDP+TCP server resolving `<svc>`, `<svc>.<ns>`, `<svc>.<ns>.svc.cluster.local` (`A`/`AAAA`/`SRV`). Headless Services return only currently **ready** Pod IPs. Strips loopback and self IPs from upstream forwarders to prevent DNS loops (except Docker's resolver `127.0.0.11`, served inside kc-ctrl's own namespace).
  * `internal/ctrl/probe/`: Concurrent prober for `httpGet`, `tcpSocket`, and `grpc`. `startupProbe` gates `readinessProbe`. Exposes `/status` JSON endpoint on `AdminAddr` reporting per-pod readiness and active config generation.
  * `internal/ctrl/proxy/`:
    * L4 TCP/UDP listeners bound per Service Virtual IP (`<ClusterIP>:<port>`) forwarding to ready Pod `targetPort`s with round-robin balancing and graceful connection draining.
    * L7 HTTP/HTTPS Ingress proxy matching `Host` and `PathType` (`Prefix`, `Exact`), supporting WebSockets, `X-Forwarded-*` headers, dev self-signed TLS, and prod ACME (`autocert`).
  * `internal/ctrl/reload/`: `fsnotify` watcher on `/etc/kc-ctrl/config/` applying zero-downtime hot reloads.
  * `Containerfile.ctrl`: Multi-stage build producing a static scratch image under 15 MB running as UID `65532`.
* **Verification Gate:**
  * `go test -race ./internal/ctrl/...` passes.
  * Integration test spawns `kc-ctrl` against mock backends, flips a backend `/readyz` from `200` to `503`, and verifies: (1) DNS resolves `svc.default.svc.cluster.local`, (2) unhealthy backend is removed from L4/L7 routing within 2 probe intervals, (3) live JSON config reload adds a new Service with zero dropped in-flight requests.
  * `make build-ctrl-image` builds `Containerfile.ctrl` cleanly and verifies final image size is under 15 MB.

### Phase 4: Podman Native Driver (Primary Runtime)
* **Scope:**
  * `internal/runtime/podman/`:
    * Pure-Go HTTP-over-Unix-socket client targeting libpod REST API (`/v5.0.0/libpod/...`). Auto-detects `$CONTAINER_HOST`, `$XDG_RUNTIME_DIR/podman/podman.sock`, and `/run/podman/podman.sock`.
    * `DetectCapabilities()`: checks rootless mode, `pasta` availability, cgroup v2, SELinux mode, and `/proc/sys/net/ipv4/ip_unprivileged_port_start`.
    * Networking: creates isolated project Netavark bridge network with static route for the Service Virtual CIDR pointing to `kc-ctrl`'s bridge IP, with automatic fallback to secondary IPs attached to `kc-ctrl`'s network interface when Netavark route injection is unavailable.
    * Native Pods: creates Podman Pods with `--dns <kc-ctrl-ip>` and `--dns-search <ns>.svc.cluster.local svc.cluster.local`.
    * Sequential `initContainers` executed via `RunOneShot` inside the Pod's namespaces before main containers start.
    * Maps `livenessProbe` to native Podman container healthchecks (`HealthOnFailure=restart`), `resources.limits` to cgroup limits, `securityContext` to user/caps/readonly-rootfs, and `--dev-mount <workload>/<container>=<host>:<dest>` with `keep-id` userns mapping and SELinux `:z`/`:Z` relabeling when enforcing.
* **Verification Gate:**
  * E2E suite against real rootless Podman deploys `minimal-web`, `init-and-sidecar`, and `stateful-headless`, verifying sidecar `localhost` sharing, `initContainer` ordering, `StatefulSet` ordinal volumes, and cross-pod DNS resolution (`curl http://web.default.svc.cluster.local`).

### Phase 5: Reconciler, Hooks, Zero-Downtime Rollouts & CLI UX
* **Scope:**
  * `internal/reconcile/`:
    * Computes diff between live labeled pods and desired DAG (`Create`, `Update`, `Delete`, `Unchanged`).
    * Executes Helm `pre-install`, `pre-upgrade`, `post-install`, and `post-upgrade` hooks in weight order, honoring `hook-delete-policy`.
    * **Zero-Downtime Rolling Update:** Creates `maxSurge` new Pod(s) -> pushes updated `ctrl-config.json` with new probe targets -> polls `kc-ctrl` `/status` until replacement Pod(s) pass `startupProbe` + `readinessProbe` -> shifts Service/Ingress endpoints -> drains and sends `SIGTERM` to old Pod(s) honoring `terminationGracePeriodSeconds`.
    * **Atomic Rollback (`--rollback-on-failure`, alias `--atomic` / `rollback <release> <rev>`):** On probe timeout or hook failure, removes failed surge Pods, restores previous `ctrl-config.json`, and reconciles prior revision.
  * Complete CLI commands, named and behaving as Helm's (§7): `install`, `upgrade`, `uninstall`, `rollback`, `list`, `status`, `history`, `get`, `show`, `diff upgrade`, `logs`, `exec`, `lint --ignored`.
* **Verification Gate:**
  * E2E rollout test runs `ingress-probes` under continuous HTTP load (`10 req/s`), triggers a rolling upgrade, and asserts **0 HTTP 5xx responses** during transition.
  * E2E rollback test deploys `bad-rollout` with `--atomic` and verifies automatic rollback to revision 1 with healthy traffic restored.

### Phase 6: Production Systemd & Podman Quadlet Compiler
* **Scope:**
  * `internal/runtime/quadlet/`: Compiles a rendered Helm release and `kc-ctrl` into declarative Podman Quadlet unit files:
    * `<release>.network`
    * `<release>-<pvc>.volume`
    * `<release>-kc-ctrl.pod` + `.container` (`ReadOnly=true`, `DropCapability=ALL`, `Restart=always`)
    * `<release>-<workload>-<ordinal>.pod` + `.container` (`After=<release>-kc-ctrl.service`, cgroup resource limits, native healthchecks, `ExecStartPre` for `initContainers`)
  * Wire CLI command: `kube-compose deploy <release> <chart> --target systemd [--output-dir <dir>]` (writes to `/etc/containers/systemd/` or `~/.config/containers/systemd/` and runs `systemctl [--user] daemon-reload`).
* **Verification Gate:**
  * Golden-file unit tests validate rendered Quadlet files against Podman's `quadlet --dryrun` generator with zero warnings or errors.

### Phase 7: Docker Driver Parity & Production Hardening
* **Scope:**
  * `internal/runtime/docker/`: Pure-Go Docker Engine API Unix socket client implementing `Driver`. Emulates Pods via a minimal `registry.k8s.io/pause:3.10` container per Pod and attaches init/app/sidecar containers via `NetworkMode: "container:<pauseID>"` and `IpcMode: "container:<pauseID>"`.
  * Hardening: graceful `SIGINT`/`SIGTERM` cancellation during `install` and `upgrade`, BoltDB release lock contention handling, and `kube-compose doctor` command checking host prerequisites (runtime socket, `pasta`, cgroup v2, unprivileged port start, `tmpfs`, SELinux).
* **Verification Gate:**
  * Full E2E test suite (`minimal-web`, `init-and-sidecar`, `stateful-headless`, `ingress-probes`, `bad-rollout`) passes cleanly against **both** `--runtime podman` and `--runtime docker`.

---

## 7. Target CLI Reference

Commands, argument order and value handling follow Helm. `diff upgrade` follows
the helm-diff plugin, `logs` and `exec` follow `kubectl`, and `deploy` and
`doctor` are kube-compose's own.

```bash
# Local development (uses values.yaml + auto-merges values.local.yaml if present)
kube-compose install myapp ./chart

# Dev hot-reload without editing the Helm chart
kube-compose upgrade --install myapp ./chart --dev-mount web/app=./src:/app/src

# Preview exact runtime changes before deploying
kube-compose diff upgrade myapp ./chart -f values.prod.yaml

# Atomic upgrade with zero-downtime rolling updates
kube-compose upgrade myapp ./chart -f values.prod.yaml --rollback-on-failure

# Production single-node deployment via Podman Quadlets + systemd
kube-compose deploy myapp ./chart -f values.prod.yaml --target systemd

# Day-2 operations
kube-compose list
kube-compose status myapp
kube-compose logs -f deployment/api
kube-compose exec deployment/api -c app -- sh
kube-compose history myapp
kube-compose rollback myapp 2
kube-compose get values myapp
kube-compose lint ./chart --ignored
kube-compose doctor
kube-compose uninstall myapp
```

---

## 8. High-Risk Edge Cases Checklist

Design proactively around these five pitfalls:

1. **Netavark Service CIDR Routing in Rootless Mode:** Rootless `pasta` runs inside a user + network namespace. Verify static route support on the host Podman version in `DetectCapabilities()` and maintain the tested secondary-IP-per-Service fallback on `kc-ctrl`'s bridge interface so rootless Linux and macOS Podman Machine both work reliably.
2. **Unprivileged Port Binding (`80`/`443`):** Never crash with an opaque bind error when `net.ipv4.ip_unprivileged_port_start > 80`. Detect it upfront, support `--ingress-http-port` / `--ingress-https-port` remapping, and print the exact `sysctl` command when needed.
3. **DNS Forwarding Loops in `kc-ctrl`:** When auto-discovering upstream resolvers from `/etc/resolv.conf`, strip `127.0.0.1`, `::1`, and `kc-ctrl`'s own bridge IP before configuring upstream forwarding.
4. **SELinux Bind-Mount Relabeling:** On Fedora/RHEL/CentOS hosts with SELinux enforcing, automatically apply `:z` (shared) or `:Z` (private) labels to materialized `ConfigMap`, `Secret`, and `--dev-mount` host paths.
5. **Helm `lookup` Template Function:** Offline Helm rendering returns empty maps for `lookup`. Detect `lookup` usage in `internal/k8s/` linting and emit a clear warning explaining the offline behavior.