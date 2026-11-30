# Demo: kube-compose and Docker Compose

[demo.mp4](demo.mp4) and [demo.gif](demo.gif) show the same small web app run by
both tools on one Docker engine: [chart](chart) for `kube-compose`,
[compose.yaml](compose.yaml) for Docker Compose.

Recorded on 29 November 2026 on macOS (arm64) with Docker Desktop (Engine
29.5.2) and Docker Compose v5.1.4, using a development build of `kube-compose`
(`137ae84`; its code is released as v0.0.3-beta). In v0.0.2-beta, `history`
shows a later time for superseded revisions. The video draws the recorded output; long
waits are sped up and marked, and some lines are replaced with `…`.

## Run it yourself

From this directory, with Docker running:

```bash
# Install v1.
kube-compose install web ./chart --runtime docker --ingress-http-port 18090 --wait
docker compose up -d --wait

# Upgrade to v2.
kube-compose diff upgrade web ./chart --runtime docker --set appVersion=v2
kube-compose upgrade web ./chart --runtime docker --set appVersion=v2
APP_VERSION=v2 docker compose up -d --wait

# Ship a v3 that never becomes ready. Both commands fail.
kube-compose upgrade web ./chart --runtime docker --set appVersion=v3,broken=true \
  --rollback-on-failure --timeout 30s
APP_VERSION=v3 READY_PATH=never-ready docker compose up -d --wait --wait-timeout 30
curl http://localhost:18090/    # kube-compose: v2
curl http://localhost:18091/    # Docker Compose: v3

# History and rollback.
kube-compose history web
kube-compose rollback web 1 --runtime docker

# Clean up.
kube-compose uninstall web --runtime docker
docker compose down
```

## How upgrades were measured

Each tool upgraded the app five times, alternating between v1 and v2, while a
script sent 50 requests per second, each on a new connection, with a 2 second
timeout. Any error or non-200 answer counted as a failure.

| | Failed requests | Time per upgrade |
| :--- | ---: | ---: |
| `kube-compose`, two replicas | 0 of 5,544 | about 17 s |
| Docker Compose, one container | 36 of 1,714 | about 1.8 s |

The comparison uses a plain Compose file. A fixed host port allows only one
container, so Compose recreates it. A reverse proxy and extra rollout steps can
avoid that gap. Most of the `kube-compose` time is the 5 second grace period of
each old Pod.
