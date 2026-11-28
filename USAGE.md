# Using kube-compose

`kube-compose` runs a Helm chart on one machine with Podman or Docker, without
a Kubernetes cluster. Its commands are Helm's.

For each release it creates a private network, one Pod (or container group) per
replica, and a management Pod, `kc-ctrl`, that provides Service DNS, load
balancing, Ingress and readiness probes.

## Install

You need Go, `make`, and either rootless Podman or Docker 26+. On macOS, start
the Podman Machine (`podman machine start`) or Docker Desktop first.

```bash
make build                       # bin/kube-compose
export PATH="$PWD/bin:$PATH"
kube-compose doctor              # or: doctor --runtime docker
```

## The kc-ctrl image

The first install pulls `docker.io/tnimni/kc-ctrl:0.0.1-beta` from Docker Hub
(`linux/amd64` and `linux/arm64`). No login is needed.

To run your own build instead, for example offline or after changing
`kc-ctrl`:

```bash
make build-ctrl-image CONTAINER_ENGINE=podman   # prints the image name
kube-compose install myapp ./mychart --ctrl-image localhost/kube-compose/kc-ctrl:<version>
```

Pass `--ctrl-image` on every `upgrade` and `rollback` too, or set
`export KUBE_COMPOSE_CTRL_IMAGE=<image>`; otherwise the release returns to the
published image. The example `make` targets build and use a local image with
`LOCAL_CTRL=1`.

To publish a new version, raise `CTRL_VERSION` in the `Makefile` and
`CtrlImage` in `internal/version`, log in with `podman login docker.io`, then run
`make push-ctrl-image`.

## Quick start

```bash
kube-compose lint ./mychart                    # what is supported
kube-compose install myapp ./mychart --ingress-http-port 8080 --wait
kube-compose list
kube-compose status myapp
curl http://localhost:8080/
kube-compose uninstall myapp
```

If your Ingress rule has a `host`, send it:
`curl -H 'Host: app.example.com' http://localhost:8080/`.

A complete two-service chart is in [examples/two-tier](examples/two-tier/README.md).
For a frontend, API and database, see [examples/shop](examples/shop/README.md).

## Commands

| Command | What it does | Same as |
| :--- | :--- | :--- |
| `install RELEASE CHART` | install a new release | `helm install` |
| `upgrade RELEASE CHART` (`--install`) | change a release | `helm upgrade` |
| `uninstall RELEASE...` | remove releases and their history | `helm uninstall` |
| `rollback RELEASE [REVISION]` | return to an earlier revision | `helm rollback` |
| `list`, `status RELEASE` | releases, and one release with its Pods | `helm list`, `helm status` |
| `history RELEASE` | revisions | `helm history` |
| `get values\|manifest\|hooks\|notes\|all RELEASE` | what was deployed | `helm get` |
| `show chart\|values\|readme\|all CHART` | what is in a chart | `helm show` |
| `template [NAME] CHART`, `lint CHART` | render and check locally | `helm template`, `helm lint` |
| `diff upgrade RELEASE CHART` | preview an upgrade | helm-diff plugin |
| `logs`, `exec` | container logs and commands | `kubectl` |
| `deploy RELEASE CHART --target systemd` | production units | kube-compose only |
| `doctor` | check the host | kube-compose only |

Helm commands for repositories, packaging, registries, dependencies and plugins
(`repo`, `search`, `pull`, `push`, `package`, `registry`, `dependency`,
`plugin`, `create`, `verify`) are not provided; use `helm` for those.

## Reaching your app from the host

Nothing is published unless you ask for it.

| Method | How |
| :--- | :--- |
| Ingress (recommended) | Add an `Ingress` to the chart and pass `--ingress-http-port` / `--ingress-https-port`. Later upgrades keep the ports. |
| `hostPort` | Set `ports[].hostPort` on a container. Each port can be bound once, so use one replica and `strategy.type: Recreate`. |
| `NodePort` / `LoadBalancer` | Not published (known gap). |

Ports below 1024 on rootless Linux need a `sysctl` change; `install` prints the
command.

## Service discovery

Pods reach Services by `name`, `name.namespace` or
`name.namespace.svc.cluster.local`, on the Service `port`.

Do not use `8080`, `8443` or `19090` as a Service `port` (a bug: `kc-ctrl`
already listens on them). Container ports can be anything.

## Charts and values

`CHART` is a directory, a `.tgz` archive or an `oci://` reference (with
`--version`).

```bash
kube-compose install myapp ./mychart -f values.prod.yaml --set image.tag=1.4.2
kube-compose get values myapp          # add --all for chart defaults too
```

As with Helm:

- `upgrade` without `-f` or `--set` reuses the previous release's values.
- `upgrade` with them uses only the new ones. To merge, add
  `--reset-then-reuse-values` (new chart defaults) or `--reuse-values` (old
  chart defaults). `--reset-values` drops earlier values.
- `-n` sets the namespace at install; an upgrade keeps it.

For a directory chart, `values.local.yaml` in it is read on every render, below
any `-f` and `--set` values. Disable with `--no-local-values`.

Flags that are not chart values, such as `--dev-mount` and
`--allow-disk-secrets`, must be repeated on each upgrade. Ingress host ports are
kept.

## Upgrade and roll back

Changed Deployments roll over without downtime if they have a readiness probe.

```bash
kube-compose diff upgrade myapp ./mychart -f values.prod.yaml       # preview
kube-compose upgrade myapp ./mychart -f values.prod.yaml --rollback-on-failure
kube-compose upgrade --install myapp ./mychart                      # either case
kube-compose history myapp
kube-compose rollback myapp            # previous revision
kube-compose rollback myapp 2          # a specific one
```

`--atomic` is accepted as an alias of `--rollback-on-failure`. `--dry-run` on
`install` and `upgrade` prints the manifests and changes nothing.

## Day-to-day commands

```bash
kube-compose list --all                # includes --keep-history uninstalls
kube-compose status myapp
kube-compose logs -f deployment/web --release myapp
kube-compose logs kc-ctrl --release myapp              # routing and probe errors
kube-compose exec -it deployment/web --release myapp -- sh
kube-compose exec deployment/web -c sidecar --release myapp -- env
kube-compose lint ./mychart --ignored                  # what will be skipped
kube-compose uninstall myapp                           # keeps PVC volumes
kube-compose uninstall myapp --volumes                 # deletes their data
kube-compose uninstall myapp --keep-history
```

## Local development

Mount source code into a container without editing the chart. The format is
`<workload>/<container>=<host path>:<container path>`:

```bash
kube-compose upgrade --install myapp ./mychart --dev-mount web/app="$PWD/src":/app/src
```

On macOS the host path must be shared with the VM (for example under `/Users`).

## Secrets

Secret volumes must be on tmpfs. macOS has none, so charts that mount Secrets
need `--allow-disk-secrets` there.

## Docker

Pass `--runtime docker` to each command that talks to the runtime, or
`export KUBE_COMPOSE_RUNTIME=docker`. A release stays on the runtime that
created it until `uninstall`.

## After a reboot

On Podman Machine, releases stay `Exited` after the VM restarts. Run
`kube-compose upgrade RELEASE CHART` again; values are reused.

## Production with systemd (Linux, Podman)

Run this on the server. It writes Podman Quadlet units and starts them.

```bash
kube-compose deploy myapp ./mychart -f values.prod.yaml --target systemd \
  --ingress-http-port 8080 --start
kube-compose uninstall myapp
```

Use `--output-dir <dir>` to inspect the units without installing them. Helm
hooks and Jobs are skipped. A release is managed by either `install`/`upgrade`
or `deploy`, not both.

## Environment variables

| Variable | Purpose |
| :--- | :--- |
| `KUBE_COMPOSE_RUNTIME` | `podman` (default) or `docker` |
| `KUBE_COMPOSE_CTRL_IMAGE` | `kc-ctrl` image to use |
| `KUBE_COMPOSE_DATA_DIR` | location of release state and volume files |
| `CONTAINER_HOST`, `DOCKER_HOST` | runtime socket (`unix://` only) |

## Troubleshooting

| Symptom | Fix |
| :--- | :--- |
| `no Podman API socket found` | `podman machine start`, or `systemctl --user start podman.socket` |
| `doctor` reports a `localhost/` `kc-ctrl` image missing | `make build-ctrl-image CONTAINER_ENGINE=<runtime>` |
| pulling `kc-ctrl` fails | check network access to Docker Hub, or build it locally |
| `localhost` refuses the connection | pass `--ingress-http-port`; check `status` |
| `cannot re-use a name that is still in use` | use `upgrade`, or `uninstall` first |
| `has no deployed releases` | use `install`, or `upgrade --install` |
| `502` or wrong response from a Service | check `logs kc-ctrl`; avoid ports 8080, 8443, 19090 |
| release lock held by another command | wait, or pass `--lock-timeout 2m` |

## Not supported

- CronJobs are not scheduled, although `lint` lists them as supported.
- Ingress `tls.secretName` is ignored: HTTPS serves a self-signed certificate.
  ACME cannot be enabled.
- `NodePort`, `HTTPRoute` and `ExternalName` do not work.
- `pre-delete` and `post-delete` hooks do not run.
- HPA, PodDisruptionBudget, RBAC, NetworkPolicy, quotas and scheduling fields
  are ignored. `--strict` makes ignored items an error.

## Manual testing with the example chart

The chart is in [examples/two-tier](examples/two-tier/README.md): a frontend exposed on
port 18080 that calls a backend, which calls it back.
Run every command in this section from the repository root.

### Prerequisites

- Go, `make`, `curl` and the `helm` CLI (used only to package the chart).
- A running runtime: rootless Podman (on macOS `podman machine start <name>`) or Docker.

### Deploy

```bash
make demo-install   # build binaries, package, install
make demo-test    # one request; fails unless both directions work
./bin/kube-compose doctor
```

`doctor` warns about tmpfs on macOS. This chart has no Secrets, so that is fine.

### Manual tests

#### 1. Exposed frontend and load balancing

```bash
curl http://localhost:18080/       # or open it in a browser
for i in $(seq 40); do curl -s http://localhost:18080/; done | grep 'pod:' | sort | uniq -c
```

Expect `backend->frontend: ok`, and all four Pods in the counts.

#### 2. Service-to-service traffic

```bash
./bin/kube-compose status two-tier
./bin/kube-compose exec deployment/frontend --release two-tier -- nslookup backend.default.svc.cluster.local
./bin/kube-compose exec deployment/frontend --release two-tier -- wget -qO- http://backend:9000/cgi-bin/info
./bin/kube-compose exec deployment/backend --release two-tier -- wget -qO- http://frontend/healthz
./bin/kube-compose logs kc-ctrl --release two-tier --tail 20
```

`nslookup` returns a `10.96.x.x` Service IP on Podman.

#### 3. Only kc-ctrl publishes a host port

```bash
podman ps --filter label=io.kube-compose.release=two-tier --format '{{.Names}}  {{.Ports}}'
```

#### 4. Upgrade without downtime

In a second terminal, leave this running. Every line should be `200`:

```bash
while true; do curl -s -o /dev/null -w '%{http_code}\n' http://localhost:18080/; sleep 0.1; done
```

Then:

```bash
./bin/kube-compose diff upgrade two-tier dist/two-tier-0.1.0.tgz --set frontend.greeting=v2
make demo-install DEMO_ARGS='--set frontend.greeting=v2'
make demo-test    # greeting is now v2
```

As with Helm, a later `make demo-install` keeps that value. Return to
`values.yaml` with `make demo-install DEMO_ARGS=--reset-values`.

#### 5. Failed upgrade, automatic rollback, manual rollback

```bash
./bin/kube-compose upgrade two-tier examples/two-tier \
  --set image.tag=no-such-tag --rollback-on-failure --timeout 60s   # expected to fail
make demo-test                                          # old version still serves
./bin/kube-compose history two-tier
./bin/kube-compose rollback two-tier <revision>
```

#### 6. Known bug: Service port 8080

```bash
make demo-install DEMO_ARGS='--set backend.servicePort=8080'   # reports success
curl -i http://localhost:18080/                           # 502, backend unreachable
./bin/kube-compose logs kc-ctrl --release two-tier --tail 20   # "address already in use"
make demo-install DEMO_ARGS=--reset-values                # restore port 9000
```

kc-ctrl's Ingress listens on `:8080` on every address, so `backend:8080` is
answered by the Ingress, which routes the request to the frontend.

### Docker

State is shared between runtimes, so use another release name and port:

```bash
make demo-install   RUNTIME=docker DEMO_RELEASE=two-tier-docker DEMO_HTTP_PORT=18090
make demo-test DEMO_HTTP_PORT=18090
make demo-uninstall RUNTIME=docker DEMO_RELEASE=two-tier-docker
```

### Clean up

```bash
make demo-uninstall
```
