> **Deprecated since 2026-12-30: use [DeepCORO-JEPA](../../DeepCORO-JEPA/README.md).**
> DeepCoro_CLIP_generic (this folder, `DeepCoro_CLIP/generic`) is kept so that results already stored stay readable. Do not deploy it on a new
> site, do not link it to an ingestion job and do not publish a new image. `scripts/release-model.py` and
> `scripts/deploy-model.sh` refuse it unless `--allow-deprecated` is given, `--all` skips it, and the "Publish inference
> model image" workflow refuses it. DeepCORO-JEPA is another model: its percentages and flags are not those of DeepCoro_CLIP_generic.
> `data/model_info.json` carries the `deprecated` entry. A site that still runs it stops offering it with `RETIRED_MODELS`.

# DeepCoro-CLIP generic

DeepCoro-CLIP model for vessel-level coronary angiogram findings, including
stenosis, calcification, chronic total occlusion, and thrombus.

Model weights are hosted on Hugging Face at
[heartwise/DeepCoro_CLIP_generic](https://huggingface.co/heartwise/DeepCoro_CLIP_generic)
and fetched at Docker build time from the immutable revision recorded in
`data/model_info.json`. The build verifies the selected checkpoint against its
declared SHA-256 before creating the image.

The checked-in `models/config.json` is based on `config.json` from that pinned
Hugging Face revision (Git blob `66931ca58515454cd430ed9b1bb58f8d5c8de5f1`).
It also makes the architecture and normalization defaults used by the existing
1.0.0 deployment explicit, so those settings cannot drift with future code.

## Official release

Official images are built from reviewed `master` commits by the protected
`Publish inference model image` GitHub Actions workflow. Select
`inference-models/DeepCoro_CLIP/generic` and leave `publish_latest` disabled. The
workflow publishes the immutable semantic-version tag, records its digest, and
registers the verified artifact in the PACS-AI model catalog.

Do not build or push the official tag manually and do not overwrite the legacy
`heartwisehub/pacs-ai-deepcoro-clip-generic:1.0` image.

## Local build

For local development, place the verified checkpoint in its configured path and
build the explicitly local image:

```bash
mkdir -p models/zcb8cu0l_20260213-033432
cp /path/to/best_model_epoch_11.pt models/zcb8cu0l_20260213-033432/
docker build --platform linux/amd64 -f Dockerfile.local -t deepcoro-clip-generic:local .
```

The local Dockerfile verifies the checkpoint fingerprint and marks the image
with `ai.heartwise.release.channel=local`; it is not an official release path.

## Run

```bash
# CPU
docker run -p 8000:8000 deepcoro-clip-generic:local

# GPU
docker run -p 8000:8000 --gpus all deepcoro-clip-generic:local

# Interactive shell on pacs-net
docker run -it --network pacs-net --gpus all --entrypoint /bin/bash deepcoro-clip-generic:local
```

## Report

`POST /inference/render-report` with `{"result": <data of a JSON-mode predict>}` answers `{"htmlBase64", "modelVersion"}`
without loading the model. `?language=en` or `?language=fr` gives the report in one language; without it, headings and the
final reading are in both. The body is checked by `report_input.py`: numbers, calls against `models/class_mapping.json`, and
the two stored texts against what this model writes; anything else answers 422.

When no video of the study can be decoded, predict answers 200 with `predictions: {}` and "No video could be extracted or
processed from the current DICOM series"; the report is a page that says so, without schema or segments. 1.1.3 and earlier
answered 200 with the text "Error in _process_predictions" as the result, also when the forward pass failed; that stored
result gets the same page, which says so. A failed forward pass now answers 500 (`PROCESSING_ERROR`).

`coronary_report.py` and `final_reading.py` are copies of the DeepCORO-JEPA files (each image is built from its own
directory). Edit them there, then copy; `scripts/tests/test_coronary_report_copies.py` fails when they differ.
`report_html.py` holds what is specific to this model:

- the % is shown only for five segments: proximal and mid RCA, proximal and mid LAD and proximal LCx. For the other segments the
  estimate usually stays near 0% even when the segment is flagged (381 results stored at MHI), so they show only whether
  they are flagged. An estimate below 5% is not shown either; an estimate that is not shown is in the hover text and the
  method details;
- the shown %, the word, the colour and the state come from the estimate as it is printed, with one decimal: 69.96 is printed 70.0% and
  reads severe. 1.2.2 took the whole part of the unrounded number, so that it read moderate next to "70.0%";
- flagged and **shown** at 70% or more is severe, in red; every other flagged segment reads the word of its %, like any other
  ("mild to moderate ~45%"), with a dashed outline. One without a %, as the left main always is, has no such word and reads "left main:
  stenosis flagged", whatever its estimate. The words are those of DeepCORO-JEPA 2.2.14 (final reading rules fr9);
- a flagged stenosis **shown** at 100%, so on these five segments only, reads occluded and is drawn so (the output is clamped to
  0-100). On the others an estimate of 100% is in the hover text only. DeepCORO-JEPA decides an occlusion by
  its occlusion output; this model has none, so the estimate decides, by the owner's scale and as cardio-agent words the same
  result. The CTO flag does not make a segment occluded; it is named on its own;
- a segment that is not flagged is grey, "stenosis not flagged", never green or "normal": the result does not record which
  coronary arteries were imaged, and the report says so under the final reading;
- calcification, thrombus and CTO calls are named in the vessel lines and tagged in the table, not drawn on the schema.
  Segments with a thrombus or CTO call, and any call on the posterior LV branch, are also listed under the final reading.
  The stored `modelRecommendations`, which ask for an urgent evaluation on any thrombus call, are not printed;
- dominance, occlusion, FFR/iFR, stent and attention images are not outputs of this model, and the report says so.

The JSON result names these rules in `final_reading` (`{"rules": "fr9"}`, absent from an answer without a reading). A result
without it was stored by 1.2.1 or earlier and is drawn with fr3, byte for byte as 1.2.1 drew it. A 1.2.1 container answers 422
to a result stored by 1.2.2 or later (unknown key): after a rollback to 1.2.1, run those studies again. 1.2.2 and 1.2.3 store the same
result (`fr8`) and open each other's; 1.2.4 draws them with fr9. Both answer 422 to a result stored by 1.2.4: after a rollback, run those
studies again.

## Container log

The log has counts, shapes, the labels of the run filter and the type and place of an error or a warning, never its text, a DICOM value,
a UID or a part of the request. `utils/private_log.py` does this for the whole process, libraries included; the access log has
the method, the known route and the status. `tests/test_private_logs.py` and
`../../tests/private_log_suite.py` (shared with the other models that use it) run every path with invented identifiers, also in a served
process, and look for them in both. Runs are numbered in the order received by the filter, then in time order among the runs it kept.

An error answer has a fixed message, the type of the error and an `errorCode`, never the text of the error or a part of the request. A
request of another shape is answered 422 `INVALID_REQUEST`, an exception anywhere else 500 `PROCESSING_ERROR`, and `/inference/render-report` names the bad field, not its value.

## Changelog

- Deprecated 2026-12-30 in favour of DeepCORO-JEPA (`deprecated` in `data/model_info.json`); the version stays 1.2.4 and no image of it is published.
- 1.2.4: words of the report only (owner's decision, 2026-12-28): final reading rules fr9, those of DeepCORO-JEPA 2.2.14. Same model, weights,
  thresholds, probabilities, flags, shown percentages, states, severities and colours; the JSON result is that of 1.2.3 except `final_reading.rules`.
  - A flagged lesion with a % reads like any other, "mid LAD mild to moderate ~45%" · "IVA moyenne légère à modérée ~45 %", without "(flagged by the
    model, to verify)" · "(signalée par le modèle, à vérifier)", in the reading, the hover texts, the table (no "Flagged" chip) and the segment detail.
  - Legend: "Dashed outline: stenosis flagged, shown below 70% or without a %"
    · "Contour en tirets : sténose signalée, affichée sous 70 % ou sans %". Method details: "Yellow, dashed outline: …".
  - A flagged segment without a % reads "ramus: stenosis flagged" · "ramus : sténose signalée", for several branches "D1, D2: stenoses flagged" ·
    "D1, D2 : sténoses signalées", in place of "ramus flagged by the model, to verify" · "ramus signalé par le modèle, à vérifier". Hover texts, the
    segment table and detail say "Stenosis flagged" · "Sténose signalée"; the label of the schema reads "Ramus · stenosis
    flagged" · "Ramus · sténose signalée".
  - Legend of the yellow band: from 5%, the first % this model shows (it said 1%).
  - A result stored by 1.2.2 or 1.2.3 is redrawn with these words (method details: "fr9; stored as fr8"); earlier ones render as before.
  - Several branches with the ramus are masculine plural in French.
  - Deploy order: first the viewer, study-service and the chat that read the rules fr9, then this container. A 1.2.3 container answers 422
    to its results.
- 1.2.3: the JSON result of a prediction, weights, thresholds and predictions are those of 1.2.2, byte for byte; the page, the log and the
  answers on an error change.
  - Container log: datasets, request metadata, UIDs, series and instance numbers and error texts are no longer printed.
  - Warnings and log records of libraries are printed without their text; the access log has the method, the known route and the status, and nginx logs no request.
  - An error while the text of a result is written answers 500 `PROCESSING_ERROR`; it was a result to show with "Error in _get_diagnosis" or
    "Error in _get_recommendations" in place of the text. `seriesInstanceImages: null` in JSON mode answers as an empty request does.
  - HTML mode skips an instance it cannot read, as JSON mode does (500 for the whole study before), and answers a request without images.
  - Error answers: a fixed message with the type of the error, no longer its text; a request of another shape is answered 422
    `INVALID_REQUEST` instead of the default answer, which repeats the values sent; an unsupported output mode is answered 400 (500 before).
  - The shown %, word, colour and state follow the estimate as printed, with one decimal. They change only within 0.05 below a whole
    number, on the five segments with a %. A flagged 69.96 read "moderate ~65% (flagged by the model, to verify)" in yellow next to
    "70.0%"; it reads "severe ~70%" in red. A flagged 99.96 reads occluded instead of "critical ~95%".
  - The notes, legend and method details say which % decides: the one shown. "(occluded)" · "(occluse)" is on the schema label, and
    the tag of the segment detail is "Occluded" · "Occluse". An estimate printed next to a segment without a % has one decimal
    ("est. 85.0%", "est. 85%" before), the posterior LV branch included.
  - French page: "sténose affichée 48 %" and "Occluse" ("affiché 48 %" and "Occlus" before).
  - A result stored by 1.2.2 is redrawn with these corrections. One stored by 1.2.1 or earlier renders as before, except that the label
    "Tronc commun · possible" of the French page no longer covers the start of the next label.
- 1.2.2: words of the report only (owner's rule, 2026-12-24): final reading rules fr8, those of DeepCORO-JEPA 2.2.12. The word
  follows the shown %: below 30% mild, 30-49% mild to moderate, 50-69% moderate, 70-89% severe, 90-99% critical, 100% occluded. "Possible
  significant lesion" / "Lésion significative possible" is gone: a segment flagged but shown below 70% reads its word and
  "(flagged by the model, to verify)" / "(signalée par le modèle, à vérifier)", and one without a % reads the flag alone. The %
  is not calibrated and tends to be too low (raw regression output, see `docs/output_labels_and_thresholds.md` of
  HeartWise-AI/DeepCORO_CLIP), and the report now says so under the segment table. The %
  next to the word is rounded inside its band (48% reads ~45%, 86% ~85%; it was ~50% and ~90%). The JSON result has one more key,
  `final_reading.rules`; predictions, diagnosis, recommendations, weights and thresholds are unchanged. Because of that key the
  release does not declare `provenance.sameOutputsAs`.
- 1.2.1: nginx waits 300 seconds for a prediction, as long as api-pacs and study-service do, instead of the default 60. A
  large study that took longer was answered 504 while the model was still computing. No change to weights,
  preprocessing, predictions, thresholds or reports.
- 1.2.0: new report, drawn like the DeepCORO-JEPA report, and `/inference/render-report` for stored results
  (`capabilities.renderReport`). HTML-mode predict returns the same report instead of the previous page. JSON output,
  weights, preprocessing, thresholds and calls are unchanged, and results stored by 1.1.1 and later can be rendered.
  Without a video that can be decoded, predict answers an empty result that says so instead of an error text, and a failed
  forward pass is an error (500) instead of a success.
- 1.1.3: release-only patch bump so the existing 1.1.2 Docker tag is not overwritten and this artifact can be published through the protected catalog-ingestion pipeline. No change to weights, preprocessing, predictions, thresholds or reports.
- 1.1.2: security patch: PyTorch 2.13.0 (CUDA 12.6 build), torchvision 0.28.0, closing the open Dependabot PyTorch advisories (incl. critical GHSA-53q9-r3pm-6pq6 and high GHSA-63cw-57p8-fm3p). Unpinned Python dependencies are now pinned to the versions of the previous image. Same weights, preprocessing, thresholds and report; predictions checked against the previous image on synthetic and real XA studies.

## License

Copyright (c) 2024-2026 HeartWise-AI. The code of this folder and the model weights are licensed under
[CC BY-NC 4.0](../../../LICENSES/CC-BY-NC-4.0.txt): non-commercial use with attribution. Commercial use requires written
permission from HeartWise-AI. How to attribute, earlier versions and third-party parts: [NOTICE.md](../../../NOTICE.md).

The run-filter weights (`heartwise/VasoVision`) stay under the MIT License stated on Hugging Face.
