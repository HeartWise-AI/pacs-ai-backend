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

# Inherited DSNs must already possess the disposable marker. Never auto-create
# the marker on an inherited DSN even when public is empty.
require_inherited_already_marked() {
  local dsn=$1
  local marker
  marker=$(psql -v ON_ERROR_STOP=1 -At "$dsn" -c "SELECT marker FROM cutover_pg_disposable_marker WHERE marker='MEDLOG_CUTOVER_PG_DISPOSABLE' LIMIT 1" 2>/dev/null || true)
  if [[ "$marker" != "MEDLOG_CUTOVER_PG_DISPOSABLE" ]]; then
    echo "cutover_pg.sh: inherited MEDLOG_IT_PG_DSN must already have cutover_pg_disposable_marker; refusing bootstrap" >&2
    exit 1
  fi
}

# Harness/CI-provisioned empty DB: allow bootstrap only when every non-system
# schema is empty OR the disposable marker already exists.
require_safe_to_provision() {
  local dsn=$1
  local user_tables marker_present
  marker_present=$(psql -v ON_ERROR_STOP=1 -At "$dsn" -c "
    SELECT COUNT(*) FROM information_schema.tables
     WHERE table_schema = 'public' AND table_name = 'cutover_pg_disposable_marker'")
  if [[ "$marker_present" == "1" ]]; then
    local marker
    marker=$(psql -v ON_ERROR_STOP=1 -At "$dsn" -c "SELECT marker FROM cutover_pg_disposable_marker WHERE marker='MEDLOG_CUTOVER_PG_DISPOSABLE' LIMIT 1")
    if [[ "$marker" == "MEDLOG_CUTOVER_PG_DISPOSABLE" ]]; then
      return 0
    fi
    echo "cutover_pg.sh: marker table present without disposable sentinel; refusing" >&2
    exit 1
  fi
  user_tables=$(psql -v ON_ERROR_STOP=1 -At "$dsn" -c "
    SELECT COUNT(*) FROM pg_tables
     WHERE schemaname NOT IN ('pg_catalog', 'information_schema')")
  if [[ "$user_tables" == "0" ]]; then
    return 0
  fi
  echo "cutover_pg.sh: non-system schemas are not empty and not marked disposable; refusing bootstrap" >&2
  exit 1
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
  export MEDLOG_IT_PROVISION_MARKER=1
  require_safe_to_provision "$DSN"
  psql_apply "$(dirname "$0")/cutover_pg_bootstrap.sql"
else
  if [[ "${MEDLOG_IT_ALLOW_DESTRUCTIVE:-}" != "1" ]]; then
    echo "cutover_pg.sh: inherited MEDLOG_IT_PG_DSN requires MEDLOG_IT_ALLOW_DESTRUCTIVE=1" >&2
    exit 1
  fi
  require_loopback_dsn "$DSN"
  # Inherited DSNs never get MEDLOG_IT_PROVISION_MARKER from this script.
  unset MEDLOG_IT_PROVISION_MARKER || true
  require_inherited_already_marked "$DSN"
fi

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
