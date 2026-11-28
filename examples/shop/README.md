# shop

A web page, a REST API and a seeded PostgreSQL database.

```text
browser -> :18082 -> kc-ctrl (Ingress) -> frontend (nginx) -> backend:9000 (API) -> db:5432 (PostgreSQL)
```

| Workload | Kind | Replicas | Source |
| :--- | :--- | :--- | :--- |
| `frontend` | Deployment | 2 | nginx; page and proxy config in `templates/frontend.yaml` |
| `backend` | Deployment | 2 | Python, built from `backend/` |
| `db` | StatefulSet | 1 | `postgres:17-alpine`; schema and data in `templates/db.yaml` |

Only the frontend is reachable from the host.

## Run

From the repository root, with Podman Machine running (needs `helm` for
packaging):

```bash
make shop-install   # build the backend image, package the chart, install
make shop-test    # read, write and delete a row through the frontend
open http://localhost:18082/
```

Use another port with `SHOP_HTTP_PORT=<port>` on both commands. `make
shop-install` passes the image tag with `--set-string`, so repeat your own
values in `SHOP_ARGS`. For Docker, add
`RUNTIME=docker` (not tested with this chart). Add `LOCAL_CTRL=1` to build
`kc-ctrl` from this checkout instead of pulling it.

## API

```bash
curl http://localhost:18082/api/status
curl http://localhost:18082/api/products
curl -X POST -H 'Content-Type: application/json' \
  --data '{"name":"Webcam","price":49.5}' http://localhost:18082/api/products
curl -X DELETE http://localhost:18082/api/products/<id>
```

## Look inside

```bash
./bin/kube-compose status shop
./bin/kube-compose exec statefulset/db --release shop -- \
  psql -U shop -d shop -c 'SELECT * FROM products'
./bin/kube-compose logs deployment/backend --release shop -c api
```

## Data

PostgreSQL loads the schema and seed rows (ConfigMap `db-init`) only when its
volume is empty. Rows survive upgrades and `make shop-uninstall`.

To start over, for example after editing the seed data:

```bash
make shop-uninstall SHOP_ARGS=--volumes    # deletes the database
make shop-install
```

Changing `db.password` does not change the password of an existing database;
delete the volume or run `ALTER USER`.

## Change the backend

Edit `backend/app.py`, then `make shop-install`. The image tag is derived from the
sources, so the Pods are replaced.

## Remove

```bash
make shop-uninstall
```

## Notes

- The password in `values.yaml` is a development default.
- `kube-compose install shop examples/shop` without `make` expects the image tag
  `0.1.0`:
  build it with `podman build -t localhost/kube-compose-examples/shop-backend:0.1.0 examples/shop/backend`.
- To run on a real cluster, push the backend image to a registry and set
  `backend.image.repository`.
