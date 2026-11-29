#!/bin/sh
# Runs the PostgreSQL-backed store tests against a throwaway PostgreSQL that
# this script starts and always removes with its volume, on success, failure
# or a signal. A container started by hand for these tests and removed
# without -v leaves its data behind as an anonymous volume, which can grow
# past 1 GB once the migration replay has written its log.
# usage: test-store-local.sh [go test arguments], default -race -count=1 ./internal/store
set -eu

root=$(CDPATH= cd -- "$(dirname "$0")/.." && pwd)
name=${INFERCRANE_STORE_TEST_CONTAINER:-"infercrane-store-$(date -u +%Y%m%d%H%M%S)-$$"}
image=postgres:17-alpine
# Only the container this script started is removed, by the id `docker run`
# printed; a container that already has the name is never reused or removed.
container=
cleanup() {
  trap '' HUP INT TERM
  [ -n "$container" ] || return 0
  "$root/scripts/record-docker-volumes.sh" "$name" "$container"
  docker rm -f --volumes "$container" >/dev/null 2>&1 || true
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

if [ -n "$(docker ps -aq --filter "name=^${name}\$")" ]; then
  echo "a container named $name already exists; this script starts its own PostgreSQL and removes only that one. Unset INFERCRANE_STORE_TEST_CONTAINER, or name one that does not exist." >&2
  exit 1
fi
container=$(docker run -d --name "$name" -p 127.0.0.1::5432 \
  -e POSTGRES_DB=infercrane_test -e POSTGRES_USER=infercrane -e POSTGRES_PASSWORD=infercrane \
  "$image")
attempt=0
until docker exec "$container" pg_isready -h 127.0.0.1 -U infercrane -d infercrane_test >/dev/null 2>&1; do
  attempt=$((attempt + 1))
  [ "$attempt" -lt 60 ] || { docker logs "$container" >&2; exit 1; }
  sleep 1
done
port=$(docker port "$container" 5432/tcp | sed -n 's/^127\.0\.0\.1://p' | head -n 1)
[ -n "$port" ] || { echo "could not read the published PostgreSQL port" >&2; exit 1; }
export INFERCRANE_TEST_DATABASE_URL="postgres://infercrane:infercrane@127.0.0.1:$port/infercrane_test?sslmode=disable"
cd "$root"
if [ "$#" -eq 0 ]; then
  set -- -race -count=1 ./internal/store
fi
go test "$@"
