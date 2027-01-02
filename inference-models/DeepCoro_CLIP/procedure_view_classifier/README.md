# Angiogram procedure view classifier 2.0.1

Classifies every run (multi-frame XA video) of a coronary angiography study: procedure phase, main structure,
projection, contrast and dominance. Run order over the complete study then gives the PCI / post-PCI status.
Consumers use it to pick the diagnostic coronary runs that DeepCORO-JEPA and other models read.

**2.0.1** halves the GPU memory; model, thresholds, rules and results are those of 2.0.0. The Linear and Conv weights are kept in
bfloat16, the type autocast already converted them to. 500 random validation videos on the same GPU: 17,000 output numbers,
0 different. Whole process (`nvidia-smi`): 1,244 MiB against 2,474 MiB. Both measured on an RTX PRO 5000 with PyTorch 2.14,
not with this image's CUDA 12.6 build, which does not support that card: repeat the check on the target GPU before the switch.

**2.0.0** replaces the VasoVision X3D weights with DeepCORO-JEPA ProcedureView v2 (EchoJEPA ViT-L encoder and
an attentive probe). Model ID, container name, request, identity fields, label strings, chronology and the
`ambiguousTimingStatus` option are those of 1.0.6. Every fact about training and validation is in
`data/model_facts.json`.

## Response

One row per video in `predictions`. `docs/CONTRACT.md` is the contract for consumers; the full schema is in
`docs/openapi.json`.

- Kept from 1.x: `main_structure`, `contrast_agent`, `stent_presence`, `dominance`,
  `dominance_left_probability`, `status`, `series_time`, `dicom_name`, `series_instance_uid`,
  `sop_instance_uid`, and `chronology_time` / `chronology_source` / `status_reason` when they apply.
- New: `phase`, `phase_probabilities`, `projection`, `projection_angles`, `stent_probability`,
  `main_structure_model`.

### Phase rule

| Condition | `phase` |
| --- | --- |
| P(not coronary) >= 0.5, or the top structure is not the left or right coronary | `not_coronary` |
| contrast, P(device) >= 0.1878 | `device` |
| contrast, lower P(device) | `diagnostic` |
| no contrast, P(device) >= 0.9967 | `device` |
| no contrast, lower P(device) | `unknown` |

`utils/phase_rule.py` implements it and `tests/test_phase_rule.py` checks it against the reference labelling.
The thresholds are in `models/config.json` and are served in `preprocessingContract.phaseRule`; the container
does not start when the two differ.

- `stent_presence` is `present` only for a `device` run. `stent_probability` is a separate head that also fires
  on old stents, so it must not be used to detect PCI.
- An `unknown` run has no contrast, so it is never eligible and never starts post-PCI.
- A `not_coronary` run never carries a coronary `main_structure`: when the model's top structure is a coronary,
  `main_structure` is `Other` (`logic.NOT_CORONARY_MAIN_STRUCTURE`) and `main_structure_model` keeps the label.
- The model never predicts post-PCI. A contrast run after a `device` run of the same artery gets `POST_PCI`.

## Requests

Send all multi-frame XA runs of the study in one request, before any selection. Each run needs a complete
SeriesTime. Runs that share a SeriesTime are ordered by AcquisitionTime, then ContentTime, when every one of
them has a distinct value. When PCI timing stays tied, the request fails, unless it carries
`additionalMetadata.ambiguousTimingStatus = "undetermined"`; every row then has `status: "undetermined"`.

A run that cannot be read or classified fails the whole request, unless the request carries
`additionalMetadata.runErrors = "entries"`. The good runs then keep their results, and the bad run gets an entry with
`status: "error"`, a code in `error` and null class fields; it is never given a default class. Such a response also
has `incomplete: true` and `error_count`. **Do not conclude from an incomplete response that a run is diagnostic**:
the missing run may be the one that started PCI. Do not cache it as a complete classification. Even with the option,
the request fails when every run is bad, when two inputs share a SOP Instance UID, when PCI timing is ambiguous (see
above), or when the model or host (memory, disk, video encoder) fails.
A request without any image gets HTTP 400.

For diagnostic selection, require `status = diagnostic`, a left or right coronary `main_structure`,
`contrast_agent = yes` and `stent_presence = absent`, and select SOP instances, not series.

## Preprocessing

8-bit grayscale (above 8 bits: min-max of the whole video, as in training, not the percentile window other
models use), the MJPG AVI encoding of the training videos, 16 frames spread over the run, full frame resized to
224 x 224, bfloat16 on GPU, one video per forward. The MJPG step matters because
the model never saw DICOM pixels. Its output depends on the OpenCV release, so re-check the parity with archived
videos before changing `opencv-python-headless`.

## Weights and builds

`download_model.py` accepts only the checkpoint with SHA-256
`5ecd602def41f56b4a169602f2af9584a1587816035b52db3adc77431ade6408`, from the gated Hugging Face repository
(`--token-file`, official `Dockerfile`) or from a file (`--local-file`, `Dockerfile.local`).
`data/weights_provenance.json` records where the checkpoint and the vendored code come from.

The weights are in the private gated repository `heartwise/deepcoro_jepa_procedure_view` at commit `2c3150adaa5574812554b27800c141d5299e3a67`.

Local build (development only, never published), from this directory:

```bash
docker build -f Dockerfile.local --build-context weights=<directory holding best.pt> \
  --build-arg PACS_AI_SOURCE_REVISION=$(git rev-parse HEAD) \
  -t pacs-ai-procedure-view:2.0.1-local .
```

`compose.local.yml` runs such a build on one GPU; set `CLASSIFIER_LOCAL_IMAGE`, `CLASSIFIER_SOURCE_REVISION`,
`CLASSIFIER_WEIGHTS_DIR` and `CLASSIFIER_GPU_UUID`. Do not run it over a container that PACS-AI manages.

A consumer that pins the classifier (cardio-agent `JEPA_DIAGNOSTIC_SELECTION_SETTINGS`) must update the version,
image, source commit, weights hash and class-mapping hash together.

## License

Copyright (c) 2024-2026 HeartWise-AI. The code of this folder and the model weights are licensed under
[CC BY-NC 4.0](../../../LICENSES/CC-BY-NC-4.0.txt): non-commercial use with attribution. Commercial use requires written
permission from HeartWise-AI. How to attribute, earlier versions and third-party parts: [NOTICE.md](../../../NOTICE.md).

`models/echojepa_vit.py` is EchoJEPA code (Meta Platforms, Inc.) and stays under the MIT License in
[models/ECHOJEPA_LICENSE](models/ECHOJEPA_LICENSE).
