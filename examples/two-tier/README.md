# two-tier

Two services that call each other by Service DNS. Only the frontend is reachable
from the host, through an Ingress.

```text
host :18080 -> kc-ctrl (Ingress) -> frontend:80 -> backend:9000
                                    frontend:80 <- backend (callback)
```

Run every command from the repository root.

## Prerequisites

- Go, `make`, `curl` and the `helm` CLI (used only to package the chart).
- A running runtime: rootless Podman (on macOS `podman machine start <name>`) or Docker.

## Deploy

```bash
make demo-install   # build binaries, package, install
make demo-test    # one request; fails unless both directions work
./bin/kube-compose doctor
```

Add `LOCAL_CTRL=1` to build `kc-ctrl` from this checkout instead of pulling it.
`doctor` warns about tmpfs on macOS. This chart has no Secrets, so that is fine.

## Manual tests

### 1. Exposed frontend and load balancing

```bash
curl http://localhost:18080/       # or open it in a browser
for i in $(seq 40); do curl -s http://localhost:18080/; done | grep 'pod:' | sort | uniq -c
```

Expect `backend->frontend: ok`, and all four Pods in the counts.

### 2. Service-to-service traffic

```bash
./bin/kube-compose status two-tier
./bin/kube-compose exec deployment/frontend --release two-tier -- nslookup backend.default.svc.cluster.local
./bin/kube-compose exec deployment/frontend --release two-tier -- wget -qO- http://backend:9000/cgi-bin/info
./bin/kube-compose exec deployment/backend --release two-tier -- wget -qO- http://frontend/healthz
./bin/kube-compose logs kc-ctrl --release two-tier --tail 20
```

`nslookup` returns a `10.96.x.x` Service IP on Podman.

### 3. Only kc-ctrl publishes a host port

```bash
podman ps --filter label=io.kube-compose.release=two-tier --format '{{.Names}}  {{.Ports}}'
```

### 4. Upgrade without downtime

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

### 5. Failed upgrade, automatic rollback, manual rollback

```bash
./bin/kube-compose upgrade two-tier examples/two-tier \
  --set image.tag=no-such-tag --rollback-on-failure --timeout 60s   # expected to fail
make demo-test                                          # old version still serves
./bin/kube-compose history two-tier
./bin/kube-compose rollback two-tier <revision>
```

### 6. Known bug: Service port 8080

```bash
make demo-install DEMO_ARGS='--set backend.servicePort=8080'   # reports success
curl -i http://localhost:18080/                           # 502, backend unreachable
./bin/kube-compose logs kc-ctrl --release two-tier --tail 20   # "address already in use"
make demo-install DEMO_ARGS=--reset-values                # restore port 9000
```

kc-ctrl's Ingress listens on `:8080` on every address, so `backend:8080` is
answered by the Ingress, which routes the request to the frontend.

## Docker

State is shared between runtimes, so use another release name and port:

```bash
make demo-install   RUNTIME=docker DEMO_RELEASE=two-tier-docker DEMO_HTTP_PORT=18090
make demo-test DEMO_HTTP_PORT=18090
make demo-uninstall RUNTIME=docker DEMO_RELEASE=two-tier-docker
```

## Clean up

```bash
make demo-uninstall
```
