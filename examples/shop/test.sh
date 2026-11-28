#!/usr/bin/env bash
# End-to-end check through the exposed frontend:
# curl -> Ingress -> frontend (nginx) -> backend (API) -> PostgreSQL.
set -euo pipefail

base=${1:-http://localhost:18082}

fail() {
	echo "FAIL: $*" >&2
	exit 1
}

# request METHOD PATH [JSON] sets $code and $body.
request() {
	local out
	out=$(curl -sS --max-time 10 -X "$1" -H 'Content-Type: application/json' \
		${3:+--data "$3"} -w '\n%{http_code}' "$base$2") || fail "$1 $2: no response from $base"
	code=${out##*$'\n'}
	body=${out%$'\n'*}
}

expect() { [[ $code == "$1" ]] || fail "$2: HTTP $code, want $1: $body"; }

request GET /
expect 200 "web page"
[[ $body == *'id="rows"'* ]] || fail "web page: unexpected content"
echo "ok  frontend serves the page"

request GET /api/status
expect 200 "status"
[[ $body == *'PostgreSQL'* ]] || fail "status: no database version: $body"
echo "ok  frontend -> backend -> database: $body"

request GET /api/products
expect 200 "list"
[[ $body == *'Mechanical keyboard'* ]] || echo "note: the seeded keyboard is gone (deleted earlier?)"
echo "ok  products read from the database: $body"

name="smoke-test-$$-$RANDOM"
request POST /api/products "{\"name\": \"$name\", \"price\": 12.5}"
expect 201 "create"
id=$(sed -E 's/.*"id": ([0-9]+).*/\1/' <<<"$body")
echo "ok  created product $id"

request GET /api/products
expect 200 "list after create"
[[ $body == *"$name"* ]] || fail "created product is not in the list"
echo "ok  the new row is returned"

request DELETE "/api/products/$id"
expect 200 "delete"
request GET /api/products
[[ $body != *"$name"* ]] || fail "deleted product is still listed"
echo "ok  deleted it again"

request POST /api/products '{"name": "", "price": -1}'
expect 400 "invalid input"
echo "ok  invalid input is rejected"

echo "PASS"
