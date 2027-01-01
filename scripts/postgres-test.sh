#!/usr/bin/env bash
# Spin up a throwaway Postgres 16, run Go tests against it, tear down.
# Mirrors the env-gated pattern: the suite reads SHINYHUB_TEST_POSTGRES_DSN.
set -euo pipefail

# Override both name and port when multiple suites share one Docker host.
NAME="${SHINYHUB_TEST_PG_NAME:-shinyhub-pg-test}"
PORT="${SHINYHUB_TEST_PG_PORT:-55432}"
PASS="shinyhub"
IMAGE="postgres:16"

# PostgreSQL declares PGDATA as a volume. Remove that anonymous, disposable
# volume with the container so repeated validation runs do not leak disk space.
cleanup() { docker rm -f -v "$NAME" >/dev/null 2>&1 || true; }
trap cleanup EXIT

cleanup
docker run -d --name "$NAME" \
  -e POSTGRES_PASSWORD="$PASS" \
  -e POSTGRES_DB=postgres \
  -p "127.0.0.1:${PORT}:5432" \
  "$IMAGE" postgres -c max_connections=500 >/dev/null

echo "waiting for postgres to be ready..."
for i in $(seq 1 60); do
  if docker exec "$NAME" pg_isready -U postgres >/dev/null 2>&1; then
    break
  fi
  sleep 1
  if [ "$i" -eq 60 ]; then echo "postgres did not become ready" >&2; exit 1; fi
done

export SHINYHUB_TEST_POSTGRES_DSN="postgres://postgres:${PASS}@127.0.0.1:${PORT}/postgres?sslmode=disable"
echo "running suite against ${SHINYHUB_TEST_POSTGRES_DSN}"
read -r -a packages <<< "${CI_GO_PACKAGES:-./...}"
env -u SHINYHUB_TEST_PG_NAME -u SHINYHUB_TEST_PG_PORT bash scripts/go-test-shard.sh "${1-all}" "${packages[@]}" -count=1 -timeout 30m
