# Deploying a model on a site

For an existing registration, switched to another catalog version through api-pacs. What the API does during the
switch is in [active-model-deployments.md](active-model-deployments.md); what the image must satisfy before it gets
here is in [inference-models/README.md](../inference-models/README.md#before-you-ship-a-model-image). Each step below is
there because skipping it caused or hid a failure on 2026-12-19 to 2026-12-23.

```bash
H="https://<site>"                     # $TOK: a session token with models.manage; never print it
M="<registration id>" NAME="<container name>" V="<catalog version id>"
api(){ curl -sS -H "Authorization: Bearer $TOK" "$@"; }
umask 077                              # for the whole session: the files below hold patient data
D=$HOME/deploy-$(date +%Y%m%d-%H%M); mkdir -p "$D"
DB=$(docker exec api-pacs printenv POSTGRES_DB_DATABASE); echo "${DB:?api-pacs names no database}"   # differs by site
C=$(docker inspect -f '{{.Id}}' "$NAME")
api "$H/api/v1/inference/model/$M/versions" | jq --arg v "$V" '.data[] | select(.id == $v)' > "$D/catalog.json"
A=$(jq -r .modelId "$D/catalog.json"); echo "${A:?version $V is not in the catalog}"
q(){ docker exec -i postgresql sh -c 'psql -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$0" -At -v m="$1" -v c="$2" -v a="$3"' \
  "$DB" "$M" "$C" "$A" <<< "$1"; }
LINKED="from ingestion_jobs where model_id = :'m' or container_id = :'c' or model_id = :'a'"
```

`LINKED` finds the same jobs as the switch: a job can name the registration, only the container, or the model ID of the
artifact. Jobs of another `tenant_id` are not touched by the switch: ignore them.

## 1. Before

1. **Linked ingestion jobs.** `q "select tenant_id, id, status, model_version, left(container_id, 12) $LINKED"`
   - No row, or none `RUNNING`: nothing to pause, study-service is not asked.
   - A `RUNNING` row: the switch succeeds only if study-service confirms the new version (step 2).
   - A `PAUSED_FOR_DEPLOY` row: an earlier switch did not finish. Resolve it first
     ([recovery](active-model-deployments.md#interrupted-deployment-recovery)).
2. **Does study-service follow deployments?** Only when a job is `RUNNING`. The check changes nothing:

   ```bash
   docker exec study-service /app/.venv/bin/python -c \
     'from src.services import deployment_registry as r; print(r.enabled())'
   ```

   `False` means it answers 409 to the confirmation and the switch fails at `drain_active`, with the old model still
   serving. On such a site: stop each running job (`POST $H/api/v1/inference/ingestion/job/<id>/stop`), switch, set the
   new version in the study-service configuration and recreate the API and every worker, then start the same jobs
   (`.../start`). Write down which jobs were running.
3. **Order with study-service.** A result key that study-service adds needs an api-pacs that removes it, or a model
   that accepts it: deploy that api-pacs first. The angiogram view classifier serves DeepCORO-JEPA, CathEF-CLIP and
   DeepRV-CLIP and must change together with study-service. An older study-service checks the classifier for
   DeepCORO-JEPA only and would store the labels of the new classifier as those of the old one for the other two. This
   applies to a study-service rollback too. Follow "Changing the classifier" in cardio-agent
   `study-service/docs/jepa-diagnostic-video-selection.md`.
4. **Record the state to come back to.**

   ```bash
   docker inspect -f '{{.Id}} {{.Config.Image}} {{.HostConfig.RestartPolicy.Name}}' "$C" | tee "$D/container.txt"
   api "$H/api/v1/inference/model/list" | jq --arg m "$M" '.data[] | select(.id == $m)' > "$D/registration.json"
   q "select * $LINKED" > "$D/jobs.txt"
   ```
5. **Back up whole databases**, never a list of tables: a backup of the chat once held 4 of its 17 tables. Then check
   that the dump can be read and compare the table counts.

   ```bash
   docker exec cardio-postgres sh -c 'pg_dump -U "$POSTGRES_USER" -d cardio_agent -Fc' > "$D/cardio_agent.dump"
   docker exec -i cardio-postgres pg_restore -l < "$D/cardio_agent.dump" | grep -c 'TABLE DATA'
   docker exec cardio-postgres sh -c 'psql -U "$POSTGRES_USER" -d cardio_agent -Atc "select count(*) from pg_tables where schemaname = '"'public'"'"'
   ```

   Do the same for the database `$DB` in the container `postgresql`. The dumps hold patient data: keep them on the
   site, and check with `ls -l "$D"` that only you can read them (`-rw-------`).
   Two services share the `cardio_agent` database and each has its own migration table: `alembic_version` belongs to
   study-service, `backend_alembic_version` to the chat (medical-agent). Read the one of the service you deploy.
6. **Choose the check studies now.** One typical study and one the model must skip, of the model's modality. Their images
   must still be in the local archive: open them in the viewer. A study marked as in the hospital PACS only has been
   purged; a stored result of it proves nothing about the new container.
7. **Take the "before" picture of the report** of the typical study, and read it. If it already says "The report could
   not be rendered", the comparison after the switch would call the failure "unchanged".

## 2. Switch

```bash
DEP=$(api -X POST "$H/api/v1/inference/model/$M/versions/$V/deploy" | jq -r .data.deploymentId)
api "$H/api/v1/inference/model/$M/deployments/$DEP" \
  | jq '.data.deployment | {status, stage, errorCode, errorMessage, rollbackError, containerName, updatedIngestionJobs, cleanupWarning}'
```

Repeat the second command until `status` is `COMPLETED`, `FAILED`, `ROLLED_BACK` or `INTERRUPTED`. Do not restart
api-pacs meanwhile. On anything but `COMPLETED`, go to section 4. The new container may keep a `-candidate-` name.

## 3. After

Do all of these. `COMPLETED` alone does not show that the model answers.

1. **Registration.** It must show the new image and container, and the old container must be stopped:
   `api "$H/api/v1/inference/model/list" | jq --arg m "$M" '.data[] | select(.id == $m) | {dockerImage, container: .container.id}'`
2. **Linked jobs.** Set `OLD=$C` and `C=$(docker inspect -f '{{.Id}}' <new container>)`, then repeat the query of 1.1:
   the same jobs, the same statuses as before, the new version and container. No job may still name `$OLD`.
3. **The container itself.** Same checkout as the image:

   ```bash
   IP=$(docker inspect -f '{{(index .NetworkSettings.Networks "pacs-net").IPAddress}}' "$C")
   python3 scripts/verify-model.py container inference-models/<Model> --url "http://$IP/api" \
     --catalog-entry "$D/catalog.json"
   ```

   It compares the name, version and provenance (source revision, weights hash) with the catalog entry that was
   deployed, checks the idle timeout and resources, and that the report renders the model's example bare and as the
   platform stores it. It loads no weights. For an image that is not in the catalog, give `--source-revision <commit>`
   instead. A local-only model has no provenance: `runtime-provenance` says `SKIP`, and you compare
   `docker inspect -f '{{.Image}}' "$C"` with the image you built.
4. **Restart policy**, only after `COMPLETED` and with the old container stopped. A managed switch creates the new
   container with the policy `no`, so that a failed or interrupted candidate cannot come back by itself. With `no` the
   active model stays down after a host reboot. Docker also starts a *stopped* container with the policy `always` when
   it restarts, and the old model would then run beside the new one. Neither command restarts anything:

   ```bash
   docker update --restart unless-stopped "$C"
   docker update --restart no "$OLD"        # skip if it was already removed
   docker inspect -f '{{.Name}} {{.State.Status}} {{.HostConfig.RestartPolicy.Name}}' "$C" "$OLD"
   ```
5. **A real request.** Run the typical study from the viewer. It must be admitted, end `COMPLETED` with the new version,
   and `docker logs --since 10m api-pacs 2>&1 | grep 'admission is blocked'` must find nothing. The second study must end
   `skipped` with a readable reason.
6. **The report, of a new result and of one stored before the switch.** Read the text. The page can load, and a
   screenshot can match the one before, while the report area shows only "The report could not be rendered". From the
   API, HTTP 200 is required:

   ```bash
   api -o /dev/null -w '%{http_code}\n' \
     "$H/api/v1/inference/worklist/studies/$STUDY/jobs/$JOB/report"   # study UID, study-service job id
   ```

After replacing a service too, wait for it before you judge it; the chat needs about 40 s to answer:

```bash
for p in 8585 8600; do   # medical-agent, study-service (which answers 401 without its token: it is up)
  for i in $(seq 60); do
    c=$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$p/health")
    case $c in 200|401) break ;; esac; sleep 2
  done; echo "$p $c"
done
```

## 4. Rollback

- `FAILED` or `ROLLED_BACK` without `rollbackError`: the API has restored the previous version. Check 3.1, 3.2 and 3.5
  against the files of 1.4 anyway.
- `rollbackError` set, or `INTERRUPTED`: find the step with
  `docker logs --since 1h api-pacs 2>&1 | grep event=rollback_step_failed`, then compare the registration, the running
  container and the jobs with the files of 1.4 before changing anything. Jobs may still be paused.
- `COMPLETED` but wrong: deploy the previous catalog version with the commands of section 2, then repeat section 3
  (3.4 too: this switch also creates a new container).
  Never remove and re-add a registration: that deletes its ingestion history.
- Keep the previous container and image until 3.5 and 3.6 have passed.
