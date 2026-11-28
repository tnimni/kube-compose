"""REST API over the shop database.

GET    /healthz            the process is running
GET    /readyz             the database answers
GET    /api/status         backend Pod, database version and row count
GET    /api/products       list products
POST   /api/products       add {"name": str, "price": number}
DELETE /api/products/<id>  delete one product
"""

import json
import math
import re
import signal
import socket
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import psycopg
from psycopg.rows import dict_row

PORT = 8000
MAX_BODY = 4096
PRODUCT_PATH = re.compile(r"^/api/products/(\d{1,9})$")
COLUMNS = "id, name, price::float8 AS price"


def query(sql, params=()):
    """Run one statement in its own connection and return the rows.

    Connection settings come from the PG* environment variables.
    """
    with psycopg.connect(connect_timeout=3, row_factory=dict_row) as conn:
        return conn.execute(sql, params).fetchall()


def parse_product(raw):
    try:
        data = json.loads(raw)
        name, price = data["name"], data["price"]
    except (ValueError, KeyError, TypeError):
        raise ValueError('expected JSON like {"name": "Webcam", "price": 49.5}') from None
    if not isinstance(name, str) or not 0 < len(name.strip()) <= 100 or "\x00" in name:
        raise ValueError("name must be 1 to 100 characters")
    if isinstance(price, bool) or not isinstance(price, (int, float)):
        raise ValueError("price must be a number")
    if not (0 <= price <= 1_000_000) or math.isnan(price):
        raise ValueError("price must be between 0 and 1000000")
    return name.strip(), price


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/healthz":
            return self.reply(200, {"status": "ok"})
        if self.path == "/readyz":
            return self.run(lambda: (200, {"ready": bool(query("SELECT 1"))}))
        if self.path == "/api/status":
            return self.run(self.status)
        if self.path == "/api/products":
            return self.run(lambda: (200, {"products": query(f"SELECT {COLUMNS} FROM products ORDER BY id")}))
        return self.reply(404, {"error": "not found"})

    def do_POST(self):
        if self.path != "/api/products":
            return self.reply(404, {"error": "not found"})
        try:
            length = int(self.headers.get("Content-Length", "0"))
            if not 0 < length <= MAX_BODY:
                raise ValueError("request body is missing or too large")
            name, price = parse_product(self.rfile.read(length))
        except ValueError as err:
            return self.reply(400, {"error": str(err)})
        sql = f"INSERT INTO products (name, price) VALUES (%s, %s) RETURNING {COLUMNS}"
        return self.run(lambda: (201, query(sql, (name, price))[0]))

    def do_DELETE(self):
        match = PRODUCT_PATH.match(self.path)
        if not match:
            return self.reply(404, {"error": "not found"})

        def delete():
            rows = query("DELETE FROM products WHERE id = %s RETURNING id", (int(match.group(1)),))
            return (200, {"deleted": rows[0]["id"]}) if rows else (404, {"error": "no such product"})

        return self.run(delete)

    def status(self):
        row = query(
            "SELECT current_setting('server_version') AS version, count(*) AS products FROM products"
        )[0]
        return 200, {
            "backend": socket.gethostname(),
            "database": {"version": "PostgreSQL " + row["version"], "products": row["products"]},
        }

    def run(self, action):
        """Send the result of a database action, or a JSON error."""
        try:
            code, body = action()
        except psycopg.OperationalError as err:
            self.log_error("database unavailable: %s", err)
            code, body = 503, {"error": "database unavailable"}
        except psycopg.Error as err:
            self.log_error("database error: %s", err)
            code, body = 500, {"error": "database error"}
        return self.reply(code, body)

    def reply(self, code, body):
        payload = json.dumps(body).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(payload)))
        self.send_header("Cache-Control", "no-store")
        self.end_headers()
        self.wfile.write(payload)

    def log_request(self, code="-", size="-"):
        # Probes arrive every few seconds; keep them out of the log.
        if self.path not in ("/healthz", "/readyz"):
            super().log_request(code, size)


if __name__ == "__main__":
    # As PID 1, Python ignores SIGTERM unless a handler is installed.
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(0))
    print(f"listening on :{PORT}", flush=True)
    ThreadingHTTPServer(("", PORT), Handler).serve_forever()
