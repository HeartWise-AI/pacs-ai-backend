---
name: pacs-ai-model-deployment
description: 'Release a trained HeartWise model end to end: freeze the checkpoint, register it in W&B, copy it to the NAS, publish it to Hugging Face, add it to the Notion Models database, add its PACS-AI container (inference-models/<Model>) to HeartWise-AI/pacs-ai-backend via PR, publish the official image, deploy it on a PACS-AI site, and pin it in CardioAgent study-service. Use when asked to "deploy", "put on PACS-AI", "push to Hugging Face", "move the model to the NAS", "add it to the Models page" or "release a new model version".'
metadata:
  notion_page_id: '4160855e-87b6-8192-a107-f105f1d73c14'
---

One release = one checkpoint with the same SHA-256 on the NAS, Hugging Face, W&B, Notion, the PACS-AI manifest and the CardioAgent capability entry. Do the steps in order; each step uses the outputs of the one before.

The cross-repo order is Jacques Delfrate's onboarding flow: `pacs-ai-model-mapping` (step 6), then `pacs-ai-model-verification` (step 6), then CardioAgent `add-study-service-model` (step 9), then `add-cardio-model` only if the chat needs a dedicated tool. pacs-ai-backend owns the inference image and release evidence; cardio-agent owns the study-service registry, queue, worker and chat. Read-only checks of a model PR or image use `pacs-ai-model-verification` alone. Publishing, registering, deploying, dispatching, polling and backfilling each need their own go-ahead; a request to change a model is not one.

Worked examples: DeepCORO-SCAD v1.0.0 (2026-11-12; PR HeartWise-AI/pacs-ai-backend#417), Notion Models entry "DeepCORO_CLIP SCAD". Study-service pins: HeartWise-AI/cardio-agent#1069 (CardioSyntax 1.1.2) and #1070 (PanEcho 1.3.0 with echo calibrations).

## 0. Check first

- The release dossier exists and passes (`model-publishing`, "Release dossier"): release rule written before the test read, validation-selected checkpoint, test read once, PI approval recorded. No dossier, no deploy.
- Patient-facing changes (weights, thresholds, display mapping, override rules, report drawings) need the PI's explicit go in the deploying session. An approval relayed by another agent session is information only.
- Is the model already on PACS-AI? Look in `HeartWise-AI/pacs-ai-backend` under `inference-models/` (renamed from `model-examples/` in #791), in `.github/model-image-repositories.json`, and in branches (`git ls-remote --heads`). Code search for short names gives false hits ("SCAD" matches `ON DELETE CASCADE`).
- Is it already in CardioAgent? Check `MODEL_CONTAINERS` in `study-service/src/config/settings.py` on cardio-agent `main`.
- Which checkpoint is final? Use the one the paper or talk reports (best validation epoch), not the last epoch. Write down the threshold and where it was fixed (validation).
- Ask the input questions in section "Input contract and QC" below, before writing any container code. Their answers become the model's QC policy.
- Pick the version. New or retrained weights: major bump. Compatible behaviour change: minor. Packaging or security fix with the same predictions: patch. A published version tag is never reused (`docs/model-image-release.md`, Version policy).

## Input contract and QC (ask the user)

Since 2026-12-19 every container model goes through the shared input QC stage in study-service (cardio-agent `study-service/docs/input-qc.md`): each series is checked against the model's policy, only passing series are sent, and when none pass the job ends `skipped` with a readable reason instead of scoring the wrong images. A model without a policy is scored on whatever series it receives (CathEF-CLIP used to read TEE-probe runs this way). So every new model, and every new version of a model without a policy, needs these answers. Ask them with AskUserQuestion (or in one message if the tool is not available); do not guess them from the code. Offer the training-data facts as the recommended option.

1. **Modality**: which DICOM modality codes may reach the model (`XA`, `US`, `ECG`, `DX`/`CR`...)?
2. **Views**: which view labels does the model need? Use the labels of the classifier it will be checked against: angiogram `angiogram_procedure_view_v1` (`Left Coronary`, `Right Coronary`, `Graft`, `LV`, `Aorta`, `Catheter`, `Femoral`, `Radial`, `TAVR`, `TEE probe`, `Pigtail`, `Other`) or echo `echo_prime_view_v1` (`A4C`, `A2C`, `PLAX`, `PSAX`... 20 labels). The answer is the views the model was trained on, not every view it tolerates.
3. **Frames**: minimum number of frames (2 excludes single stills; raise it only with data).
4. **How many series**: the most series the model reads (`num_videos` in `models/config.json`); `maxSeries` sends the first N passing series, in study order.
5. **View confidence**: a minimum classifier confidence, only if one was chosen on the validation split. Otherwise leave it out.
6. **When nothing passes**: skip (default, recommended) or run on all series (`allowFallbackToAllSeries: true`, needs a written reason).
7. **Unit of selection**: does the model pick its own clips inside a series (PanEcho filters clip by clip)? Then a series-level view check can drop good clips: check on real studies before turning the view check on.
8. **Automatic run label** (`automaticRunLabels`, e.g. `DIAGNOSTIC`) and whether the model reads other models' results (`upstreamInputs`, `docs/upstream-model-inputs.md`).
9. **Start on an exam that is still arriving** (`input_requirements.partial_exam`): may the model start before the whole exam has arrived, and on what? Every model declares the rule or states that it needs the whole exam; do not leave it undecided. Ask four things: (a) the minimum number of fully stored series (`minimum_series`); (b) which views count towards it (`eligible_views`, labels of the classifier of question 2; none given = any series of the model's modality); (c) how long to wait for that minimum (`timeout_seconds`, 60 to 3600); (d) how many eligible series are enough after that wait (`minimum_series_after_timeout`, below the minimum; (c) and (d) go together). Say who keeps the wrong series away from the model, because `partial_exam` itself filters nothing in the model: (1) the platform counts only `eligible_views` series towards the start, which decides when the model starts and not what it is sent; (2) the study-service input QC refuses series outside `qc.requiredViews` before the model is called; (3) the model's own code may filter again. A model is safe on a subset when (2) or (3) holds and what it reports about something not filmed yet is nothing or "not imaged". A model that relies on (2) alone must only ever be started through the study-service input QC, on the early path too; write that in its README. Ask it as a question: "if the model runs on these series only, what does the report say about what was not filmed yet?" The only acceptable answers are "nothing" and "not imaged"; "normal", "0 %" or a rule-out means the model needs the whole exam. Anchors (owner's decision, 2026-12-29, after review). CathEF (`CATH-EF`), 2 left coronary series: `logic.py` classifies every run itself and keeps left coronary runs for the LVEF (3). CathEF-CLIP, 2 left coronary series: it has no view filter of its own and scores the first 4 series it is sent; it relies on `qc.requiredViews: ["Left Coronary"]` enforced by the study-service input QC (2). DeepCORO-JEPA, 4 left or right coronary series, or 1 after 300 seconds, with its 2.3.1 release: it does not filter what it is sent and has no `qc` block yet; it marks a side with no run as "not imaged" only when the request labels every run it reads (`additionalMetadata.coronaryViews`) and no other view is among them. Without those labels the side check is off and an unfilmed side is reported like a filmed one, so its early start depends on the labels reaching the request, which the 2.3.1 PR must show. DeepCoro_CLIP generic, DeepCORO-SYNTAX and DeepCORO-SCAD need the whole exam: none checks that both coronary sides were filmed, so an early start on one side would report the other as normal or give a SYNTAX rule-out; they would need a per-side minimum in the contract and a model that masks the unfilmed side. Check the answer against the code: read how `logic.py` chooses its series (`num_videos`, the SeriesTime sort, a rule that needs both coronary arteries) and say so when the code needs more or fewer. The whole exam is the answer for a model that reads a single image, an ECG, a structured report or other models' results, for an echo report, and for a score that is wrong when a view is missing.

Write the answers as the `qc` block of `data/model_facts.json` (schema: `version`, `requiredViews`, `minViewConfidence`, `minFrames`, `modalities`, `maxSeries`; unknown keys fail the job), e.g. CathEF-CLIP:

```json
"qc": {"version": "cathef-clip-qc-1", "requiredViews": ["Left Coronary"], "modalities": ["XA"], "minFrames": 2, "maxSeries": 4}
```

Write answer 9 beside it, at the top level of `data/model_facts.json`:

```json
"input_requirements": {"partial_exam": {"minimum_series": 4, "eligible_views": ["Left Coronary", "Right Coronary"], "timeout_seconds": 300, "minimum_series_after_timeout": 1}}
```

Only `minimum_series` is required in the block (CathEF-CLIP: `{"partial_exam": {"minimum_series": 2, "eligible_views": ["Left Coronary"]}}`). `scripts/verify-model.py` refuses 0, a negative number, `2.0`, `true`, an unknown key in the block, any top-level facts key other than a language code, `automaticRunLabels`, `qc` and `input_requirements` (so a misspelled block is an error, not "the whole exam"), a view label that no classifier gives or that is repeated, `timeout_seconds` without `minimum_series_after_timeout` or the reverse, and a `minimum_series_after_timeout` that is not below `minimum_series`. It also compares the block with the model: the views are those of the classifier of the model's modality, they are given and among `qc.requiredViews` when the model has them, the minimum is not above `dicomUploadMax` or `qc.maxSeries`, and neither number is below `dicomUploadMin`. The fields are described in `inference-models/README.md`. When the model needs the whole exam, leave `input_requirements` out and write "needs the whole exam" with the reason in the model's README and in the PR. api-pacs reads the block in its exam completeness gate, which ships on its own branch: until that is live, every model waits for the whole exam whatever its facts say. A model without the block starts only on a complete exam. The block says when the model may start, not what it reads: the views it accepts stay in `qc.requiredViews`. Changing the block changes the published facts, so it needs a new patch version, a new image and the pin of step 9.

A view check also needs the classifier profile in study-service (`preprocess_profile` in `MODEL_CONTAINERS`, step 9). Without it every series fails the view check and every run is skipped. Before turning a policy on at a site, estimate the impact on the last 30 days from the stored classifications (`study_preprocess_runs` + `series_view_classifications` in `cardio_agent`): how many studies would be skipped, and what they contain. Report it to the PI; a large skip share is expected for non-coronary procedures, a large share of normal studies is a wrong policy.

## 1. Freeze the release bundle

In the training container (wise-training, `docker exec -i ravram`), stage `outputs/<project>/release_v<X.Y.Z>/`:

- `<run_id>/models/best_model_epoch_<K>.pt` (keep the run-folder layout; the manifest `weightsPath` points into it)
- `<run_id>/config.yaml` (training config) and the test config that holds `dataset_mean`/`dataset_std`
- `release.json`: task, architecture, weights path, SHA-256, normalisation, threshold and its source, split counts, held-out test metrics with 95% CI, limitations
- `README.md` model card (same numbers as release.json; no em dashes)

Compute `sha256sum` once and reuse that value everywhere.

Thresholds and display calibration (validation only):

- `thresholds.json`: per output the label definition, the selection rule (for example highest geometric mean of sensitivity and specificity; `specificity_99` for lesions), split used = validation, operating points. Test sensitivity, specificity, PPV and NPV are reported only.
- A display mapping (raw estimate to shown % and category) is refitted for every model version on the validation export and reproduced independently before shipping. Never fit on test: the first DeepCORO-JEPA mapping was fitted on the v12 test split and had to be replaced.
- Override rules are measured on the validation export and decided by the PI.

## 2. W&B

If the training ran with `use_wandb: false` (`*_no_wandb` folder) there is no run link. Create a release run in the training project (`entity mhi_ai`, `job_type=model-release`, tags `release`, `vX.Y.Z`), log the training config plus `release.json`, write the test metrics to `run.summary`, and log a `model` artifact with release.json, README and configs plus a `file://` reference to the NAS checkpoint (create the NAS copy first or the reference fails). Keep the run URL.

## 3. NAS

`/mnt/data1/models/<ModelName>/v<X.Y.Z>/` (root-owned; write from the `ravram` container where `/mnt` is mounted at `/media`, which runs as root). Copy the bundle plus the results JSON. Re-run `sha256sum` on the NAS copy.

## 4. Hugging Face

- Repo `heartwise/<family>_<task>` (for example `heartwise/deepcoro_clip_scad`). Private or gated unless Robert says otherwise. The release runner's read-only HF token must be able to read it.
- Upload only weights, configs, release.json and README. No prediction CSVs, file names or anything patient-level.
- Tag the commit `vX.Y.Z`; record the full commit hash (it becomes `modelRevision`). Check that the LFS SHA-256 shown by `model_info(files_metadata=True)` equals the local hash.
- Token: `$HF_HOME/token` in the container (account robertavrammd, org heartwise). Never print it.

## 5. Notion Models database

New row in Models (collection `2bf0855e-87b6-81f1-8047-000b2fb32cb8`), name `<Family> <Task>` like the siblings ("DeepCORO_CLIP MACE"). Fill Project, Status = Latest, Version, Datatype, Source, Author, Number of samples, Path (NAS checkpoint), wandb, HuggingFace, Github, YAML config, Inference Results, Date of last modification. Body: release table (checkpoint, SHA-256, HF revision, W&B, run dir, data CSV, PACS-AI path), model, data, held-out test table, limitations. If a previous version exists, set it to Archived.

## 6. PACS-AI container (pacs-ai-backend PR)

Follow the repo skills `.claude/skills/pacs-ai-model-mapping/SKILL.md` and `.claude/skills/pacs-ai-model-verification/SKILL.md`, and `docs/model-image-release.md`.

- Work in a worktree from `origin/master`, branch `feat/ra-<model>-model`. Copy the closest sibling (`inference-models/DeepCORO-MACE` for study-level DeepCORO-CLIP angiogram models, `inference-models/CathEF-CLIP` for CLIP video models). `inference-model-template/` (renamed from the old template in #793) is the generic skeleton, not the starting point for a CLIP model.
- `data/model_info.json`: semantic version, complete `provenance` (`sourceRepository`, `modelRepository`, immutable `modelRevision`, `weightsPath`, `weightsSha256`; `sourceRevision` stays null, the workflow stamps it), resources, DICOM level and upload limits, `supportedAdditionalMetadata` (`[]` = no Step-2 page), EN/FR feedback questionnaires. See `docs/model-provenance-contract.md`.
- A release that changes only the report may add `provenance.sameOutputsAs` (`version`: the earlier release with the same JSON results, `checkedFor`: this release's own version), so that the chat agent accepts it without a hand-edited version list. The release script compares both images and refuses the release if one output differs. Remove the block from any release that changes an output. Never put it in a local overlay. See "how to declare it" in `inference-models/README.md`.
- `download_model.py`: this model's HF repo, pinned revision, and a SHA-256 check that fails on mismatch. The Dockerfile reads the HF token only through `RUN --mount=type=secret,id=hf_token`.
- `models/config.json`: encoder settings, `num_videos`, pooling, checkpoint file name, and the training `dataset_mean`/`dataset_std` (wrong stats give garbage outputs).
- `models/class_mapping.json`: heads, task, threshold.
- `data/model_facts.json`: model card text with the held-out numbers, `automaticRunLabels`, the `qc` policy and `input_requirements.partial_exam` (or its absence, with the reason in the README) from "Input contract and QC".
- Add the Docker Hub mapping in `.github/model-image-repositories.json` (`heartwisehub/pacs-ai-<model>`). The publish workflow refuses unmapped directories.
- Keep `utils/model_lifecycle.py` from master: since commit 915449a5 the lifecycle routes require `PACS_AI_MODEL_CONTROL_TOKEN` (see step 8).
- Load the checkpoint with `strict=True` and run a parity check: deployed logic vs training predictions on a few test studies.
- Use the effective training settings, not the config.yaml values the training code ignores (for SCAD only `pooling_mode`, `attention_hidden` and `dropout` reached the head). `strict=True` loading catches mismatches.
- Parity with augmentation off: the DeepCORO_CLIP test loader applies RandAugment when `rand_augment: true`, so saved test CSVs are not an exact reference. Compare at tensor level with the training loader.
- Padding mask: zero-padded video slots must not move the logit (padding-invariance test = 0.0; mapping skill, PR #242).
- Test real DICOMs from every site, including 10/12-bit and MONOCHROME1 files (shared `utils/dicom_pixels.py`).
- Pin torch to the version the sibling model tests expect; check for dependabot bumps on master.
- Measure GPU memory with `scripts/benchmark-model-resources.py` and put the numbers in `resources`.
- Run the model's tests and the repo's manifest and release tests. Then the verifier, every check PASS (a SKIP of model tests is not release-ready):
  `python3 scripts/verify-model.py source inference-models/<Model> --run-model-tests --json model-verification-evidence.json`
- Every sentence the model shows a clinician (final reading, report, legend, hover text, model facts) follows `.claude/skills/no-ai-slop-models/SKILL.md`: a finding reads as a finding, no "flagged by the model, to verify" beside it, one caution in one place, English and French. A wording-only change is still a release: parity test, scan test, version bump, viewer first.
- Go through "Before you ship a model image" in `inference-models/README.md`. For a model with a report endpoint, add it to `REPLAYS` in `scripts/tests/report_chain_worker.py` and run `python3 -m unittest scripts.tests.test_report_chain`.
- Optional local candidate build (no publish): `python3 scripts/release-model.py inference-models/<Model> --image-repository heartwisehub/<repo> --hf-token-file <path>`.
- Push and open the PR to `master`. The repo requires a review. Read the inline review comments (Sourcery, Cursor) and answer them before merging.

## 7. Publish the official image (needs approval)

- Merge the reviewed PR.
- Create the Docker Hub repository if it does not exist, and give the release runner's read-only HF token access to the HF repo.
- On GitHub Actions run "Publish inference model image" (`.github/workflows/publish-model-image.yml`) on `master` with `model_directory=inference-models/<Model>`. A required reviewer of the `model-release` environment approves it. It builds on the `pacs-ai-release` runner, pushes the version tag, resolves the digest, uploads `model-release-evidence.json` and registers the version in the catalog. It does not deploy.
- If catalog registration failed, rerun the workflow with `catalog_recovery_run_id`, or use `scripts/register-model-release.py` with the evidence file.
- Verify the published image by digest: `python3 scripts/verify-model.py image inference-models/<Model> --image heartwisehub/<repo>@sha256:<digest>`.

## 8. Deploy on a PACS-AI site (needs approval)

Follow `docs/deploying-on-a-site.md` in pacs-ai-backend; it has the commands. Do not skip:

- Before: record the active version (step 1.1). If the running image is not in the catalog, as with a local overlay image, there is no version to go back to: stop.
- Before: list the model's linked ingestion jobs and whether any is `RUNNING`. If one is and study-service has deployment discovery disabled, it answers 409 and the switch fails at `drain_active`: stop the jobs, switch, update study-service, start them again.
- Before: a model with `provenance.sameOutputsAs` needs an api-pacs that knows the key; an older one rejects it. Deploy api-pacs first, and before rolling api-pacs back switch such models back first.
- Before: dump whole databases, not a list of tables. `alembic_version` is study-service's migration, `backend_alembic_version` the chat's.
- Before: choose check studies whose images are still in the local archive, and read the report in the "before" screenshot.
- After: check the registration, the linked jobs, `verify-model.py container` with the catalog entry, and that a real request is admitted.
- After `COMPLETED` only: `docker update --restart unless-stopped <new>` and `--restart no <old>`. A managed switch leaves the new container on `no`, which stays down after a host reboot, and a stopped container on `always` comes back.
- The angiogram view classifier serves three models. Change it, or roll study-service back, only in the order of cardio-agent `study-service/docs/jepa-diagnostic-video-selection.md` ("Changing the classifier"): an older study-service would store its labels under the wrong release.

- Existing model: activate the catalog version through api-pacs, either Workspace Settings in the viewer or `POST /api/v1/inference/model/<id>/versions/<versionId>/deploy`, then poll `GET /api/v1/inference/model/<id>/deployments/<deploymentId>` until `COMPLETED`. A failed activation restores the previous deployment; deploying an older version is the rollback. On MHI, `~/models-other-rollout/deploy-managed.sh` wraps this and also renames the candidate container and repoints `ingestion_jobs`.
- New model: initial registration is a separate step. `scripts/deploy-model.sh --register-only` can register an already published image, but it removes and re-adds an existing model, which cascade-deletes its ingestion history (issue #243). Do not use it on a model that is already registered.
- GPU: the gateway refuses a model whose container does not expose exactly one configured physical GPU UUID. Deploy pinned to one card (`MODEL_GPU_DEFAULT_UUID` / `MODEL_GPU_ASSIGNMENTS`, or the GPU control in Workspace Settings), then check `docker exec <name> nvidia-smi -L` shows one GPU. Legacy all-GPU containers fail admission.
- Control token: model images built from master after 915449a5 refuse `/inference/model/runtime`, `/load` and `/unload` unless the container has `PACS_AI_MODEL_CONTROL_TOKEN`. An api-pacs built from current master sets a per-container token when it creates the container. A container started by hand or by an older api-pacs has none, and the gateway cannot load or unload it. Check the api-pacs version on the site before deploying a master-built image.
- Candidate (`-rc`) images deploy only where `INFERENCE_ALLOW_CANDIDATE_DEPLOYMENTS=true`; leave it false in production.

## 9. Pin it in CardioAgent study-service (cardio-agent PR)

Follow cardio-agent `.agents/skills/add-study-service-model/SKILL.md` (and `add-cardio-model` only if the chat needs a dedicated tool; registry models are already runnable from chat).

- Read the version, model name and resources from the release evidence or the live `/inference/model-info`, not from a directory name.
- `study-service/src/config/settings.py` `MODEL_CONTAINERS`: set `preprocess_profile` when the `qc` policy has `requiredViews` or `minViewConfidence` (`angiogram_procedure_view_v1` or `echo_prime_view_v1`; classifications are cached per study, so models sharing a profile do not classify twice), and set `version` (a new model also needs a dedicated queue, a `study-celery-worker-<model>` service in all four compose files, and a concurrency variable no higher than `resources.maxConcurrentInferences`).
- `study-service/src/config/model_capabilities.json`: add the version to `versions` and check `weights_sha256`.
- Echo models: `backend/src/agent/modalities/echo/echo_calibration_serving.json` (and the ensemble weights) are keyed by model version. Add the new version only if the outputs are unchanged or the calibration was refit; say which in the PR (#1070 accepted PanEcho 1.3.0 without refit, by Robert's decision).
- Update `frontend/src/features/chat/__fixtures__/model-facts.json` and tests that pin the old version (`test_model_registry.py`, `test_routes_ingest.py`). Run the study-service unit suite with `-n0` and compare against `main`: under xdist real failures hide among environment errors.
- Open the PR to `main`; merge after review.
- Deploy study-service from a clean worktree of merged `main`: `study-service/scripts/deploy.sh --compose-dir <dir>` (API and every worker on one image; `--rollback` goes back). On MHI the script fails on `cp -p` of another user's `.env.deploy-bak`: build with it, set the image in `.env`, run `docker compose up -d --no-build` for the study services, then `study-service/scripts/check_image_drift.sh`.
- Site config: if the site `.env` sets `MODEL_IMAGE_DIGESTS`, update the model's `image_digest`, or results are labelled with the old digest.
- Never enable polling, dispatch a cohort or backfill as part of onboarding.

## 10. Verify live

- In the viewer, run the model from the AI menu on a de-identified demo study of its modality and read the full report. Check the version shown, the outputs against the parity numbers, and (echo) the calibrated values.
- Partial exam: read `GET /inference/model-facts` of the running container and check `input_requirements.partial_exam` is the released block (`verify-model.py container` does it: `runtime-input-requirements`; `release-model.py` refuses to publish an image that serves another block). Once the api-pacs exam completeness gate is live on the site (until then every model waits for the whole exam and there is no early start to test): open the report of a run that started early and check that nothing that was not filmed yet is reported as normal; then, on a de-identified exam sent series by series, check that the model does not start below `minimum_series` eligible series and starts once they are stored; with a timeout, that it starts on `minimum_series_after_timeout` after the wait and not before. A model without the block must start only when the exam is complete.
- Input QC: rerun one typical study and one study without the required views. The first must show `qc.outcome` `passed` or `partial` with the excluded series and reasons (`pipeline_jobs.qc_json`); the second must end `skipped` with `REQUIRED_SERIES_MISSING` or `INPUT_QC_FAILED` and the model not called.
- Wait for a replaced service to answer `/health` before judging it (the chat needs about 40 s).
- Stored results still render: open the report of a result stored before the switch and of a new one, and read the text. "The report could not be rendered" before and after is a failure, not "unchanged". The report may recompute display values from stored raw outputs, so old results can change appearance.
- A newly arriving study is picked up by automatic ingestion, if the model has an ingestion job.
- Check the gateway logs show one GPU UUID for the container and no lifecycle 401s.
- Keep the previous container and image until the result is confirmed; write the rollback steps down.

## 11. Close the loop

- Add the PR links (pacs-ai-backend and cardio-agent), image digest and deploy date to the Notion Models row.
- Log the release in the project's Notion page (for SCAD: SCAD3 Autoresearch Log).
- Report to the PI: decision and numbers first, then links (NAS, HF revision, PRs, image tag and digest, W&B, Notion), what was verified (parity, verify-model, live run) and what was not, and the rollback.
- Never print secrets. `.netrc` holds the W&B key: read it with tools that do not echo it, and rotate the key if it leaks into a log.

## Where practice differs from this flow

The QC policies of CathEF-CLIP and DeepRV-CLIP went live on MHI on 2026-12-19 the same way (facts-only overlays, version unchanged, `~/security-20261127/deploy-20261219-qc/`); their next published versions carry the policy from master (#869).

On MHI some models run local security overlay images instead of the published image: `FROM` the released `heartwisehub` version plus patched files from master, swapped in with a container swap tool (PanEcho 1.3.0 and CardioSyntax 1.1.2 on 2026-12-15, `~/security-20261127/deploy-20261215-echo-syntax/`). This was done because the released images lacked security fixes, and the overlay left `utils/model_lifecycle.py` at the released version because live containers have no control token yet. It is an exception, not the release path: such images have no release evidence and no catalog entry. To return to the flow, bump the patch version, publish it through step 7 and activate it through step 8.
