# Response contract, version 2.0.0

For services that read this classifier's responses. Tests: `tests/test_diagnostic_contract.py`. Schema: `openapi.json`.
The endpoint, the request and `modelId` are the same as in 1.0.5.

## `data.predictions[]`: existing fields (same names, types and label strings as 1.0.5)

| Field | Type | Values |
|---|---|---|
| `sop_instance_uid`, `series_instance_uid`, `dicom_name` (= series UID) | string | unchanged |
| `series_time` | string `HH:MM:SS[.ffffff]` | unchanged |
| `chronology_time`, `chronology_source` | string, only when SeriesTime is shared | `AcquisitionTime` / `ContentTime` |
| `main_structure` | string | `Left Coronary`, `Right Coronary`, `Other`, `Graft`, `Catheter`, `Femoral`, `LV`, `TAVR`, `Aorta`, `Radial`, `TEE probe`, `Pigtail` |
| `contrast_agent` | string | `yes`, `no` |
| `stent_presence` | string | `present`, `absent`; now `present` if and only if `phase` is `device` |
| `dominance` | string | `right_dominant`, `left_dominant` |
| `dominance_left_probability` | number 0-1 | >= 0.5 if and only if `left_dominant` |
| `status` | string | `diagnostic`, `PCI`, `POST_PCI`; `undetermined` on request only (all rows or none) |
| `status_reason` | string, only with `undetermined` | `ambiguous_acquisition_order` |

## New fields (on every classified video of every response)

| Field | Type | Values |
|---|---|---|
| `phase` | string | `diagnostic`, `device`, `not_coronary`, `unknown` |
| `phase_probabilities` | object | `{"diagnostic": p, "device": p, "not_coronary": p}`, softmax, 6 decimals, sum 1 |
| `projection` | string | `AP`, `AP Caudal`, `AP Cranial`, `LAO Caudal`, `LAO Cranial`, `LAO Lateral`, `LAO Straight`, `Other`, `RAO Caudal`, `RAO Cranial`, `RAO Lateral`, `RAO Straight` |
| `projection_angles` | object | `{"primary": degrees -180..180, "secondary": degrees -90..90}`, estimated from the image, not the DICOM tag. Omitted if the estimate is outside the range |
| `stent_probability` | number 0-1 | the `stent_soft` head; fires on old stents, never use it to start PCI |
| `main_structure_model` | string | the model's own top structure, same 12 strings as `main_structure` |

## Invariants (guaranteed in `logic.video_labels` / `utils/phase_rule.py`, covered by tests)

- `phase` = `device` if and only if `stent_presence` = `present`.
- `phase` = `unknown` implies `contrast_agent` = `no`. Its `status` is `diagnostic`, as for every no-contrast run in 1.0.5: eligibility must keep requiring contrast.
- `phase` is on every classified video. It is null only in an error entry (next section).
- Only a `device` run starts `POST_PCI`, on its own artery; it may have `contrast_agent` = `no`. `POST_PCI` comes only from run order.
- `phase` = `not_coronary` never has a coronary `main_structure`. When the model's top structure is a coronary but P(not coronary) >= 0.5
  (0.5%, 44 of 8,503 coronary-labelled test-split runs), `main_structure` is `Other` and `main_structure_model` keeps the model's label.
  A `not_coronary` run can have contrast.
- The container does not apply the `isolated-stent-call-v1` correction of cardio-agent, which must keep applying it.

## Runs in error (new in 2.0.0, on request only)

Request flag: `additionalMetadata.runErrors = "entries"` (any other value, or no flag, is ignored). Support is advertised by
`preprocessingContract.runErrors` = `entries-on-request`. It can be combined with `ambiguousTimingStatus` = `undetermined`.

- **Without the flag**: one bad run fails the whole request, as in 1.0.5. No consumer receives a partial answer without asking.
- **With the flag, every run good**: the response is the same as without it, no key added.
- **With the flag, at least one run good and at least one bad**: HTTP 200 with:

| Field | Type | Value |
|---|---|---|
| `data.incomplete` | boolean | `true`. Absent from a complete response, never `false` |
| `data.error_count` | integer | number of error entries. Absent from a complete response |
| `data.predictions[]` | array | one entry per input run: good runs in acquisition order (as today), then error entries in request order |

Error entry:

| Field | Type | Value |
|---|---|---|
| `status` | string | `error` |
| `error` | string | `invalid_dicom`, `missing_series_time`, `not_multi_frame`, `unreadable_pixels`, `invalid_output` |
| `error_message` | string | fixed text for the code, the same for every run: never a file path, UID, patient or study identifier (unit-tested) |
| `input_index` | integer | 0-based position of the run in the request (`seriesInstanceImages` series in order, then their images) |
| `sop_instance_uid`, `series_instance_uid`, `dicom_name` | string or null | null only for `invalid_dicom` |
| `series_time` | string or null | null for `invalid_dicom` and `missing_series_time` |
| all class fields | null | `main_structure`, `main_structure_model`, `contrast_agent`, `stent_presence`, `stent_probability`, `dominance`, `dominance_left_probability`, `phase`, `phase_probabilities`, `projection`, `projection_angles` |

Error entries are at the end, not in the middle, because `predictions` is in acquisition order, not in request order, and a run
without a time has no place in it. `input_index` gives the position in the request.

**Requirement for any consumer that sets the flag.** When `data.incomplete` is `true` (or any entry has `status` = `error`), do not decide that a run is
diagnostic and do not run a diagnostic-only selection. `status` of the good runs is computed without the missing run. If that run
started PCI, later post-PCI runs come back as `diagnostic`. Refuse the study, or ask the user, as for a failed classification.
Do not store an incomplete response in the classification cache as a complete one.

A run in error has no effect on the chronology of the other runs.

Even with the flag, the whole request fails when every run is bad, when two inputs share a SOP Instance UID, when PCI timing is tied
(unless `undetermined` was asked for), or when the model, GPU, memory, disk or video encoder fails.
A request without any image gets HTTP 400. A request that arrives while the idle process restarts gets HTTP 503 or 502: send it again.

## `preprocessingContract` in `/inference/model-info`

| Key | 2.0.0 | 1.0.5 |
|---|---|---|
| `schemaVersion` | `angiogram-procedure-view-sop-v1` | same |
| `weightsSha256` | `5ecd602def41f56b4a169602f2af9584a1587816035b52db3adc77431ade6408` | `8c16997b...c65b` |
| `classMappingSha256` | `dcf068d7203abeed43e27f7a4082130f90923113bb8ab253de38340caa749e4d` | `840654f7...4767` |
| `sourceRevision` | 40-character commit of the published image | `8d2181f8...` |
| `forwardBatchSize` | 1 | same |
| `procedureStatusScope` | `full_request` | same |
| `chronologyTime` | `series-time-ties-by-acquisition-time-v1` | same |
| `ambiguousTimingStatus` | `undetermined-on-request` | same |
| `identityFields` | `series_instance_uid`, `sop_instance_uid` | same |
| `runErrors` (new) | `entries-on-request` | absent |
| `phaseRule` (new) | `{"notCoronaryThreshold": 0.5, "deviceThresholdContrast": 0.1878, "deviceThresholdNoContrast": 0.9967}` | absent |
| `inputPreprocessing` (new) | `minmax8-mjpg-avi-gray-uniform16-full-frame-bilinear224-v1` | absent |
