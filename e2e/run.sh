#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"

CONTAINER_NAME="notes-e2e-pg-$$-$(date +%s)"
POSTGRES_IMAGE="postgres:17-alpine"
POSTGRES_PASSWORD="$(head -c 16 /dev/urandom | od -An -tx1 | tr -d ' \n')"

cleanup() {
	docker rm -f "${CONTAINER_NAME}" >/dev/null 2>&1 || true
}
trap cleanup EXIT

START_TS="$(date +%s)"

echo "==> Starting throwaway ${POSTGRES_IMAGE} container (${CONTAINER_NAME})..."
docker run -d \
	--name "${CONTAINER_NAME}" \
	--label "notes-e2e=true" \
	-e "POSTGRES_PASSWORD=${POSTGRES_PASSWORD}" \
	-p "127.0.0.1::5432" \
	"${POSTGRES_IMAGE}" >/dev/null

PG_PORT="$(docker port "${CONTAINER_NAME}" 5432/tcp | head -n1 | awk -F: '{print $NF}')"
if [[ -z "${PG_PORT}" ]]; then
	echo "ERROR: failed to determine mapped host port for ${CONTAINER_NAME}" >&2
	exit 1
fi
echo "==> Bound throwaway Postgres to 127.0.0.1:${PG_PORT}"

echo "==> Waiting for Postgres to accept TCP connections..."
ready=0
for _ in $(seq 1 60); do
	if docker exec "${CONTAINER_NAME}" pg_isready -h 127.0.0.1 -p 5432 -U postgres >/dev/null 2>&1 &&
		docker exec -e "PGPASSWORD=${POSTGRES_PASSWORD}" "${CONTAINER_NAME}" psql -h 127.0.0.1 -p 5432 -U postgres -d postgres -tAc "SELECT 1" 2>/dev/null | grep -qx "1"; then
		ready=1
		break
	fi
	sleep 0.5
done
if [[ "${ready}" -ne 1 ]]; then
	echo "ERROR: Postgres did not become ready within 30s" >&2
	docker logs "${CONTAINER_NAME}" >&2 || true
	exit 1
fi

psql_exec() {
	local db="$1"
	shift
	docker exec -i -e "PGPASSWORD=${POSTGRES_PASSWORD}" "${CONTAINER_NAME}" \
		psql -h 127.0.0.1 -p 5432 -U postgres -d "${db}" -v ON_ERROR_STOP=1 "$@"
}

echo "==> Creating isolated databases (notes_pkg_test, notes_e2e, notes_migration)..."
psql_exec postgres -c "CREATE DATABASE notes_pkg_test;" >/dev/null
psql_exec postgres -c "CREATE DATABASE notes_e2e;" >/dev/null
psql_exec postgres -c "CREATE DATABASE notes_migration;" >/dev/null

psql_exec notes_pkg_test <"${REPO_ROOT}/schema.sql" >/dev/null
psql_exec notes_e2e <"${REPO_ROOT}/schema.sql" >/dev/null

ADMIN_URL="postgres://postgres:${POSTGRES_PASSWORD}@127.0.0.1:${PG_PORT}/postgres?sslmode=disable"
PKG_TEST_URL="postgres://postgres:${POSTGRES_PASSWORD}@127.0.0.1:${PG_PORT}/notes_pkg_test?sslmode=disable"
E2E_URL="postgres://postgres:${POSTGRES_PASSWORD}@127.0.0.1:${PG_PORT}/notes_e2e?sslmode=disable"
MIGRATION_URL="postgres://postgres:${POSTGRES_PASSWORD}@127.0.0.1:${PG_PORT}/notes_migration?sslmode=disable"

cd "${REPO_ROOT}"

echo "==> Running package unit + live Postgres integration tests with -race..."
NOTES_TEST_POSTGRES_URL="${PKG_TEST_URL}" \
	go test -mod=vendor -race -count=1 -v ./cmd/... ./internal/...

echo "==> Verifying zero leaked rows or schemas in notes_pkg_test..."
LEAK_REPORT="$(psql_exec notes_pkg_test -tAc "
	SELECT 'namespaces', count(*) FROM namespaces
	UNION ALL SELECT 'notes', count(*) FROM notes
	UNION ALL SELECT 'note_edges', count(*) FROM note_edges
	UNION ALL SELECT 'note_addendums', count(*) FROM note_addendums
	UNION ALL SELECT 'extra_schemas', count(*) FROM pg_namespace
		WHERE nspname NOT IN ('public', 'information_schema')
		  AND nspname NOT LIKE 'pg_%';
")"
echo "${LEAK_REPORT}"
if echo "${LEAK_REPORT}" | grep -vq '|0$'; then
	echo "ERROR: leaked rows or schemas detected in notes_pkg_test!" >&2
	exit 1
fi

echo "==> Running full E2E test suite against compiled notes binary with -race..."
NOTES_E2E_POSTGRES_URL="${E2E_URL}" \
NOTES_E2E_ADMIN_URL="${ADMIN_URL}" \
NOTES_E2E_MIGRATION_URL="${MIGRATION_URL}" \
	go test -mod=vendor -tags=e2e -race -count=1 -v ./e2e/...

END_TS="$(date +%s)"
echo "==> All package integration tests and E2E tests passed in $((END_TS - START_TS))s"
