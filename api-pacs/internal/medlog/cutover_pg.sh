#!/usr/bin/env bash
# Disposable Postgres harness for A7.4 cutover integration tests.
# Applies real migrations 000019–000028 + 000030 (skips 000029 lineage which
# needs full inference schema). Never touches a deployed database.
set -euo pipefail
ROOT=$(cd "$(dirname "$0")/../../.." && pwd)
MIG="$ROOT/api-pacs/infrastructures/database/postgresql/migrations"
DSN="${MEDLOG_IT_PG_DSN:-}"
STARTED_LOCAL=0
CONTAINER="cutover-pg-$$"

cleanup() {
  if [[ "$STARTED_LOCAL" == "1" ]]; then
    docker rm -f "$CONTAINER" >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT

require_loopback_dsn() {
  local dsn=$1
  case "$dsn" in
    *@127.0.0.1[:/]*|*@localhost[:/]*|*@\[::1\][:/]*|*://127.0.0.1[:/]*|*://localhost[:/]*|*://\[::1\][:/]*|*host=127.0.0.1*|*host=localhost*|*host=::1*)
      return 0
      ;;
  esac
  echo "cutover_pg.sh: refusing non-loopback MEDLOG_IT_PG_DSN" >&2
  exit 1
}

psql_apply() {
  local file=$1
  echo "apply $(basename "$file")"
  if [[ "$STARTED_LOCAL" == "1" ]] && ! command -v psql >/dev/null 2>&1; then
    docker exec -i "$CONTAINER" psql -v ON_ERROR_STOP=1 -U postgres -d inference_db < "$file" >/dev/null
  else
    psql -v ON_ERROR_STOP=1 "$DSN" -f "$file" >/dev/null
  fi
}

if [[ -z "$DSN" ]]; then
  docker rm -f "$CONTAINER" >/dev/null 2>&1 || true
  docker run -d --name "$CONTAINER" \
    -e POSTGRES_PASSWORD=it -e POSTGRES_DB=inference_db \
    -p 55432:5432 postgres:17.2 >/dev/null
  STARTED_LOCAL=1
  for _ in $(seq 1 60); do
    if docker exec "$CONTAINER" pg_isready -U postgres >/dev/null 2>&1; then
      break
    fi
    sleep 0.5
  done
  DSN="postgres://postgres:it@127.0.0.1:55432/inference_db?sslmode=disable"
  export MEDLOG_IT_ALLOW_DESTRUCTIVE=1
else
  if [[ "${MEDLOG_IT_ALLOW_DESTRUCTIVE:-}" != "1" ]]; then
    echo "cutover_pg.sh: inherited MEDLOG_IT_PG_DSN requires MEDLOG_IT_ALLOW_DESTRUCTIVE=1" >&2
    exit 1
  fi
  require_loopback_dsn "$DSN"
fi

psql_apply "$(dirname "$0")/cutover_pg_bootstrap.sql"
marker=$(psql -v ON_ERROR_STOP=1 -At "$DSN" -c "SELECT marker FROM cutover_pg_disposable_marker WHERE marker='MEDLOG_CUTOVER_PG_DISPOSABLE' LIMIT 1")
if [[ "$marker" != "MEDLOG_CUTOVER_PG_DISPOSABLE" ]]; then
  echo "cutover_pg.sh: disposable marker missing; refusing to continue" >&2
  exit 1
fi

for n in 019 020 021 022 024 025 026 027 028 030; do
  file=$(ls "$MIG"/000${n}_*.up.sql | head -1)
  psql_apply "$file"
done

export MEDLOG_IT_PG_DSN="$DSN"
export MEDLOG_IT_ALLOW_DESTRUCTIVE=1
export GOFLAGS="${GOFLAGS:--mod=readonly}"
cd "$ROOT/api-pacs"
go test -tags=cutover_pg -count=1 -race -p 1 \
  ./internal/medlog/ ./internal/deploymentaudit/ \
  -run 'TestCutoverPG|TestPreflightPG'
