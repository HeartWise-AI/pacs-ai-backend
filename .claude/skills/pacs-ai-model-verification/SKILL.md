---
name: pacs-ai-model-verification
description: Verify new or updated PACS-AI inference model source and immutable Docker images. Use for model PR review, release readiness, or post-publication image checks. Do not use to publish, register, or deploy a model unless the user separately requests that mutation.
---

# PACS-AI model verification

Use `scripts/verify-model.py` as the authoritative verifier. Do not replace executable checks with a manual checklist.

Scope: verification checks the structure of a model container (the configuration files are present and the Docker service plugs into the rest of PACS-AI). It does not test the model's predictions. Prediction parity (deployed code against training predictions) belongs to the release flow in `../pacs-ai-model-deployment/SKILL.md` (step 6) and the reproduction recipe in `../pacs-ai-model-mapping/SKILL.md`.

Read `../pacs-ai-model-mapping/SKILL.md` when a failure concerns model architecture, preprocessing, DICOM selection, output heads, or prediction parity.

When verification passes and CardioAgent must execute the model, hand the exact
verified contract and immutable release evidence to
[`HeartWise-AI/cardio-agent:.agents/skills/add-study-service-model/SKILL.md`](https://github.com/HeartWise-AI/cardio-agent/blob/feat/study-latest-results/.agents/skills/add-study-service-model/SKILL.md).
That downstream workflow owns the Study Service registry, dedicated Celery queue
and worker, Compose wiring, and execution-path validation. Verification alone does
not authorize deployment, study dispatch, polling, or backfill.

## Choose a mode

- Use `source` for a model PR, a new model directory, or an update to model code or metadata.
- Use `image` only for an already built immutable image identified by `repository@sha256:<digest>`.
- Use `container` for a running container: a site overlay image without a registry digest, or the check after a deployment.
- Default to `source` when the request does not identify an image digest.

## Source verification

For an explicit model:

```bash
python3 scripts/verify-model.py source inference-models/<ModelName> \
  --json model-verification-evidence.json
```

For all models changed from a known base revision:

```bash
python3 scripts/verify-model.py source --changed-since <base-revision> \
  --json model-verification-evidence.json
```

Add `--run-model-tests` only when the model's Python dependencies are installed. A skipped model-test check means source verification is incomplete for release readiness, even when static verification passes.

The verifier checks the manifest and resource contract, approved image mapping, provenance-aware Dockerfile contract, lifecycle helpers, OpenAPI endpoints, model tests, the report contract (a model that serves `/inference/render-report` declares `capabilities.renderReport` and documents an example), and forbidden credentials or packaged weights. Models that set `"releaseChannel": "local"` in `data/model_info.json` are local-only: they require `Dockerfile.local` instead of an official Dockerfile, skip image-repository and release-Dockerfile checks with an explicit reason, and must not declare provenance or appear in the publication mapping.

For a model with a report endpoint, also run the report chain (needs `fastapi`, `pydantic`, `pydicom` and `numpy`, no weights or GPU):

```bash
python3 -m unittest scripts.tests.test_report_chain
```

It passes what predict writes through the keys study-service adds and the api-pacs filter into the model's own report code, without a language and with `?language=en` and `fr`. A failure means stored results of this model show "The report could not be rendered". Fix the model or the filter; do not remove the key from `inference-models/tests/report_chain/platform_result_keys.json`.

For a PR that adds or changes `input_requirements.partial_exam`, the verifier checks the form of the block and that it agrees with `data/model_info.json` and `qc` (views of the model's modality and among `qc.requiredViews`, minimum between `dicomUploadMin` and the most series the model reads). It cannot tell whether the model is safe on a subset. The block only decides when the platform starts the model; it does not filter what the model is sent. Answer these by reading `logic.py`, the facts and the report code, and write the answers in the review:

- [ ] **Who keeps the wrong series away?** One of three, and say which. (a) The model: `logic.py` classifies or filters its series itself (CathEF: it keeps left coronary runs only). (b) The platform: the model has no filter, `qc.requiredViews` is set, `eligible_views` is among it (the verifier checks this), and the study-service input QC enforces it before the model is called (CathEF-CLIP). Then the review states that the model must only be started through that input QC, on the early path too, and the README says so. (c) Neither: fail, unless the model handles any series safely by itself.
- [ ] **What is said about what was not filmed?** Run on the minimum only, or read the code path: every side or structure with no series is left out or marked "not imaged", never normal, 0 % or a rule-out. A model that reads one territory only (CathEF, CathEF-CLIP: LVEF from left coronary runs) says nothing about the rest and passes. A model that scores several territories passes only if it masks the missing one, and the review states the condition under which it does. DeepCORO-JEPA masks a side only when `additionalMetadata.coronaryViews` labels every run it reads and no other view is among them; without the labels `side_check.available` is false and the unfilmed side is reported like a filmed one, so its block is acceptable only with those labels guaranteed on the early path.
- [ ] Are `eligible_views` exactly the views the model uses, so that a series that counts is a series it reads?
- [ ] For a model that masks or omits a territory, or that branches on how complete the exam is: is there a test in its folder that runs it on such a subset and reads the report? (Not asked of a single-territory model whose code path is the same on 2 series and on the whole exam.)

A model that fails the first two keeps no block and waits for the whole exam (DeepCoro_CLIP generic, DeepCORO-SYNTAX and DeepCORO-SCAD today: none checks the coronary side). Until the api-pacs exam completeness gate is live, the block changes nothing on a site and an early start cannot be observed.

For a PR that adds or changes text a clinician reads, also go through the review checklist of `../no-ai-slop-models/SKILL.md`. The verifier does not read wording.

## Image verification

Require an immutable digest. Do not accept `latest` or another mutable tag as release identity.

```bash
python3 scripts/verify-model.py image inference-models/<ModelName> \
  --image heartwisehub/<repository>@sha256:<digest> \
  --json model-verification-evidence.json
```

Image verification pulls the artifact, checks its OCI labels and packaged checkpoint hash, and starts a temporary container to compare `/inference/model-info` with the source manifest. On that container it also runs the checks of `container` mode below. Private registry access may require user approval and credentials. Never expose credentials in commands, logs, or evidence.

When the manifest declares `provenance.sameOutputsAs`, a `same-outputs` check pulls that earlier release too and requires identical network code, packages and model files and exactly equal JSON results (`inference-models/README.md`, "A release that changes only the report"). It runs both images on the CPU and can take many minutes. In `container` mode this check is a `SKIP`.

## Container verification

```bash
python3 scripts/verify-model.py container inference-models/<ModelName> --url http://<container address>/api \
  --catalog-entry catalog.json   # or --source-revision <commit>, for an image that is not in the catalog
```

- `runtime-identity`: the model ID, name, version and all provenance fields equal the catalog entry (an entry of `GET /api/v1/inference/model/<id>/versions`), or the manifest with the given source revision. Without either argument it fails for a model with provenance.
- `runtime-provenance`: `SKIP` for a model with `releaseChannel: "local"`, which declares none (a released model without provenance fails): only its name and version were compared, so check the image ID by hand.
- `runtime-resources`: the idle timeout and GPU resources are declared and equal the manifest.
- `runtime-input-requirements`: `/inference/model-facts` serves the `input_requirements` of the model's source (`partial_exam`: the eligible series with which the model may start on an exam that is still arriving). A container that lost the block waits for the whole exam; one that gained or changed it starts on other series than released. Both fail, and so does a served `null`. `scripts/release-model.py` runs the same comparison before it publishes an image.
- `report-chain`: the report endpoint renders the model's example bare and with the platform's keys through the api filter, to the same HTML. `SKIP` when the model neither declares nor serves a report; one without the other fails.

Use an up-to-date checkout, also for an older image: the source (manifest, report example) is read at the revision the image was built from, so that commit must be in the clone. An older source without a report example gives `report-chain: SKIP ... NOT CHECKED`; open a report in the viewer. The requests load no weights.

## Safety

Verification is read-only with respect to PACS-AI and the registry. It may pull a Docker image and start a temporary local container in `image` mode.

Do not publish, push, register, replace, restart, or remove a model. Do not invoke `scripts/deploy-model.sh` or a publication workflow unless the user explicitly requests that separate action.

## Interpret and report

Report every check as `PASS`, `FAIL`, or `SKIP`.

- `PASS`: the check executed and satisfied its contract.
- `FAIL`: the check executed and found a violation.
- `SKIP`: the check could not run or does not apply; preserve the reason.

Distinguish regressions introduced by the change from inherited issues in existing containers. Do not call a model release-ready when any required check failed or when model-specific tests were skipped.

Return the model name and version, source revision, image digest when applicable, overall result, failed or skipped checks, and the evidence path.

## Also runs in CI

The workflow `.github/workflows/model-verification.yml` ("Model verification") runs the same script on every pull request and every push to `master` that touches `inference-models/**`, `inference-model-template/**`, the image repository map, the release and verify scripts, `AGENTS.md` or this skill. It can also be started by hand with a mode (`source` or `image`), a model directory and, for `image`, an immutable digest reference.

## Worked example (2026-11-12)

DeepCORO-JEPA container 1.1.1, `source` mode with `--run-model-tests` at commit `cf09a93`: required-files, manifest, image-repository, release-contract, shared-helpers, openapi, source-artifacts and model-tests (18 passed) all PASS. `image` mode was not run because no image had been published yet, so there was no digest to verify.
