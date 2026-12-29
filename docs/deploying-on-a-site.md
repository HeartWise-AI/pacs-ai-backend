# Deploying a model on a site

For an existing registration, switched to another catalog version through api-pacs. What the API does during the
switch is in [active-model-deployments.md](active-model-deployments.md); what the image must satisfy before it gets
here is in [inference-models/README.md](../inference-models/README.md#before-you-ship-a-model-image). Each step below is
there because skipping it caused or hid a failure on 2026-12-19 to 2026-12-23.

```bash
H="https://<site>" M="<registration id>" V="<catalog version id>"
read -rsp 'Session token with models.manage: ' TOK
# The header goes through a pipe: a token in the arguments of curl is visible to every user of the host.
api(){ curl -sS -H @<(printf 'Authorization: Bearer %s\n' "$TOK") "$@"; }
umask 077                              # for the whole session: the files below hold patient data
D=$HOME/deploy-$(date +%Y%m%d-%H%M); mkdir -p "$D"
DB=$(docker exec api-pacs printenv POSTGRES_DB_DATABASE); echo "${DB:?api-pacs names no database}"   # differs by site
q(){ docker exec -i postgresql sh -c 'psql -v ON_ERROR_STOP=1 -U "$POSTGRES_USER" -d "$0" -At -v m="$1" -v c="$2" -v a="$3"' \
  "$DB" "$M" "$C" "$A" <<< "$1"; }
LINKED="from ingestion_jobs where model_id = :'m' or container_id = :'c' or model_id = :'a'"
```

`q` and `LINKED` are used from step 1.2 on, after 1.1 has set `C` and `A`. `LINKED` finds the same jobs as the switch: a
job can name the registration, only the container, or the model ID of the artifact. Jobs of another `tenant_id` are not
touched by the switch: ignore them.

## 1. Before

1. **Record the active version, or stop.** The API can only go back to a version that is in the catalog. After the
   switch it no longer says which one was active, so find it now:

   ```bash
   api "$H/api/v1/inference/model/list" | jq --arg m "$M" '.data[] | select(.id == $m)' > "$D/registration.json"
   C=$(jq -r .container.id "$D/registration.json")
   docker inspect -f '{{.Id}} {{.Name}} {{.Config.Image}} {{.Image}} {{.HostConfig.RestartPolicy.Name}}' "$C" \
     | tee "$D/container.txt"
   api "$H/api/v1/inference/model/$M/versions" > "$D/versions.json"
   jq --arg v "$V" '.data[] | select(.id == $v)' "$D/versions.json" > "$D/catalog.json"
   A=$(jq -r .modelId "$D/catalog.json"); echo "${A:?version $V is not in the catalog}"
   # PREV: the available catalog version whose image is the image that runs now
   RUNNING=$(docker inspect -f '{{.Image}}' "$C") PREV=
   while IFS=$'\t' read -r id reference digest; do
     repository=${reference%%@*}; repository=${repository%:*}
     [ "$(docker image inspect -f '{{.Id}}' "$repository@$digest" 2>/dev/null)" = "$RUNNING" ] && PREV=$id
   done < <(jq -r '.data[] | select(.status == "AVAILABLE") | [.id, .imageReference, .imageDigest] | @tsv' "$D/versions.json")
   jq --arg v "$PREV" '.data[] | select(.id == $v)' "$D/versions.json" > "$D/previous.json"
   echo "${PREV:-STOP: the running image is not in the catalog, there is no version to go back to}"
   ```

   **On `STOP`, do not switch.** It is the normal case for a local overlay image (`*-local:*`). The old container is
   kept after a switch, but no API call registers it again, and the nearest catalog version is not what was running: it
   lacks the changes of the overlay. First do one of these:
   - Publish the image that runs now, the same image ID, to the registry and the catalog
     ([release process](model-image-release.md)), and repeat this step until it prints a version ID.
   - Or have a restore procedure for this container written, tried on another container and accepted by the owner of the
     site before the switch. There is none in this repository. Removing and adding the registration is not one: it
     deletes the ingestion history.
2. **Linked ingestion jobs.** `q "select tenant_id, id, status, model_version, left(container_id, 12) $LINKED"`
   - No row, or none `RUNNING`: nothing to pause, study-service is not asked.
   - A `RUNNING` row: the switch succeeds only if study-service confirms the new version (step 1.3).
   - A `PAUSED_FOR_DEPLOY` row: an earlier switch did not finish. Resolve it first
     ([rollback](active-model-deployments.md#how-a-rollback-ends),
     [interruption](active-model-deployments.md#interrupted-deployment-recovery)): the next deployment deletes the
     pause record that says how the jobs were.
   - Keep the rows: `q "select * $LINKED" > "$D/jobs.txt"`
3. **Does study-service follow deployments?** Only when a job is `RUNNING`. The check changes nothing:

   ```bash
   docker exec study-service /app/.venv/bin/python -c \
     'from src.services import deployment_registry as r; print(r.enabled())'
   ```

   `False` means it answers 409 to the confirmation and the switch fails at `drain_active`, with the old model still
   serving. On such a site: stop each running job (`POST $H/api/v1/inference/ingestion/job/<id>/stop`), switch, set the
   new version in the study-service configuration and recreate the API and every worker, then start the same jobs
   (`.../start`). Write down which jobs were running.
4. **Order with study-service.** A result key that study-service adds needs an api-pacs that removes it, or a model
   that accepts it: deploy that api-pacs first. The angiogram view classifier serves DeepCORO-JEPA, CathEF-CLIP and
   DeepRV-CLIP and must change together with study-service. An older study-service checks the classifier for
   DeepCORO-JEPA only and would store the labels of the new classifier as those of the old one for the other two. This
   applies to a study-service rollback too. Follow "Changing the classifier" in cardio-agent
   `study-service/docs/jepa-diagnostic-video-selection.md`.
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
8. **Is api-pacs recent enough for `sameOutputsAs`?** Only if the model's `provenance` has that block. An older api-pacs
   drops it from the catalog and refuses the model-info of the new container, so the switch fails. Deploy api-pacs first.
   It must also be the version that the release was registered with: an entry registered through an older api-pacs has no
   block, cannot be corrected, and does not match the image. Publish a new patch version then.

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

1. **Registration.** Take the new container from the result of the operation, not by name: the old container may still
   have the usual name.

   ```bash
   OLD=$C
   C=$(api "$H/api/v1/inference/model/$M/deployments/$DEP" \
     | jq -r '.data.deployment | select(.status == "COMPLETED") | .active.containerId // empty')
   [ -n "$C" ] && [ "$C" != "$OLD" ] && echo "new container $C" || echo "STOP: no new container"
   api "$H/api/v1/inference/model/list" \
     | jq --arg m "$M" --arg c "$C" '.data[] | select(.id == $m) | {dockerImage, isNewContainer: (.container.id == $c)}'
   docker inspect -f '{{.Name}} {{.State.Status}}' "$C" "$OLD"
   ```

   `isNewContainer` must be `true` and the old container stopped. On `STOP`, do not go on with the next steps.
2. **Linked jobs.** Repeat the query of 1.2: the same jobs, the same statuses as before, the new version and container. No
   job may still name `$OLD`.
3. **The container itself.** Use the scripts of an up-to-date `master`, also for an older image: the verifier reads the
   model's source at the revision the image was built from (`git fetch origin` first).

   ```bash
   IP=$(docker inspect -f '{{(index .NetworkSettings.Networks "pacs-net").IPAddress}}' "$C")
   python3 scripts/verify-model.py container inference-models/<Model> --url "http://$IP/api" \
     --catalog-entry "$D/catalog.json"
   ```

   It compares the name, version and provenance (source revision, weights hash) with the catalog entry that was
   deployed, checks the idle timeout and resources, that it serves the start rule of its source (`runtime-input-requirements`: `input_requirements.partial_exam`,
   or none), and that the report renders the model's example bare and as the
   platform stores it. It loads no weights. `report-chain` says `SKIP ... NOT CHECKED` for an image whose source has no
   documented report example yet; step 3.6 then decides. For an image that is not in the catalog, give `--source-revision <commit>`
   instead. `same-outputs: SKIP` means that the model declares the same results as an earlier version
   (`provenance.sameOutputsAs`); the release compared the two images, and this step does not repeat it. An image built
   on the site was never compared: it must not have the block. A local-only model has no provenance: `runtime-provenance` says `SKIP`, and you compare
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
   and this must find nothing:
   `docker logs --since 10m api-pacs 2>&1 | grep -E 'event=predict_stream .*outcome=manager_unavailable'`.
   A line means the model manager refused a request: admission to the model is still closed, or there was no room on the
   GPU in time. The second study must end `skipped` with a readable reason.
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

What the API restores by itself, and what it leaves, is in
[How a rollback ends](active-model-deployments.md#how-a-rollback-ends).

- `FAILED` or `ROLLED_BACK` without `rollbackError`: the previous version is restored. Verify it: the registration names
  the container of `container.txt`, the jobs are as in `jobs.txt`, then 3.5, and 3.3 with the old entry (`$C` is still
  the old container): `cp "$D/previous.json" "$D/catalog.json"`.
- `rollbackError` set: change nothing yet, and do not start another deployment, which deletes older pause records. Read

  ```bash
  docker logs --since 1h api-pacs 2>&1 \
    | grep -E 'event=(rollback_step_failed|ingestion_jobs_left_paused)|rollback: candidate=|admits requests again'
  ```

  and compare the registration, the containers and the jobs with the files of 1.1 and 1.2.
  - The candidate could not be unloaded: the previous container serves and the jobs were given back.
  - The candidate was still busy: the previous container stays closed until the candidate is idle, then reopens by itself
    (`admits requests again`); do not restart it. Jobs that were running stay `PAUSED_FOR_DEPLOY`. When it has reopened
    and 3.5 passes, start the ones that were running in `jobs.txt` (`POST .../ingestion/job/<id>/start`).
  - The registration could not be restored: it names the candidate, which keeps answering. Fix that first.
- `INTERRUPTED` (api-pacs restarted): follow
  [Interrupted deployment recovery](active-model-deployments.md#interrupted-deployment-recovery).
- `COMPLETED` but wrong: go back to the version recorded in 1.1.

  ```bash
  echo "${PREV:?no catalog version to go back to: use the restore procedure agreed in 1.1}"
  V=$PREV; cp "$D/previous.json" "$D/catalog.json"      # 3.3 must now expect the old version
  ```

  Then repeat section 2 and all of section 3 in the same shell. 3.4 too: this switch also creates a new container.
  Never remove and re-add a registration: that deletes its ingestion history.
- **Rolling api-pacs itself back** to a version that does not know `provenance.sameOutputsAs`: first switch every model
  whose provenance has that block back to a version without it. The older api-pacs refuses their model-info, also the copy
  it stored, and the model cannot be used. This lists them:

  ```bash
  for id in $(api "$H/api/v1/inference/model/list" | jq -r '.data[].id'); do
    api "$H/api/v1/inference/model/$id/versions" \
      | jq -r --arg m "$id" '.data[] | select(.active and .provenance.sameOutputsAs) | "\($m) \(.modelId) \(.version)"'
  done
  ```
- Keep the previous container and image until 3.5 and 3.6 have passed.
