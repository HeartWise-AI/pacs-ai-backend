# inference-models — adding an inference model to PACS-AI

Each subdirectory is a **self-contained FastAPI container** for one model. The Go backend (`api-pacs`)
ingests DICOMs and calls the model's `/predict`. Copy an existing model (e.g. **`CathEF-CLIP`**) as your
template.

> **AI agents:** a machine-readable version of this guide lives at
> [`.claude/skills/pacs-ai-model-mapping/SKILL.md`](../.claude/skills/pacs-ai-model-mapping/SKILL.md)
> (Claude Code auto-loads it; Codex/others see [`AGENTS.md`](../AGENTS.md)).

## File layout
```
inference-models/<ModelName>/
  logic.py             # CustomPredictionService(BasePredictionService) — you write (model-specific)
  download_model.py    # HF snapshot_download — you set this model's repo_id
  main.py, config.json # entrypoint + app config — copy verbatim
  requirements.txt, Dockerfile, nginx.conf, supervisord.conf
  data/model_info.json # PACS-AI UI/ingestion contract  ← you write
  data/model_facts.json
  models/config.json           # architecture + checkpoint + normalization  ← you write
  models/class_mapping.json    # output heads                                ← you write
  models/*.py                  # video_encoder, multi_instance_linear_probing, … — copy
  models/<checkpoint>.pt       # pulled from HF at build (not committed)
  utils/*.py                   # BasePredictionService etc. — copy helpers you need
```

## The files you author

**`models/config.json`** — `VideoEncoder` (mvit, 16 frames, output 512), `MultiInstanceLinearProbing`
(attention+cls_token), `VideoMILWrapper` (`num_videos`, `stride`, `resize`), `ModelStateDict.model_path`
(the `.pt` filename inside the HF repo), and **`dataset_mean`/`dataset_std`** (per-model, must match
training — CathEF≈96.6/44.8, DeepRV≈134.0/27.3, DeepCoro stenosis≈122.1/28.8).

**`models/class_mapping.json`** — each output head → `{head_dim, task, name, threshold?, min?, max?}`,
where `task` is `regression` (clamp using mapping bounds) or `binary_classification` (sigmoid). Head names
must match the checkpoint keys `mil_model.module.heads.<name>.*`.

**`data/model_facts.json`** — the model facts card (`en`, optionally `fr`) plus optional top-level keys
read by study-service. `automaticRunLabels` (PACS-447) lists the run labels put on every automatic
(ingestion) run of the model, for example `["DIAGNOSTIC"]` for the angiogram models; `[]` means none.
Labels are free text, 1–40 characters. A model image released before this key existed gets
`DIAGNOSTIC` for angiogram models and no label otherwise, so the key takes effect only once the image
is rebuilt and released (`scripts/verify-model.py` checks the key).

`input_requirements.partial_exam` says when the model may start on an exam that is still arriving
(owner's decision, 2026-12-29). api-pacs reads it:

```json
"input_requirements": {
  "partial_exam": {
    "minimum_series": 4,
    "eligible_views": ["Left Coronary", "Right Coronary"],
    "timeout_seconds": 300,
    "minimum_series_after_timeout": 1
  }
}
```

| Field | Type | Meaning |
|---|---|---|
| `minimum_series` | whole number, 1 to 50, required | The smallest number of fully stored eligible series with which the model may run before the whole exam has arrived. A series counts once all its images are stored. For an angiogram a series is one filmed run; for an echocardiogram, one clip. |
| `eligible_views` | list of view labels, optional | The views that count towards the minimum. Absent: any series of the model's input modality counts. |
| `timeout_seconds` | whole number, 60 to 3600, optional | How long to wait for `minimum_series` before the smaller number below is enough. Given with `minimum_series_after_timeout` or not at all. |
| `minimum_series_after_timeout` | whole number, 1 to `minimum_series` - 1, optional | The number of eligible series that is enough after the wait. Given with `timeout_seconds` or not at all. |

- **What starts it:** the rule starts a run by itself only with `PARTIAL_EXAM_AUTOMATIC_RUNS=true` in
  api-pacs. With `PARTIAL_EXAM_ENABLED=true` alone it applies to a run a clinician asks for.
- **Absent `partial_exam`:** the model waits for the whole exam. This is the default, and the right
  choice for a model whose answer is only meaningful on the complete exam (an echo report) or that
  reads a single image, an ECG, a structured report or the results of other models. A clinician may
  still run it on the stored videos of an angiogram that is growing.
- **View labels** are those of the two view classifiers, read from their class mappings, and all the
  labels of one model come from one classifier. Angiogram
  (`DeepCoro_CLIP/procedure_view_classifier/models/class_mapping.json`, `main_structure`):
  `Left Coronary`, `Right Coronary`, `Other`, `Graft`, `Catheter`, `Femoral`, `LV`, `TAVR`, `Aorta`,
  `Radial`, `TEE probe`, `Pigtail`. Echocardiogram (`ECHO-PRIME/view_classifier/models/class_mapping.json`):
  `A4C`, `A2C`, `PLAX`, `PSAX` and the 16 other labels of that file. Spelling and capitals count.
- **Who may declare it:** only a model that is safe on a subset of the exam. The block decides when
  the platform starts the model; it does not filter what the model is sent. So the wrong series must
  be kept away by the model's own code (CathEF classifies its runs and keeps the left coronary ones)
  or by `qc.requiredViews` enforced by the study-service input QC (CathEF-CLIP has no filter of its
  own and must always be started through that QC). And the model must never report a side or a
  structure that was not filmed yet as normal. A model that scores both coronary arteries without
  checking that both were filmed needs the whole exam.
- **Refused by `scripts/verify-model.py`:** `0`, a negative number, `2.0`, `"2"`, `true`, a number out
  of range, an unknown key under `input_requirements` or `partial_exam`, `null`, an unknown or
  repeated view label, an empty `eligible_views`, `timeout_seconds` without
  `minimum_series_after_timeout` or the reverse, a `minimum_series_after_timeout` that is not below
  `minimum_series`, and `input_requirements` without `partial_exam`. At the top level of the facts
  only a two-letter language code, `automaticRunLabels`, `qc` and `input_requirements` are accepted:
  `inputRequirements`, `input_requirement`, a top-level `partial_exam` or `min_series` are errors. A
  misspelled key would otherwise mean "the whole exam" without anyone noticing.
- **Compared with the model:** `eligible_views` are labels of the classifier of the model's modality
  (`supportedDicomModalities`: XA angiogram, US echocardiogram). When the facts have
  `qc.requiredViews`, `eligible_views` is given and among them. `minimum_series` is not above
  `dicomUploadMax` or `qc.maxSeries`, and neither it nor `minimum_series_after_timeout` is below
  `dicomUploadMin`.
- **What it is not:** it does not change which series the model reads, how many it reads at most
  (`dicomUploadMax`, `qc.maxSeries`) or which views it accepts (`qc.requiredViews`). It only says when
  the model may start.
- **Values today:** CathEF (1.6.4) and CathEF-CLIP (1.0.8): 2 left coronary series; both read left
  coronary views only (CathEF by its own filter, CathEF-CLIP through the input QC). DeepCORO-JEPA gets
  4 left or right coronary series, or 1 after 300 seconds, with its 2.3.1 release; it marks a side
  with no run "not imaged" only when the request labels every run it reads
  (`additionalMetadata.coronaryViews`), so its early start needs those labels. Every other model has no `partial_exam` and waits for the whole exam.
  DeepCoro_CLIP generic, DeepCORO-SYNTAX and DeepCORO-SCAD wait on purpose: none checks the coronary
  side, so an early start on one side would report the unfilmed side as normal or give a SYNTAX
  rule-out. They would need a per-side minimum in this contract and a model that masks the unfilmed
  side.
- api-pacs reads the block in its exam completeness gate, which ships separately. Until it is live
  the block changes nothing.
- The facts are part of the image: a value takes effect once the image is rebuilt and released under
  a new patch version. `verify-model.py source` validates the block; the `image` and `container` modes
  check that the container serves the block of its source (`runtime-input-requirements`), and
  `scripts/release-model.py` refuses to publish an image that does not.

**`data/model_info.json`** — `modelId/modelName/modality`, upload bounds, `supportedOutputModes`, feedback
questionnaires, **`supportedAdditionalMetadata`**, and immutable model provenance when the artifact has
been pinned. See the [model provenance contract](../docs/model-provenance-contract.md); omit provenance for
a legacy model instead of adding partial values or placeholders. Set `"releaseChannel": "local"` only for
intentionally unpublished trees that ship `Dockerfile.local` and must never enter the image allowlist or
release workflow.

**`logic.py`** — required. Owns head post-process, JSON/HTML reports, SeriesTime sort + truncate,
padding `video_mask`, and optional metadata filters. Do not ship a copied sibling model's `logic.py`
unchanged.

**`download_model.py`** — required. Set this model's gated HF `repo_id` (template copies still point at
another model).

### Upload bounds
Existing CLIP models use **`dicomUploadMin: 1`** and **`dicomUploadMax: num_videos`**. Short studies are
zero-padded. Only set min = `num_videos` if the model truly requires exactly N uploads.

## Two things that bite people

### 1. `supportedAdditionalMetadata` → the Step-2 "variables" page
A non-empty list (e.g. `["main_structure","status"]`) makes PACS-AI show a **second page** asking the user
to tag each DICOM before inference; **`[]` shows no page**. api-pacs forwards only the `additionalMetadata`
fields a model declares here, so a model with `[]` receives none. **After changing this field you must rebuild and
redeploy the model image** — a running container built before the change keeps the old UI. (DeepRV-CLIP kept
asking for variables after PR #242 because its deployed image predated the change, while CathEF-CLIP had
been redeployed.)

### 2. The zero-padding attention mask (PR #242 — correctness bug)
CLIP models pad each study up to `num_videos` with **zero videos**. The MIL attention+CLS pooling must
exclude the padded slots, or their constant embedding dominates pooling and collapses the head (EF saturates
~100%, RV mis-calls). `logic.py`'s `_run_inference` builds a real-video boolean `video_mask` and
`VideoMILWrapper.forward` applies it when it matches the instance count. **Test:** holding the real video
fixed and changing the padding content must move the logit by exactly **0.0**.

## A model that reads other models' results

A model can take values from other models' stored results for the same study (VENTRIC-AI angiogram reads
CathEF-CLIP, DeepRV-CLIP and DeepCORO-JEPA). Declare `upstreamInputs` in `data/model_info.json`, implement
`POST /inference/derive-inputs`, and read `additionalMetadata.upstreamResults` in `/inference/predict`. The
contract, the viewer form keys (`label`, `group`, `options`, `display`) and the security checks are in
[docs/upstream-model-inputs.md](../docs/upstream-model-inputs.md).

## Weights (HuggingFace)
Weights live in a **gated** repo (e.g. `heartwise/CathEF_CLIP`, `heartwise/DeepRV_CLIP`), downloaded at
build time. During development, pass the token only as a BuildKit secret:
```bash
docker build --secret id=hf_token,src=./hf_token.txt -t heartwisehub/<model>:<v> .
```
Keep `hf_token.txt` gitignored. Gated repos return 401 anonymously.

## Deprecated models

A model that another one replaced keeps its folder, so that stored results stay readable, and says so in
`data/model_info.json`:

```json
"deprecated": {"since": "2026-12-29", "replacedBy": "CathEF-CLIP", "reason": "..."}
```

`since` is a date (YYYY-MM-DD), `replacedBy` the `modelName` of another model of this repository that is not itself
deprecated, `reason` one plain sentence ("Replaced by X; ..."), without a claim that the two models give the same numbers.
Leave the key out for a current model: `null` is an error, not "current", and so is a misspelled key. One
validation, `scripts/model_deprecation.py`, is used by every tool below, with and without `--allow-deprecated`. `scripts/verify-model.py source` validates
the entry and reports it in the `manifest` check. `scripts/release-model.py` and `scripts/deploy-model.sh` refuse the
model unless `--allow-deprecated` is given (for a security rebuild of a model that a site still runs; the entry is
validated either way), `deploy-model.sh --all` skips a validly deprecated model and fails on an invalid entry, and the "Publish inference model image" workflow refuses it
always, catalog recovery included. A container built from the folder serves the entry in `/inference/model-info`;
api-pacs and study-service read that payload as plain JSON and ignore keys they do not know. Add a banner at the
top of the model's README.

| Deprecated | Since | Use instead |
|---|---|---|
| CathEF (`CATH-EF`) | 2026-12-29 | CathEF-CLIP |
| CardioSyntax (`DeepCoro_CLIP/cardio_syntax`) | 2026-12-30 | DeepCORO-SYNTAX |
| DeepCoro_CLIP_generic (`DeepCoro_CLIP/generic`) | 2026-12-30 | DeepCORO-JEPA |

## Before you ship a model image

The platform stores more than your container returns, and reads more than `/inference/predict`. Check, in this order:

1. **The report accepts what the platform stores.** For a model with `POST /inference/render-report`:
   - `capabilities.renderReport` is `true` in `data/model_info.json`; without it api-pacs never asks for the report;
   - `docs/openapi.json` has a synthetic request example for it, and at least one documented result is exactly what
     `/inference/predict` writes;
   - api-pacs adds `?language=en` or `?language=fr`, the language of the viewer. A report that follows it documents the
     `language` query parameter in `docs/openapi.json`; one in a single language ignores it. The test asks for both.
   - the model has an entry in `REPLAYS` of `scripts/tests/report_chain_worker.py`. The test then runs predict output ->
     keys added by the platform -> api-pacs filter -> your report code, without weights:

     ```bash
     python3 -m unittest scripts.tests.test_report_chain     # needs fastapi, pydantic, pydicom, numpy
     ```

   A strict report input is fine: refuse unknown keys. When predict gains a key, the report input must accept it in the
   same change. Keys added by study-service are listed in `tests/report_chain/platform_result_keys.json`. The `qc` key
   was added without this check on 2026-12-19, and the reports of two models were refused for four days.
2. **Model-info identifies the container.** `/inference/model-info` returns `version`, `provenance.sourceRevision` and
   `provenance.weightsSha256`. study-service and the view-classifier check refuse or mislabel results without them.
3. **The idle timeout and resources are declared and measured** (`resources.idleTimeoutSeconds`,
   `peakMemoryMiB`...; `scripts/benchmark-model-resources.py`). The model manager uses them to unload and place models.
4. **The verifier passes** on the source, then on the image:

   ```bash
   python3 scripts/verify-model.py source inference-models/<Model> --run-model-tests
   python3 scripts/verify-model.py image inference-models/<Model> --image heartwisehub/<repo>@sha256:<digest>
   # An image without a registry digest (a site overlay): start it, then
   python3 scripts/verify-model.py container inference-models/<Model> --url http://<address>/api \
     --source-revision <commit the image was built from>
   ```

   The image and container modes run points 1 to 3 against the served endpoints, and fail when the name, version or
   provenance is not the expected one. The release script refuses to publish an image whose resources or report fail.

### A release that changes only the report: how to declare it

The chat agent accepts a new version of a model without a review of its numbers when the release says, and the release
script has checked, that its JSON results are those of an earlier release. Add this to `provenance` in
`data/model_info.json`:

```json
"sameOutputsAs": {"version": "2.2.6", "checkedFor": "2.2.9"}
```

- `version`: the earlier release whose JSON numbers, thresholds and calls this one repeats exactly.
- `checkedFor`: the version of this release. In the next release the old value counts for nothing and the release script
  refuses it, so a copied block cannot vouch for a version nobody compared.
- **Leave the block out when any JSON output changes**, even one digit or one word, and when you are not sure. Remove it
  when you start such a release from one that had it. Most releases have no block, and nothing changes for them.

You need the block, the older image in the registry, and nothing else: `scripts/release-model.py` compares the new image
with `<repository>:<version>` before it publishes, and `verify-model.py image` repeats it. All of this must be equal:

1. **What the sites run on a GPU, byte for byte:** every file under `/app/models` (weights, thresholds, class mapping,
   configuration and network code), `config.json`, every other Python file that imports a GPU library such as torch, and
   the functions of `logic.py` that use one or read its tensors (`.float()`, `.cpu()`, `.detach()`, `.sigmoid()`,
   `.softmax()`). The rest of `logic.py` and the report code may change: they run on the CPU
   at the sites too, and points 3 and 4 compare what they return.
2. **The versions of Python and of the installed packages**, except those that only install software or serve HTTP, and
   the environment variables of the image.
3. **The complete JSON answer of `/inference/predict`** to the same studies: `docs/examples/predict_request_json.json` if
   the model has one (no patient data), otherwise two synthetic studies made for the modality (XA, US, ECG, DX, CR). A
   model that reads `coronaryViews` gets the view labels and the dominance as study-service sends them.
4. **The results of the code after the network**, for the raw outputs behind the documented examples (`REPLAYS`, point 1
   above) and for 200 sets of drawn outputs per example. This finds a threshold that is written in the code.

Equal is exact: no tolerance, numbers to the last bit, and `1` is not `1.0`. On one machine, with the same number of
threads, the same calculation gives the same bits, so a difference is a change. In the result and its `predictions`, these
keys are skipped, and nowhere deeper: `version` and `modelVersion` when they hold the release's own version, `provenance`,
`timestamp`, and `predictions.seconds` (the elapsed time of EchoAlign).

**What it does not show.** The predictions are compared on the CPU only, never on a GPU. The GPU path is covered by
identical code and packages (points 1 and 2), not by a measurement; a helper without torch that changes what the network
receives only on a GPU would be missed. The check also samples inputs and cannot prove equality for all of them. Read
your diff of `logic.py` too. For EchoAlign the drawn outputs vary the classification heads only.

The release is refused when anything differs, when the older image cannot be pulled or has other weights, when the model
skips the study or gives no prediction, and when it has no JSON mode or no entry in `REPLAYS`. A model that cannot run on
a CPU cannot declare the block.

The images run one after the other on 4 CPU cores and at most 32 GB of memory, without network: about 8 minutes per image
for DeepCORO-JEPA, and the whole comparison stops after 75 minutes. A container also stops by itself at that time if the
script was killed. The older image is pulled by digest, so a local image under the same tag stays as it is.

An image built outside the release script (a site overlay) has no such check and must not carry the block. api-pacs and
the model's `utils/resource_config.py` must know the key: see [Deploying a model on a site](../docs/deploying-on-a-site.md).

**The text reads like a clinician wrote it.** Every sentence the model shows (final reading, report, legend, hover text) follows
[No AI slop in model outputs](../.claude/skills/no-ai-slop-models/SKILL.md): a finding is location, severity word and value, with
no "flagged by the model, to verify" beside it, and at most one caution per report. A wording-only change is still a release.

To install the image on a site, follow [Deploying a model on a site](../docs/deploying-on-a-site.md).

## Publish / register
Provenance-aware images are published only after merge through the protected release workflow. For a local build and verification using the official Dockerfile:
```bash
python3 scripts/release-model.py inference-models/<ModelName> \
  --image-repository heartwisehub/pacs-ai-<model> \
  --hf-token-file /secure/path/hf_token
```
See [Reproducible model image releases](../docs/model-image-release.md). The command validates provenance, stamps the Git commit, verifies OCI labels and `/model-info`, and does not push unless `--publish` is explicitly supplied.

Registration remains separate. `deploy-model.sh --register-only` authenticates through the backend's server-controlled `/v1/iam/login` endpoint using
`TENANT_ID`, `PACS_ADMIN_EMAIL`, and `PACS_ADMIN_PASSWORD` from `scripts/.env.deploy`. Because the request
contains the admin password, `API_BASE_URL` must use HTTPS unless it points to `localhost` or `127.0.0.1`.
See `scripts/.env.deploy.example` for the complete configuration.

If CardioAgent must execute the released model, continue in `HeartWise-AI/cardio-agent` with
[`add-study-service-model`](https://github.com/HeartWise-AI/cardio-agent/blob/feat/study-latest-results/.agents/skills/add-study-service-model/SKILL.md).
That workflow owns CardioAgent's Study Service registry entry, dedicated Celery queue and worker, Compose
configuration, and execution-path tests. Building, publishing, or registering the inference image here does
not authorize CardioAgent deployment, study dispatch, polling, or cohort backfill.

Legacy images that do not yet declare provenance may still use the old build path during migration. `latest` is opt-in and never the deployment source of truth. After publishing a new version, deploy the recorded immutable digest through the controlled deployment workflow; a running container keeps its old image and `model_info.json` until explicitly upgraded.

**`outputMode` note:** `supportedOutputModes` in `model_info.json` lists what the container can serve.
The mode api-pacs actually calls is the registered model `outputMode`. `DEFAULT_OUTPUT_MODE` in
`deploy-model.sh` applies only to **new** registrations; redeploying an existing model keeps its prior mode
(update via admin UI or `PUT /v1/inference/model/{id}/update`).

## Reproduce a deployed prediction locally
`snapshot_download` the gated checkpoint, rebuild the model from `models/config.json` +
`class_mapping.json` (expect **0 missing / 0 unexpected** keys), then select videos the same way
`logic.py` does: **sort by SeriesTime** (the Go backend sorts by UID suffix, not SeriesTime), apply any
metadata filter when `additionalMetadata` is present, take the first `dicomUploadMax`, preprocess and mask.
A ~0.01 gap is the DICOM-vs-mp4 decode path; a large gap means wrong video selection or wrong
`dataset_mean/std`.
