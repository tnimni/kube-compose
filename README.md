# kube-compose

Run Helm charts on one machine with Podman or Docker, using Helm's commands and
no Kubernetes cluster.

> **Status: beta (`0.0.1-beta`).** Good for trying charts locally. Read
> [Gaps](#gaps) before relying on it.

## Introduction

`kube-compose` is a single binary. It renders a chart with the embedded Helm SDK
and runs the result directly on the container runtime:

- each replica is a Podman Pod (or, on Docker, a group of containers sharing a
  network namespace);
- each release gets its own network;
- a small unprivileged management Pod, `kc-ctrl`, provides Service DNS, load
  balancing, Ingress, and startup and readiness probes.

```text
kube-compose  --Podman or Docker API-->  one network per release
                                           kc-ctrl: DNS, Service IPs, Ingress, probes
                                           app Pods: init, app and sidecar containers
```

Neither `helm` nor `kubectl` is needed to run it.

## Motivation

`docker compose` is easy to start with, but a team that later moves to
Kubernetes has to rewrite its deployment as manifests or charts. A local
cluster avoids that rewrite, at the price of running an API server, etcd and a
network plugin on a laptop or a single server.

`kube-compose` takes a third route:

- **One source of truth.** The input is a standard Helm chart with its values
  files. There is no Compose YAML or other format.
- **A way up to Kubernetes.** The same chart can be installed with `helm` on a
  cluster. Check [Gaps](#gaps): some Kubernetes features behave differently
  here.
- **No cluster to operate.** Workloads are ordinary containers, with systemd
  units available for a single Linux server.
- **The behaviour apps expect.** Service names resolve, replicas are load
  balanced, and upgrades wait for readiness probes before moving traffic.

## Install

You need rootless Podman (tested with 6.2.1) or Docker 26 or later. On macOS,
start the Podman Machine or Docker Desktop first.

### From a release

Binaries are published for Linux and macOS on `amd64` and `arm64`. Download them
from the [releases page](https://github.com/tnimni/kube-compose/releases), or
with the [GitHub CLI](https://cli.github.com/):

```bash
V=v0.0.1-beta
P=darwin_arm64        # or darwin_amd64, linux_amd64, linux_arm64
gh release download $V -R tnimni/kube-compose -p "kube-compose_${V}_${P}.tar.gz" -p checksums.txt
shasum -a 256 --ignore-missing -c checksums.txt     # Linux: sha256sum
tar -xzf kube-compose_${V}_${P}.tar.gz
sudo install kube-compose_${V}_${P}/kube-compose /usr/local/bin/
kube-compose doctor
```

The macOS binaries are not notarized. If macOS blocks a browser download, run
`xattr -d com.apple.quarantine <path to kube-compose>`.

### From source

Needs Go and `make`:

```bash
make build            # bin/kube-compose
```

The first install pulls `docker.io/tnimni/kc-ctrl:0.0.1-beta` from Docker Hub.
To use your own build, run `make build-ctrl-image` and pass `--ctrl-image`.

## Usage

```bash
kube-compose lint ./mychart
kube-compose install myapp ./mychart --ingress-http-port 8080 --wait
kube-compose status myapp
curl http://localhost:8080/
kube-compose upgrade myapp ./mychart --set image.tag=2 --rollback-on-failure
kube-compose history myapp
kube-compose rollback myapp 1
kube-compose uninstall myapp
```

Nothing is published to the host unless you ask: add an `Ingress` to the chart
and pass `--ingress-http-port`. If the Ingress rule has a `host`, requests must
use it. Add `--runtime docker` to use Docker.

| Command | What it does |
| :--- | :--- |
| `install`, `upgrade`, `uninstall`, `rollback` | manage releases, as in Helm |
| `list`, `status`, `history`, `get` | inspect releases |
| `show`, `template`, `lint` | inspect and check charts |
| `diff upgrade` | preview an upgrade |
| `logs`, `exec` | work with containers, as in `kubectl` |
| `deploy --target systemd` | install as Podman Quadlet units on Linux |
| `doctor` | check the host |

As in Helm, an upgrade without `-f` or `--set` reuses the previous values, and
`uninstall` deletes the release history. Database and other claim volumes are
kept unless you pass `--volumes`.

### Examples

| Chart | Shows |
| :--- | :--- |
| [two-tier](examples/two-tier/README.md) | two services calling each other, one exposed |
| [shop](examples/shop/README.md) | web frontend, API and a seeded PostgreSQL database |

The full guide is [USAGE.md](USAGE.md).

## Gaps

### Bugs

| Problem | Workaround |
| :--- | :--- |
| A Service with `port` 8080 gets no listener, and its traffic reaches the Ingress instead, while the install reports success. Ports 8443 and 19090 are likely affected too (not tested). | Use another Service port; container ports can be anything. |
| `lint` reports CronJobs as supported, but they never run. | None. |
| `lint` says `ExternalName` Services resolve as a CNAME; no code does that. | None. |

### Not implemented

| Feature | Behaviour |
| :--- | :--- |
| `NodePort`, `LoadBalancer` | not published on the host; use an Ingress or `hostPort` |
| Ingress `tls.secretName`, ACME | HTTPS always serves a self-signed certificate |
| `HTTPRoute` (Gateway API) | ignored |
| CronJob scheduling | skipped with a warning |
| `pre-delete`, `post-delete` and test hooks | not run |
| Hooks and Jobs with `deploy --target systemd` | not compiled into units |
| Helm `repo`, `search`, `pull`, `push`, `package`, `registry`, `dependency`, `plugin`, `create`, `verify` | use `helm` |

### Differences from Kubernetes

- Everything runs on one machine: there is no failover, and a DaemonSet has one
  Pod.
- HPA, PodDisruptionBudget, RBAC, NetworkPolicy, quotas, priority and
  scheduling fields are ignored. `--strict` turns them into errors.
- Templates render offline, so Helm's `lookup` returns nothing.

### Platform limits

- **macOS:** Secret volumes are stored on disk and need `--allow-disk-secrets`.
- **Podman Machine:** apps see clients as `kc-ctrl`'s address, so client
  addresses are lost and per-address rate limits are shared.
- **After a VM restart** (Podman Machine), releases stay stopped; run `upgrade`
  again.
- **Docker:** at most 64 Pods per release; `kc-ctrl` does not resolve external
  names; a container restarted outside `kube-compose` may get a new address
  until the next upgrade.

### Testing

- End-to-end tests run on macOS with rootless Podman Machine and Docker Desktop.
  They have not run on a native Linux host.
- The Docker end-to-end suite has not been rerun since the commands changed to
  Helm's.
- Not tested end to end: `oci://` charts, ACME, and removing a systemd release
  on a real systemd host.

## Development

```bash
make build lint test-race
make test-e2e RUNTIME=podman      # or docker
```

### Releasing

GitHub Actions lints, tests and builds every push to `master` and every pull
request. Pushing a version tag also publishes a release with the archives:

```bash
git tag v0.0.2-beta
git push origin v0.0.2-beta
```

The release also publishes `kc-ctrl` to Docker Hub when the version in the
`Makefile` is not there yet. If `kc-ctrl` changed, raise `CTRL_VERSION` in the
`Makefile` and `CtrlImage` in `internal/version` before tagging; otherwise the
published image is kept. This needs the repository secrets `DOCKERHUB_USERNAME`
and `DOCKERHUB_TOKEN`. End-to-end tests do not run in GitHub Actions.

### Documents

- [PLAN.md](PLAN.md): specification
- [AGENTS.md](AGENTS.md): rules every change follows
- [PROGRESS.md](PROGRESS.md): development status

## License

[Apache License 2.0](LICENSE).
