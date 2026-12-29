# Archive studies for CardioAgent's chat

Automatic ingestion looks at recent studies only, so an older study in the PACS
never had a model run, and study-service does not know it. These internal routes
let CardioAgent's backend list a patient's PACS studies and run the site's models
on one of them.

## Who may call

`Authorization: Bearer $PACS_AI_HANDOFF_TOKEN`, with the network rules of the
sign-in handoff (signin-handoff.md): the internal network, or the one remote
host allowed there. The two headers name the chat's verified user:

* `X-Tenant-ID`: the workspace
* `X-External-User-ID`: the CardioAgent user ID

The request runs as the PACS-AI user linked to that account, with that user's
own access. A user without a link gets `403 link_required`: opening PACS-AI once
from CardioAgent links the accounts.

| Route | Guards |
|---|---|
| `POST /v1/internal/archive/studies` | linked user, accepted policies (as the viewer's PACS search) |
| `POST /v1/internal/archive/studies/run` | the same, `processing.manage` and access to all models (as the viewer's study reprocessing) |

## List

`{"patientId": "..."}`: one exact patient ID, without `*`, `?` or `\`. The search
covers every PACS source of the workspace's running ingestion jobs.

`200 {data: {studies: [{studyInstanceUid, studyDate, studyDescription, modalities, runnable}], truncated}}`,
the newest first, 200 at most, without the patient's name or ID. `runnable`: a
running ingestion job reads this kind of study.

If one source does not answer, the whole call is `503 unavailable`: an incomplete
list would read as "no other study". `503 not_configured`: no running ingestion
job has a PACS source.

## Run

`{"patientId": "...", "studyInstanceUid": "..."}`: one study a call. The study is
looked up again under that patient, then goes through the viewer's manual run:
quota, retrieval queue, every current model for this kind of study.

`201 {data: {runId, models}}`. `404 not_found`: not a study of this patient, or no
model reads it. `409 run_active`. `409 already_run`: the study had a study-wide
run before, whatever its outcome; another one is started in the viewer. `429`: quota.

No log line holds the patient ID, and it is never in an address.
