#!/bin/sh
# Sets the kibana_system password and creates the least-privilege api-pacs
# user. Secrets are passed through a private curl config file and stdin, never
# on the command line.
set -eu

ES_URL=http://elasticsearch:9200
API_PACS_ROLE=api_pacs_audit

for name in ELASTIC_PASSWORD KIBANA_SYSTEM_PASSWORD ELASTICSEARCH_API_PACS_USERNAME ELASTICSEARCH_API_PACS_PASSWORD; do
  eval "value=\${$name:-}"
  if [ -z "$value" ]; then
    echo "$name must be set" >&2
    exit 1
  fi
  case "$value" in
    *\"* | *\\*)
      echo "$name must not contain double quotes or backslashes" >&2
      exit 1
      ;;
  esac
done

umask 077
auth_config=$(mktemp)
trap 'rm -f "$auth_config"' EXIT
printf 'user = "elastic:%s"\n' "$ELASTIC_PASSWORD" >"$auth_config"

es() {
  curl -sS -o /dev/null -w '%{http_code}' -K "$auth_config" \
    -H 'Content-Type: application/json' -X "$1" "$ES_URL$2" --data-binary @-
}

# Wait for Elasticsearch, but stop with a clear error when it rejects the
# elastic password (for example an existing data volume whose elastic password
# was changed) instead of retrying forever.
tries=0
while :; do
  status=$(printf '' | es GET /_security/_authenticate || true)
  case "$status" in
    200) break ;;
    401)
      echo "elasticsearch rejected the elastic user: ELASTIC_PASSWORD does not match the cluster" >&2
      exit 1
      ;;
  esac
  tries=$((tries + 1))
  if [ "$tries" -ge 150 ]; then
    echo "elasticsearch did not become ready (last HTTP status: $status)" >&2
    exit 1
  fi
  echo "waiting for elasticsearch (HTTP $status)"
  sleep 2
done

expect_ok() {
  status=$1
  shift
  if [ "$status" != 200 ]; then
    echo "$* failed with HTTP $status" >&2
    exit 1
  fi
}

expect_ok "$(printf '{"password":"%s"}' "$KIBANA_SYSTEM_PASSWORD" |
  es POST /_security/user/kibana_system/_password)" "set kibana_system password"

expect_ok "$(es PUT "/_security/role/$API_PACS_ROLE" <<'JSON'
{
  "cluster": ["monitor"],
  "indices": [
    {
      "names": [
        "admin_invites",
        "admin_members",
        "find_modality_studies",
        "logins",
        "predict_inference_models",
        "retrieved_studies",
        "signed_consents",
        "stored_custom_series",
        "study_uploads",
        "medlog-events-*"
      ],
      "privileges": ["auto_configure", "create_doc", "read", "view_index_metadata", "monitor"]
    }
  ],
  "applications": [
    {
      "application": "kibana-.kibana",
      "privileges": ["feature_indexPatterns.all", "feature_advancedSettings.all"],
      "resources": ["space:default"]
    }
  ]
}
JSON
)" "create role $API_PACS_ROLE"

# AI usage log (MedLog, api-pacs internal/medlog): one data stream per tenant,
# with a computed field run_trigger_code giving every event one trigger code
# (version 1 events keep theirs in x.x-run_trigger; study-service runs from
# before origins were recorded are "by-study": chat or remote token).
# MEDLOG_TRIGGER_OVERRIDES (optional) names a file of "run_id|code" lines: the
# established origin of older runs (also logged as annotation events), which
# run_trigger_code then gives every event of those runs.
MEDLOG_TRIGGER_OVERRIDES=${MEDLOG_TRIGGER_OVERRIDES:-}
medlog_overrides_json='{}'
if [ -n "$MEDLOG_TRIGGER_OVERRIDES" ]; then
  medlog_overrides_json=$(awk -F'|' '
    /^[[:space:]]*(#|$)/ { next }
    NF != 2 || $1 !~ /^[A-Za-z0-9:._-]+$/ || $2 !~ /^[a-z0-9][a-z0-9-]*$/ { bad = 1; exit }
    { printf "%s\"%s\": \"%s\"", (n++ ? ", " : "{"), $1, $2 }
    END { if (bad) exit 1; printf "%s", (n ? "}" : "{}") }' "$MEDLOG_TRIGGER_OVERRIDES") || {
    echo "MEDLOG_TRIGGER_OVERRIDES: each line must be run_id|code" >&2
    exit 1
  }
fi
with_overrides() {
  awk -v o="$medlog_overrides_json" '{ gsub(/__MEDLOG_TRIGGER_OVERRIDES__/, o); print }'
}
# medlog-events-<tenant>. The mapping is strict, so a document with an unknown
# field is rejected; local additions go under "x" as x-<name> keys. Events are
# kept MEDLOG_RETENTION_DAYS after rollover (default 183, the EU AI Act's six
# months minimum); the final retention period is a decision of the deployment.
MEDLOG_RETENTION_DAYS=${MEDLOG_RETENTION_DAYS:-183}
case "$MEDLOG_RETENTION_DAYS" in
  '' | *[!0-9]*) echo "MEDLOG_RETENTION_DAYS must be a number of days" >&2; exit 1 ;;
esac
if [ "$MEDLOG_RETENTION_DAYS" -lt 183 ]; then
  echo "MEDLOG_RETENTION_DAYS must be at least 183 (six months)" >&2
  exit 1
fi

expect_ok "$(printf '{"policy":{"phases":{"hot":{"actions":{"rollover":{"max_age":"30d","max_primary_shard_size":"10gb"}}},"delete":{"min_age":"%sd","actions":{"delete":{}}}}}}' "$MEDLOG_RETENTION_DAYS" |
  es PUT /_ilm/policy/medlog-events)" "create ILM policy medlog-events"

expect_ok "$(with_overrides <<'JSON' | es PUT /_index_template/medlog-events
{
  "index_patterns": ["medlog-events-*"],
  "data_stream": {},
  "priority": 200,
  "template": {
    "settings": {
      "index.lifecycle.name": "medlog-events",
      "number_of_replicas": 0
    },
    "mappings": {
      "dynamic": "strict",
      "runtime": {"run_trigger_code": {"type": "keyword", "script": {"params": {"overrides": __MEDLOG_TRIGGER_OVERRIDES__}, "source": "if (doc.containsKey('event_type') && doc['event_type'].size() > 0 && doc['event_type'].value == 'deployment') { emit('deployment'); return; } if (doc.containsKey('run_id') && doc['run_id'].size() > 0 && params.overrides.containsKey(doc['run_id'].value)) { emit(params.overrides.get(doc['run_id'].value)); return; } if (doc.containsKey('trigger.code') && doc['trigger.code'].size() > 0) { emit(doc['trigger.code'].value); return; } if (doc['event_type'].value == 'user-feedback') { emit('feedback'); return; } if (doc.containsKey('x.x-run_trigger') && doc['x.x-run_trigger'].size() > 0) { String t = doc['x.x-run_trigger'].value; if (t == 'AUTO') { emit('auto-screening'); } else if (t == 'MANUAL_REPROCESS') { emit('reprocess'); } else if (t == 'VIEWER_REQUEST') { emit('viewer-request'); } else if (t == 'LEGACY_IMPORT') { emit('legacy-import'); } else { emit(t.toLowerCase()); } return; } if (doc.containsKey('x.x-source') && doc['x.x-source'].size() > 0 && doc['x.x-source'].value == 'direct-predict') { emit('direct-predict'); return; } if (doc.containsKey('producer') && doc['producer'].size() > 0 && doc['producer'].value == 'study-service') { emit('by-study'); return; } emit('unknown');"}}},
      "properties": {
        "@timestamp": {"type": "date"},
        "schema_version": {"type": "keyword"},
        "event_id": {"type": "keyword"},
        "event_type": {"type": "keyword"},
        "run_id": {"type": "keyword"},
        "parent_event_id": {"type": "keyword"},
        "event_time": {"type": "date"},
        "received_time": {"type": "date"},
        "tenant_id": {"type": "keyword"},
        "producer": {"type": "keyword"},
        "trigger": {"dynamic": "strict", "properties": {"system": {"type": "keyword"}, "code": {"type": "keyword"}}},
        "feedback": {"dynamic": "strict", "properties": {
          "rating": {"dynamic": "strict", "properties": {"system": {"type": "keyword"}, "code": {"type": "keyword"}}},
          "reasons": {"dynamic": "strict", "properties": {"system": {"type": "keyword"}, "code": {"type": "keyword"}}},
          "action": {"type": "keyword"}, "scope": {"type": "keyword"}, "rater_role": {"type": "keyword"}, "has_comment": {"type": "boolean"}
        }},
        "actor": {"dynamic": "strict", "properties": {
          "type": {"dynamic": "strict", "properties": {"system": {"type": "keyword"}, "code": {"type": "keyword"}}},
          "id": {"type": "keyword"}
        }},
        "model": {"dynamic": "strict", "properties": {"name": {"type": "keyword"}, "version": {"type": "keyword"}, "kind": {"type": "keyword"}}},
        "target": {"dynamic": "strict", "properties": {
          "type": {"type": "keyword"}, "id": {"type": "keyword"}, "study_id": {"type": "keyword"}
        }},
        "modality": {"type": "keyword"},
        "status": {"dynamic": "strict", "properties": {"system": {"type": "keyword"}, "code": {"type": "keyword"}}},
        "reason": {"dynamic": "strict", "properties": {"system": {"type": "keyword"}, "code": {"type": "keyword"}}},
        "output_ref": {"dynamic": "strict", "properties": {"system": {"type": "keyword"}, "id": {"type": "keyword"}}},
        "deployment": {"dynamic": "strict", "properties": {
          "site_id": {"type": "keyword"},
          "operation_id": {"type": "keyword"},
          "operation_seq": {"type": "long"},
          "activation_id": {"type": "keyword"},
          "activation_seq": {"type": "long"},
          "correlation_id": {"type": "keyword"},
          "registration_id": {"type": "keyword"},
          "action": {"type": "keyword"},
          "stage": {"type": "keyword"},
          "outcome": {"type": "keyword"},
          "fact_kind": {"type": "keyword"},
          "reason_code": {"type": "keyword"},
          "model_name": {"type": "keyword"},
          "model_version": {"type": "keyword"},
          "generation": {"type": "long"},
          "cleanup_warning": {"type": "boolean"},
          "source": {"dynamic": "strict", "properties": {
            "catalog_version_id": {"type": "keyword"}, "image_reference": {"type": "keyword"},
            "image_digest": {"type": "keyword"}, "local_image_id": {"type": "keyword"},
            "container_id": {"type": "keyword"}, "model_version": {"type": "keyword"},
            "generation": {"type": "long"}
          }},
          "target": {"dynamic": "strict", "properties": {
            "catalog_version_id": {"type": "keyword"}, "image_reference": {"type": "keyword"},
            "image_digest": {"type": "keyword"}, "local_image_id": {"type": "keyword"},
            "container_id": {"type": "keyword"}, "model_version": {"type": "keyword"},
            "generation": {"type": "long"}
          }},
          "attribution": {"dynamic": "strict", "properties": {
            "requesting_human": {"type": "keyword"}, "agent_id": {"type": "keyword"},
            "effective_actor": {"type": "keyword"}, "approver_id": {"type": "keyword"},
            "delegated_human": {"type": "keyword"}, "origin": {"type": "keyword"},
            "origin_authenticated": {"type": "boolean"}
          }},
          "legacy": {"dynamic": "strict", "properties": {
            "original_time": {"type": "keyword"}, "original_operation": {"type": "keyword"},
            "original_sequence": {"type": "long"}, "legacy_event_id": {"type": "keyword"},
            "legacy_hash": {"type": "keyword"}, "legacy_schema": {"type": "keyword"},
            "legacy_chain_seq": {"type": "long"}, "legacy_prev_hash": {"type": "keyword"}
          }}
        }},
        "x": {"type": "flattened"},
        "chain": {"dynamic": "strict", "properties": {
          "seq": {"type": "long"}, "prev_hash": {"type": "keyword"}, "hash": {"type": "keyword"}
        }}
      }
    }
  }
}
JSON
)" "create index template medlog-events"

# Existing data streams keep their backing index mapping until rollover: add
# new fields (additive only) to them too. 404 = no stream yet.
status=$(with_overrides <<'JSON' | es PUT "/medlog-events-*/_mapping?allow_no_indices=true"
{"runtime": {"run_trigger_code": {"type": "keyword", "script": {"params": {"overrides": __MEDLOG_TRIGGER_OVERRIDES__}, "source": "if (doc.containsKey('event_type') && doc['event_type'].size() > 0 && doc['event_type'].value == 'deployment') { emit('deployment'); return; } if (doc.containsKey('run_id') && doc['run_id'].size() > 0 && params.overrides.containsKey(doc['run_id'].value)) { emit(params.overrides.get(doc['run_id'].value)); return; } if (doc.containsKey('trigger.code') && doc['trigger.code'].size() > 0) { emit(doc['trigger.code'].value); return; } if (doc['event_type'].value == 'user-feedback') { emit('feedback'); return; } if (doc.containsKey('x.x-run_trigger') && doc['x.x-run_trigger'].size() > 0) { String t = doc['x.x-run_trigger'].value; if (t == 'AUTO') { emit('auto-screening'); } else if (t == 'MANUAL_REPROCESS') { emit('reprocess'); } else if (t == 'VIEWER_REQUEST') { emit('viewer-request'); } else if (t == 'LEGACY_IMPORT') { emit('legacy-import'); } else { emit(t.toLowerCase()); } return; } if (doc.containsKey('x.x-source') && doc['x.x-source'].size() > 0 && doc['x.x-source'].value == 'direct-predict') { emit('direct-predict'); return; } if (doc.containsKey('producer') && doc['producer'].size() > 0 && doc['producer'].value == 'study-service') { emit('by-study'); return; } emit('unknown');"}}},
"properties": {
  "producer": {"type": "keyword"},
  "trigger": {"properties": {"system": {"type": "keyword"}, "code": {"type": "keyword"}}},
  "model": {"properties": {"kind": {"type": "keyword"}}},
  "feedback": {"dynamic": "strict", "properties": {
    "rating": {"properties": {"system": {"type": "keyword"}, "code": {"type": "keyword"}}},
    "reasons": {"properties": {"system": {"type": "keyword"}, "code": {"type": "keyword"}}},
    "action": {"type": "keyword"}, "scope": {"type": "keyword"}, "rater_role": {"type": "keyword"}, "has_comment": {"type": "boolean"}
  }},
  "deployment": {"dynamic": "strict", "properties": {
    "site_id": {"type": "keyword"},
    "operation_id": {"type": "keyword"},
    "operation_seq": {"type": "long"},
    "activation_id": {"type": "keyword"},
    "activation_seq": {"type": "long"},
    "correlation_id": {"type": "keyword"},
    "registration_id": {"type": "keyword"},
    "action": {"type": "keyword"},
    "stage": {"type": "keyword"},
    "outcome": {"type": "keyword"},
    "fact_kind": {"type": "keyword"},
    "reason_code": {"type": "keyword"},
    "model_name": {"type": "keyword"},
    "model_version": {"type": "keyword"},
    "generation": {"type": "long"},
    "cleanup_warning": {"type": "boolean"},
    "source": {"properties": {
      "catalog_version_id": {"type": "keyword"}, "image_reference": {"type": "keyword"},
      "image_digest": {"type": "keyword"}, "local_image_id": {"type": "keyword"},
      "container_id": {"type": "keyword"}, "model_version": {"type": "keyword"},
      "generation": {"type": "long"}
    }},
    "target": {"properties": {
      "catalog_version_id": {"type": "keyword"}, "image_reference": {"type": "keyword"},
      "image_digest": {"type": "keyword"}, "local_image_id": {"type": "keyword"},
      "container_id": {"type": "keyword"}, "model_version": {"type": "keyword"},
      "generation": {"type": "long"}
    }},
    "attribution": {"properties": {
      "requesting_human": {"type": "keyword"}, "agent_id": {"type": "keyword"},
      "effective_actor": {"type": "keyword"}, "approver_id": {"type": "keyword"},
      "delegated_human": {"type": "keyword"}, "origin": {"type": "keyword"},
      "origin_authenticated": {"type": "boolean"}
    }},
    "legacy": {"properties": {
      "original_time": {"type": "keyword"}, "original_operation": {"type": "keyword"},
      "original_sequence": {"type": "long"}, "legacy_event_id": {"type": "keyword"},
      "legacy_hash": {"type": "keyword"}, "legacy_schema": {"type": "keyword"},
      "legacy_chain_seq": {"type": "long"}, "legacy_prev_hash": {"type": "keyword"}
    }}
  }}
}}
JSON
)
case "$status" in
  200|404) ;;
  *) echo "update medlog-events mappings failed with HTTP $status" >&2; exit 1 ;;
esac

expect_ok "$(printf '{"password":"%s","roles":["%s"]}' "$ELASTICSEARCH_API_PACS_PASSWORD" "$API_PACS_ROLE" |
  es PUT "/_security/user/$ELASTICSEARCH_API_PACS_USERNAME")" "create user $ELASTICSEARCH_API_PACS_USERNAME"

echo "elasticsearch security configured"
