#!/bin/bash
# Runs the MedLog integration test against throwaway Postgres 17 and
# Elasticsearch 8.7.1 containers. SCHEMA is a schema-only dump of inference_db
# (pg_dump --schema-only), to which migration 000019 is applied.
#   SCHEMA=/path/schema.sql api-pacs/internal/medlog/integration.sh
set -euo pipefail
ROOT=$(cd "$(dirname "$0")/../../.." && pwd)
SCHEMA=${SCHEMA:?schema-only dump of inference_db}
NET=medlog-it-$$
ADMIN=itadmin$RANDOM$RANDOM
API=itapi$RANDOM$RANDOM
cleanup() { docker rm -f medlog-it-pg-$$ medlog-it-es-$$ >/dev/null 2>&1 || true; docker network rm $NET >/dev/null 2>&1 || true; }
trap cleanup EXIT
docker network create $NET >/dev/null
docker run -d --name medlog-it-pg-$$ --network $NET -e POSTGRES_PASSWORD=it -e POSTGRES_DB=inference_db postgres:17.2 >/dev/null
docker run -d --name medlog-it-es-$$ --network $NET --network-alias elasticsearch -e discovery.type=single-node \
  -e xpack.security.enabled=true -e xpack.security.http.ssl.enabled=false -e ELASTIC_PASSWORD=$ADMIN \
  -e ES_JAVA_OPTS="-Xms512m -Xmx512m" docker.elastic.co/elasticsearch/elasticsearch:8.7.1 >/dev/null
until docker exec medlog-it-pg-$$ pg_isready -U postgres >/dev/null 2>&1; do sleep 1; done
sleep 2
docker exec -i medlog-it-pg-$$ psql -q -v ON_ERROR_STOP=1 -U postgres -d inference_db < "$SCHEMA" >/dev/null
docker exec -i medlog-it-pg-$$ psql -q -v ON_ERROR_STOP=1 -U postgres -d inference_db < "$ROOT/api-pacs/infrastructures/database/postgresql/migrations/000019_add_medlog_outbox.up.sql"
docker exec -i medlog-it-pg-$$ psql -q -v ON_ERROR_STOP=1 -U postgres -d inference_db < "$ROOT/api-pacs/infrastructures/database/postgresql/migrations/000020_medlog_central_intake.up.sql"
docker exec -i medlog-it-pg-$$ psql -q -v ON_ERROR_STOP=1 -U postgres -d inference_db < "$ROOT/api-pacs/infrastructures/database/postgresql/migrations/000021_medlog_annotations.up.sql"
docker exec -i medlog-it-pg-$$ psql -q -v ON_ERROR_STOP=1 -U postgres -d inference_db < "$ROOT/api-pacs/infrastructures/database/postgresql/migrations/000022_model_deployment_ingestion_pauses.up.sql"
docker exec -i medlog-it-pg-$$ psql -q -v ON_ERROR_STOP=1 -U postgres -d inference_db < "$ROOT/api-pacs/infrastructures/database/postgresql/migrations/000023_model_deployment_predecessors.up.sql"
docker exec -i medlog-it-pg-$$ psql -q -v ON_ERROR_STOP=1 -U postgres -d inference_db < "$ROOT/api-pacs/infrastructures/database/postgresql/migrations/000024_deployment_audit_outbox.up.sql"
docker exec -i medlog-it-pg-$$ psql -q -v ON_ERROR_STOP=1 -U postgres -d inference_db < "$ROOT/api-pacs/infrastructures/database/postgresql/migrations/000025_medlog_deployment_events.up.sql"
docker exec -i medlog-it-pg-$$ psql -q -v ON_ERROR_STOP=1 -U postgres -d inference_db < "$ROOT/api-pacs/infrastructures/database/postgresql/migrations/000026_medlog_deployment_writer.up.sql"
docker exec -i medlog-it-pg-$$ psql -q -v ON_ERROR_STOP=1 -U postgres -d inference_db < "$ROOT/api-pacs/infrastructures/database/postgresql/migrations/000027_medlog_deployment_recovery.up.sql"
docker exec -i medlog-it-pg-$$ psql -q -v ON_ERROR_STOP=1 -U postgres -d inference_db < "$ROOT/api-pacs/infrastructures/database/postgresql/migrations/000028_medlog_deployment_fencing.up.sql"
docker run --rm --network $NET -v "$ROOT/elasticsearch/setup-security.sh:/s.sh:ro" -e ELASTIC_PASSWORD=$ADMIN \
  -e KIBANA_SYSTEM_PASSWORD=kib$RANDOM -e ELASTICSEARCH_API_PACS_USERNAME=api_pacs -e ELASTICSEARCH_API_PACS_PASSWORD=$API \
  --entrypoint sh docker.elastic.co/elasticsearch/elasticsearch:8.7.1 /s.sh | tail -1
S=${GOCACHE_DIR:-$HOME/.cache/medlog-it}
docker run --rm --network $NET -v "$ROOT:/src" -w /src/api-pacs -v "$S/gomod:/go/pkg/mod" -v "$S/gocache:/root/.cache/go-build" \
  -e GOFLAGS=-mod=mod -e MEDLOG_IT_PG_DSN="postgres://postgres:it@medlog-it-pg-$$:5432/inference_db?sslmode=disable" \
  -e MEDLOG_IT_ES_URL=http://elasticsearch:9200 -e MEDLOG_IT_ES_USER=api_pacs -e MEDLOG_IT_ES_PASSWORD=$API \
  -e MEDLOG_IT_ES_ADMIN_PASSWORD=$ADMIN golang:1.26 go test -tags integration -count=1 -v -run "TestMedLog" ./internal/medlog/
