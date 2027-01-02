# DeepCORO-JEPA

**Research use only.**

DeepCORO-JEPA (earlier working name: DeepCORO-Integrated) is one EchoJEPA ViT-L video encoder that segments the coronary tree itself. It reads a diagnostic
angiography study end to end:

- % diameter stenosis, P(significant lesion) and a yes/no flag for **18 coronary segments** (17 supported in v15:
  the posterior left ventricular branch, `lvp`, had no training target and is returned for compatibility only);
- **LAD FFR / iFR**: value, P(abnormal) and a yes/no call, from v12 on;
- **calcification / thrombus / chronic total occlusion (CTO)**: a probability and a yes/no flag per segment, from
  v13 on;
- **study-level lesion probabilities** (any segment; no yes/no call) and the model's own **coronary dominance**
  estimate, from v15 on;
- **100% occlusion** per segment, shown "100% (occluded) - CTO / acute/other" on the 12 epicardial segments, a
  **possible stent** annotation, the **FFR/iFR measurement region** and a **side check** (segments of a coronary side
  without a run are not assessed), from v19 (container 2.2.0) on.

Segmentation is not a separate step: nothing has to be computed before the model is called. The same forward pass
predicts the masks, cuts the crops and reads them.

The encoder runs **at most twice per study**:

1. Full runs at 224 px, from which the model predicts its own 26-class SYNTAX masks.
2. Up to 4 tracked 320 px crops per segment.

`measured_forward` counts the encoder calls and fails if there are more than two.

| Container version | Model | Hugging Face revision | Training run (Weights & Biases, `mhi_ai/deepcoro-segmentation`) |
|---|---|---|---|
| **2.3.1** (this one) | **v26** | same revision as 2.3.0 | release run [`r3nr35vg`](https://wandb.ai/mhi_ai/deepcoro-segmentation/runs/r3nr35vg) |
| 2.3.0 | v26 | `heartwise/DeepCORO_JEPA@d06e888` (branch `v26`, tag `v26.1`) | release run [`r3nr35vg`](https://wandb.ai/mhi_ai/deepcoro-segmentation/runs/r3nr35vg) (an average of trained models) |
| 2.2.14 | v19 (point release v19.2) | same revision as 2.2.0 | [`78768630`](https://wandb.ai/mhi_ai/deepcoro-segmentation/runs/78768630) |
| 2.2.4 to 2.2.13 | v19 (point release v19.2) | same revision as 2.2.0 | [`78768630`](https://wandb.ai/mhi_ai/deepcoro-segmentation/runs/78768630) |
| 2.2.3 | v19 (point release v19.2) | same revision as 2.2.0 | [`78768630`](https://wandb.ai/mhi_ai/deepcoro-segmentation/runs/78768630) |
| 2.2.2 | v19 (point release v19.2) | same revision as 2.2.0 | [`78768630`](https://wandb.ai/mhi_ai/deepcoro-segmentation/runs/78768630) |
| 2.2.1 | v19 (point release v19.2) | same revision as 2.2.0 | [`78768630`](https://wandb.ai/mhi_ai/deepcoro-segmentation/runs/78768630) |
| 2.2.0 | v19 (point release v19.2) | `heartwise/DeepCORO_JEPA@6e192eb` (branch `v19`, tag `v19.2`) | [`78768630`](https://wandb.ai/mhi_ai/deepcoro-segmentation/runs/78768630) |
| 2.1.0 | v15 | `heartwise/DeepCORO_JEPA@ab6d12f` (branch `v15`, tag `v15.1`) | [`2563ce01`](https://wandb.ai/mhi_ai/deepcoro-segmentation/runs/2563ce01) |
| 2.0.0 | v15 | same revision | same run |
| 1.4.1 | v13 | `heartwise/DeepCORO_JEPA@8144d01` (branch `v13`, tag `v13.1`) | [`400d0a77`](https://wandb.ai/mhi_ai/deepcoro-segmentation/runs/400d0a77) |
| 1.4.0 | v13 | same revision | same run |
| 1.3.0 | v13 | same revision | same run |
| 1.2.0 | v13 | same revision | same run |
| 1.1.2 | v13 | same revision | same run |
| 1.1.1 | v13 | same revision | same run |
| 1.1.0 | v13 | same revision | same run |
| 1.0.0 | v12 | `heartwise/DeepCORO_JEPA@49c8ddf` (branch `main`) | `7983f98e` |

The served weights are the ones exported from the checkpoint of that training run; `data/model_facts.json`
(`Summary.Training_run`) and `model_config.json` of the Hugging Face revision carry the same link.

**What 2.3.1 changes against 2.3.0:** same model, weights, thresholds, display and rules; every output number is the same.

- **Report.** The compact report quotes the FFR/iFR test AUROC of the model that made the result (v26: 0.68). 2.3.0 also printed 0.71, the value of v19.
- **GPU memory.** Encoder Linear and Conv weights stored in bfloat16, 16 clips per encoder block, `expandable_segments`, and at most
  11,000 MiB reserved by PyTorch (`logic.limit_gpu_cache`). Whole process (`nvidia-smi`, development server, three exams of 12 runs): 11,446 MiB
  against 22,226 MiB with this image's packages (PyTorch 2.11.0+cu128). Checked bit for bit against 2.3.0 on the same GPU: 200 diagnostic and 50 post-PCI validation studies, 42,500 numbers, 0 different
  (PyTorch 2.14); 60 diagnostic studies again with PyTorch 2.11.0+cu128, 10,200 numbers, 0 different.
- A first attempt that also ran the mask decoders one run at a time changed the shown stenosis by more than 10 points in 0.24% of segments
  (limit set before: 0.1%). It was rejected.
- The report text changes, so 2.3.1 does not declare `provenance.sameOutputsAs`.

**What 2.3.0 changes against 2.2.14:** it serves **model v26** (weights SHA-256 `8e7ffaf6…2a05`, release dossier `DeepCoro_Integrated/v26/`
on the model NAS) instead of v19. The request, the keys of the result, the rules of the report and the final reading (fr9) are unchanged.

- **Model.** The equal-weight average of three trained models (v16, v17, v19.2): one set of weights, at most two encoder passes. It carries two
  mask decoders on the same encoder (`model_config.json` `mask_decoder_views: true`). `mask_decoder` (trained on 9,590 images) places the crops and
  weights them; `mask_decoder_views` (that of the averaged model) weights the full views and gives the mask sizes the occluded head was trained with.
  Weights without `mask_decoder_views.*` load and run as before; the loader refuses weights and `model_config.json` that disagree.
- **Test** (2,148 studies, 2,048 patients, read once, pre-registered rule met; v26 against v19 on the same studies): macro AUROC 0.911 against 0.900
  (+0.010 [0.006, 0.015]); mean r 0.560 against 0.548 (+0.012 [0.003, 0.021]); LAD FFR/iFR AUROC 0.682 against 0.666 (+0.016 [−0.017, 0.050]);
  CTO AUPRC 0.177 against 0.165 and thrombus 0.385 against 0.374 (not significant); calcification 0.207 against 0.194 (+0.013 [0.002, 0.026]).
- **Thresholds**, all fitted on the 4,647 validation studies: FFR/iFR 0.5111 / 0.622, calcification 0.3415, CTO 0.1588,
  dominance 0.0996, possible stent 0.0753; significant flag per segment in `thresholds.json` of the Hugging Face revision.
- **100% (occluded)** from P(occluded) > **0.45** (0.50 with v19) and **thrombus** from **0.25** (0.40 with v19), chosen by the principal investigator
  on validation (2026-12-29). Occluded: sensitivity 0.31, PPV 0.50, a false display in 5.7% of studies (v19: 0.27, 0.61, 3.2%). Thrombus:
  sensitivity 0.26, PPV 0.24, a false flag in 3.0% of studies (v19: 0.21, 0.25, 2.4%).
- **Display.** cal2 refitted (11 / 23 / 36 / 49); severe display thresholds `ppv50-2` (prox_rca 0.131, mid_rca 0.229, dist_rca 0.220, pda 0.309, posterolateral 0.412, left_main 0.119, prox_lad 0.178, mid_lad 0.185, dist_lad 0.428, D1 0.590, prox_lcx 0.202, mid_lcx 0.307, om2 0.590; still none for D2, distal LCx, OM1 and
  ramus); chance calibration `cir2`. The v19 files are kept as `data/*_v19.json`: a stored v19 result is drawn with its own mapping, chances, figures and texts.
- **Parity.** `models/deepcoro_model` with the released `model.safetensors` gives the outputs of the research code exactly (largest difference 0.0,
  112 outputs) on all 4,647 validation studies, from the training AVI files.
- **Example.** `docs/examples/` holds invented network outputs passed through this container's `postprocess`, thresholds, display,
  diagnosis and report code: no patient, no study. The 2.2.14 example is kept in `tests/fixtures/` as a stored v19 result and is drawn
  byte for byte as 2.2.14 drew it.
- **DICOM path.** 10 validation studies written as DICOM from the training AVI files (so compressed twice) went through `load_model` and
  JSON- and HTML-mode predict of this code with the released files: two encoder passes, reports drawn, largest difference 0.05 on a
  probability and 3.6 points on a stenosis estimate, 4 of 170 stenosis calls changed; peak GPU memory 11.3 GB (9 runs).
- **Not done before the merge:** no image was built, so no original DICOM went through the built image.
- The outputs change, so 2.3.0 does not declare `provenance.sameOutputsAs`.

**What 2.2.14 changes against 2.2.13:** words only (owner's decision, 2026-12-28). A lesion the model flags but shows below 70% (left
main 45%) reads like any other lesion, by the word of its % and its %. The words that followed it are gone (final reading rules fr9):

| Place | 2.2.13 | 2.2.14 |
|---|---|---|
| Final reading | mid LCx mild to moderate ~40% (flagged by the model, to verify) · Cx moyenne légère à modérée ~40 % (signalée par le modèle, à vérifier) | mid LCx mild to moderate ~40% · Cx moyenne légère à modérée ~40 % |
| Schema legend | Flagged by the model, to verify: shown below 70% (left main 45%) · Signalée par le modèle, à vérifier : … | Dashed outline: stenosis flagged but shown below 70% (left main 45%) · Contour en tirets : sténose signalée mais affichée sous 70 % (tronc commun 45 %) |
| Hover text of a schema label | shown 47%, mild to moderate (flagged by the model, to verify); … (flagged, shown below 70%; chance ≥70%: 22%) | shown 47% (Mild to moderate); … (stenosis flagged, shown below 70%; chance ≥70%: 22%) · … (sténose signalée, affichée sous 70 % ; probabilité ≥70 % : 22 %) |
| Hover text of a table row; "Flagged" · "Signalée" chip | starts with the word and the flag; chip | starts with the model estimate, like the other rows; no chip |
| Segment detail | Mild to moderate (flagged by the model, to verify) · chance ≥70%: 22% | Mild to moderate · chance ≥70%: 22% |
| Method details | keeps the word of its % and reads "flagged by the model, to verify" | keeps the word of its % · garde le mot de son % |
| Diagnosis | Flagged by the model, to verify (shown below 70%, left main 45%): Mid LCx (mild to moderate, 47%, …) | Stenosis flagged but shown below 70% (left main 45%): Mid LCx (mild to moderate, 47%, …) |

- **Kept:** the stored fields (`significant`, `prob_significant`, `display_state` `possible`, `display_severity`, percentages, thresholds), the
  colours and the dashed outline. Such a lesion is still named below 30%. `tests/test_no_flag_words.py` compares every field that is not a
  text with what 2.2.13 wrote for the same outputs, and looks for the words in every text and page.
- Branches with the same word, % and findings share a phrase, flagged or not: "D1, D2 mild to moderate ~40%". With the ramus
  the French is masculine plural: "OM1, ramus légers à modérés ~40 %" (feminine up to fr8).
- The diagnosis, in English only, lists the flagged segments, not every segment below 70%.
- **Stored results:** one stored by 2.2.11, 2.2.12 or 2.2.13 (fr7, fr8) is checked against its own text, which is not changed, and its
  page is drawn with the words of fr9; the method details say "fr9; stored as fr8". Its stored diagnosis and reading, and what
  api-pacs, the chat or a saved PDF print from them, keep the old words. Earlier results render byte for byte as before.
- **Deploy order:** first the viewer, study-service and the chat that read the rules fr9, then this container. A reader that does not
  know fr9 can show the study as not assessed. Nothing in this repository enforces the order.
- A 2.2.13 container answers 422 to a result stored by 2.2.14 (unknown rules fr9): after a rollback, run those studies again.
- The diagnosis text changes, so 2.2.14 does not declare `provenance.sameOutputsAs`.

**What 2.2.13 changes against 2.2.12:** corrections after a review of 2.2.12. The JSON result is the one 2.2.12 writes, byte for byte
(rules fr8, same texts), so a result stored by either version opens in both, and one stored by 2.2.12 is redrawn with these corrections.

| Place | 2.2.12 | 2.2.13 |
|---|---|---|
| French hover texts | affiché 47 %, légère à modérée (…) · affiché normal (Normal) | sténose affichée 47 %, légère à modérée (…) · aucune sténose affichée (Normal) |
| French words for an occlusion | Occlus · 100 % (occlus) | Occluse · 100 % (occluse) |
| Method details, next to the final reading rules | is marked as flagged, to verify | keeps its word, followed by "flagged by the model, to verify" · garde son mot, suivi de « signalée par le modèle, à vérifier » |
| Schema, occluded left main | its label could cover the start of the label of the proximal LAD | the labels are apart |
| Schema, occluded distal RCA (right dominance) | its label covered the start of the label of the posterolateral branch | the labels are apart |

- **A flagged segment without a shown %** (this model never stores one; DeepCoro_CLIP generic, which uses the same drawing, does): the
  hover text of its "–" in the segment detail starts with the flag, and the label "Tronc commun · signalée" is clear of the next one.
- **Model facts:** the drawing served now and the one kept for results without a final reading are described apart.
- **Container log** (`utils/private_log.py`, which covers the whole process): an error is logged by its type and place, without its text,
  which could repeat a DICOM value. The same holds for a warning, every log record except the constant messages of uvicorn, and an
  error nothing caught. The access log of uvicorn has the method, the known route and the status; nginx logs no request. The tests
  (`tests/test_private_logs.py`, `../tests/private_log_suite.py`) run every path with invented identifiers, also in a served process,
  and look for them in the output.
- **Error answers** carry a fixed message, the type of the error and an `errorCode`, never the text of the error or a part of the
  request: `PROCESSING_ERROR`, `MODEL_ERROR`, `UNSUPPORTED_OUTPUT_MODE` (the mode asked for is no longer repeated) and, for a request
  of another shape, 422 `INVALID_REQUEST` instead of the default answer, which repeats the values sent. An exception outside
  the prediction (middleware, dependency, body) gets the same 500. An `AttributeError` of the code is a `PROCESSING_ERROR`, no longer a 501. `/inference/render-report`
  names the first bad field, never a key it does not know.
- `models/deepcoro_model/integrated_study.py` (offline) prints its progress without the study UID; a video that is missing or
  unreadable is reported without its path, and OpenCV and FFmpeg, which print it, are silenced.
- Results stored by 2.2.11 (fr7) and earlier render byte for byte as before. No `provenance.sameOutputsAs`: the log lines are inside
  functions of `logic.py` that use the network, which the release check does not accept as unchanged.

**What 2.2.12 changes against 2.2.11:** words only (owner's rule, 2026-12-24). A lesion the model flags but shows below 70% (left
main 45%) was read "mild to moderate ~45% (flagged by the model, to verify)" in the final reading, and still called "possible
significant lesion" elsewhere. Final reading rules fr8 write the same reading as fr7 and use its words everywhere:

| Place | 2.2.11 | 2.2.12 |
|---|---|---|
| Schema legend | Possible significant lesion: flagged, shown below 70% (left main 45%) · Lésion significative possible : signalée, affichée sous 70 % (tronc commun 45 %) | Flagged by the model, to verify: shown below 70% (left main 45%) · Signalée par le modèle, à vérifier. Only the French page (`?language=fr`) adds the limits in French: affichée sous 70 % (tronc commun 45 %) |
| Hover text of a schema label | shown 47% (Mild to moderate); … (flagged but shown below 70%: possible significant lesion; chance ≥70%: 22%) | shown 47%, mild to moderate (flagged by the model, to verify); … (flagged, shown below 70%; chance ≥70%: 22%) |
| Hover text of a table row or of the % in the segment detail | the category alone, or none | starts with "Mild to moderate (flagged by the model, to verify)" |
| Segment detail | Possible significant lesion · chance ≥70%: 22% | Mild to moderate (flagged by the model, to verify) · chance ≥70%: 22% |
| Method details | The significant flag …; is a possible significant lesion | The model flag (output significant) …; keeps the word of its % and reads "flagged by the model, to verify" |
| Diagnosis | Possible significant lesion (flagged, shown below 70%, left main 45%): Mid LCx (47%, …) | Flagged by the model, to verify (shown below 70%, left main 45%): Mid LCx (mild to moderate, 47%, …) |

- **French gender:** in the final reading the words agree with the segment, the subject of the sentence ("tronc commun léger ~25 %
  (signalé par le modèle, à vérifier)"). Everywhere else the words for the severity, the flag, what is shown and an occlusion qualify
  the stenosis and are feminine for every segment, left main and ramus included ("Légère (signalée par le modèle, à vérifier)";
  "signalée, affichée sous 70 %"; 2.2.12 still had "affiché 47 %" and "Occlus", corrected in 2.2.13). The label "Normal" and the
  tags of a finding ("Calcifié") do not change.
- **Kept on purpose:** `P(significant)` · `P(significative)`, the name of the output `prob_significant` (a reported stenosis of 70% or
  more, left main 50%), and "no significant disease" / "mild disease, no significant stenosis" on a vessel without a named lesion.
- **Stored fields do not change:** `display_state` stays `possible`, and `display_severity`, percentages, probabilities, flags and the
  text of the final reading are those of 2.2.11; `final_reading.rules` is `fr8`. The diagnosis text changes, so 2.2.12 does not
  declare `provenance.sameOutputsAs`.
- Results stored by 2.2.11 (fr7) and earlier render byte for byte as before (`tests/test_flagged_wording.py`). A 2.2.11 container
  answers 422 to a result stored by 2.2.12 (unknown rules fr8): after a rollback, run those studies again.

**What 2.2.11 changes against 2.2.8:** words, drawing and the state of the left main only (owner decisions, 2026-12-24). Same
weights (same `weightsSha256`), thresholds, probabilities, flags and shown percentages. 2.2.9 and 2.2.10 were merged but never
deployed. 2.2.11 is 2.2.10 with another rule for the left main: severe from 45%, where 2.2.10 read "significant" at 50-69%.

- **One scale** (final reading rules fr7), on the exact `display_pct`:

  | `display_pct` | Word | `display_severity` | Up to 2.2.8 (not flagged) |
  |---|---|---|---|
  | 0 | normal | `normal` | the same |
  | 1-29 | mild · légère | `mild` | mild |
  | 30-49 | mild to moderate · légère à modérée | `mild_to_moderate` | moderate |
  | 50-69 | moderate · modérée | `moderate` | intermediate |
  | 70-89 | severe · sévère | `severe` | severe |
  | 90-99 | critical · critique | `critical` | critical |
  | 100, occluded | occluded · occluse | `occluded` | the same |

  **Left main:** 1-29% mild, 30-44% mild to moderate, **45-89% severe**, 90-99% critical, 100% occluded. The word "significant" is
  no longer used for it. From 45% it counts as severe everywhere: `display_severity` and `display_state` `severe`, red, listed
  as severe in the diagnosis, never with "No severe segment".
  - **The probability keeps its meaning.** `prob_significant`, `significant_threshold_pct` (50) and `p_severe_calibrated` of the
    left main still refer to a reported stenosis of 50% or more, and the report still prints "chance ≥50%".
  - **What 45-49% rests on.** The display calibration shows 50% or more only when `prob_significant` is above the severe display
    threshold, and at most 49% otherwise. So a left main shown 45-49% never passed that threshold: it reads severe by this
    rule, on the rescaled estimate alone, also when the model does not flag it. No predictive value was measured for that range.
- **The printed number never crosses a limit.** It is the nearest 10 (half up, at least 10), or the multiple of 5 below the
  next limit when the nearest 10 would reach that limit: 28% reads "~25%", 47% "~45%", 68% "~65%", 88% "~85%", 99% "~95%".
  The limits of the left main are 30, 45 and 90: 44% reads "mild to moderate ~40%", 45-54% "severe ~50%", 68% "severe ~70%", 88%
  "severe ~85%". The hover text and the segment detail give the exact %.
- **Low end, as before:** 0% reads normal; 1-9% reads "~10%"; segments below 30% that are not flagged are summed up as "mild
  disease elsewhere" and are not named.
- **A lesion the model flags but shows below 70%** (left main 45%) follows the same scale and keeps a flag: "mid LCx mild to
  moderate ~40% (flagged by the model, to verify)" · "(signalée par le modèle, à vérifier)". It read "moderate to severe" from 30%
  and "mild to moderate" below. It is always named, amber with a dashed border, with a "Flagged" chip in the table, and in
  the "Possible significant lesion" list of the diagnosis. Shown 0%, it reads "mild ~10%", never normal.
  A left main flagged at 45% or more is not in this state: it reads severe, and `significant` still says that it was flagged.
- **Colours** are those of 2.2.8: yellow (amber) for 1-69%, red for severe, critical, occluded and the left main from 45%.
  "Critical" has the red of severe and its own word. In the segment detail the % itself is grey (mild), dark yellow (mild
  to moderate), amber (moderate) or red.
- **Stored fields.** `display_severity` holds the word of every displayed segment, flagged or not; `display_state`
  `possible` is the mark of a flagged lesion. `display_pct` stays the exact %, `display_category` keeps its bins of 1.4.0
  (moderate 30-49, intermediate 50-69) for older readers.
- **Predicted FFR/iFR has its own line.** It opened the LAD line with "severe by predicted FFR …" and made it red, even
  with no severe LAD segment. The LAD line now gives the stenoses only, in words and colour, like the LCx and RCA lines.
  After the vessel lines: "Predicted physiology (LAD): predicted FFR 0.76 and iFR 0.82 abnormal (prox and mid LAD;
  probability abnormal ~70% and ~90%)" · "Physiologie prédite (IVA) : FFR prédite 0,76 et iFR prédite 0,82 anormales
  (…)".
  - The call is the one of 2.2.8: abnormal when either index is, i.e. its probability is above its threshold. The
    predicted value does not decide, so a value on the normal side of its cut-off can be called abnormal.
  - The line is also there when the result is "not abnormal", and names both indices when their calls disagree. No line
    without FFR/iFR outputs or without a left run.
  - **The headline follows the angiographic reading.** Abnormal physiology with no severe segment still reads "No severe
    segment"; its line is amber, never red, and no segment, vessel line or colour changes. The marks on the
    LAD are amber too (owner decision, 2026-12-24), because red means severe or occluded: the halo, its tag and its legend
    on the schema, the region chip and the two rows in the segment detail. Results stored with earlier rules keep them red
    (`PHYSIOLOGY_AMBER_RULES` in `report_compact.py`).
  - The call is said once: the diagnosis no longer adds "LAD FFR predicted normal" and the report no longer has the note
    under the segment table.
  - Stored in `final_reading.physiology`. It is not one of the `final_reading.lines`, so code that counts vessels or takes
    the worst colour does not see it. `final_reading.en` and `.fr` and the diagnosis include it.
- Results stored by 2.2.8 or earlier keep their text and render byte for byte as before
  (`tests/test_reading_bands.py`), with the FFR/iFR phrase on the LAD line. The stored text of new
  results differs from 2.2.8, so 2.2.11 does not declare `provenance.sameOutputsAs`.
- Results with the rules of 2.2.9 (fr5) and 2.2.10 (fr6) are refused, as those of fr4 are: neither was deployed, so none is
  stored. `display_severity` without a `final_reading` is refused too, since nothing says which rules it follows.
- **Rollback to 2.2.8.** 2.2.8 does not know rules fr7: its `/inference/render-report` answers 422 `INVALID_RESULT` to a
  result stored by 2.2.11, so the viewer cannot draw that report. The stored result is not changed or lost, and its text can
  still be read. Nothing has to be migrated: run those studies again with 2.2.8 if their report is needed, or go back to
  2.2.11, which draws the results of both. Results stored by 2.2.8 or earlier are not affected.

**What 2.2.4 changes against 2.2.3:** display and wording only (asked for by the principal investigator, 2026-11-30:
"way too much text and data"). Same weights, thresholds, probabilities, flags, shown percentages and states.

- **Final reading · Lecture finale** at the top of the report and in `predictions.final_reading` (`rules` fr1,
  `lines`, `en`, `fr`), so the chat can quote it. One line per vessel, written like a cath report line by fixed rules
  in `final_reading.py` (no language model): left main; LAD with D1, D2; LCx with OM1, OM2, ramus; RCA with PDA and PL
  (on the LCx line when the study is left dominant); then the dominance. The shown % is rounded to the nearest 10:
  occluded (CTO), critical ≥90%, severe 70-89% (left main 50-69%: significant), possible significant lesion as
  "moderate to severe" (≥30%) or "mild to moderate" (<30%), unflagged 30-49% moderate, 50-69% intermediate;
  unflagged segments below 30% become "mild disease elsewhere"; a quiet vessel reads "no significant disease".
  Calcification and thrombus flags are added in brackets. No probability and no chance ≥70% in this box.
  D2 exam style: "LCx: prox LCx moderate to severe ~40%, then mid LCx occluded (CTO, calcified), then dist LCx mild to
  moderate ~20%; OM2 mild to moderate ~20%."
- **Severity colours** on the schema labels and in the new table (segment, %, category): green = shown 0%, not
  flagged; yellow = 1-69%, the possible significant lesion with a dashed outline; red = ≥70% (left main ≥50%) or
  occluded; grey = side not imaged. Schema labels show the segment, its % and lesion tags only.
- **Less text.** Probabilities, thresholds, display rules, the per-segment P table, LAD FFR/iFR detail, performance
  and method sit in one collapsed "Method details · Détails de la méthode" section; hover text keeps P, threshold and
  chance. Attention crops are kept. Shorter diagnosis and recommendations.
- `models/config.json` `Display.final_reading` (on; needs the 2.2.3 states). `/inference/render-report` checks that a
  stored `final_reading` equals the reading rebuilt from the stored fields. Results stored before 2.2.4 render byte for
  byte as before (`tests/fixtures/stored_v19_2.2.3_*`).

**What 2.2.3 changes against 2.2.2:** display only (approved by the principal investigator, 2026-11-30). Same weights,
thresholds, probabilities, flags and shown percentages (cal2). In 2.2.2 a segment flagged significant
(`prob_significant` above its balanced threshold) was drawn as a blue "flagged" box while showing, say, 40%, which
reads as "severe but 40%". The flag has PPV 0.26 on validation (21,624 flags, 70% with a report stenosis below 50%), so
the % is **not** raised; the drawing says what the flag means instead.

- **Three states** on the schema, in the segment table and in the summary (`models/config.json`
  `Display.possible_state`, **on**; needs cal2):
  - **Severe · Sévère** (blue, the former flagged style): shown ≥70% (left main ≥50%), i.e. above the segment's severe
    display threshold, or shown 100% (occluded). On validation the severe display threshold is below the significant
    threshold for the proximal RCA and the mid LAD, so 55 of 7,391 segments shown ≥70% there were not flagged; they
    are drawn severe too (their % says ≥70%).
  - **Possible significant lesion · Lésion significative possible** (amber outline): flagged but shown below 70%
    (left main 50%). The segment keeps its % and shows **"chance ≥70%: NN% · probabilité ≥70 % : NN %"** ("≥50%" for
    the left main). D2, OM1, distal LCx and ramus have no severe display threshold and are never shown ≥70%: when
    flagged they are always "possible" with their chance; that is their answer, nothing is rescaled.
  - **Not flagged · Non signalé** (grey), as before.
- **Summary**: "Significant stenosis flagged" becomes two cards, "Severe · Sévère" and "Possible significant lesion ·
  Lésion significative possible" (with each segment's chance). The diagnosis text is split the same way. Legend in
  English and French.
- **The chance** (`p_severe_calibrated`) is the probability that the report stenosis is ≥70% (left main ≥50%) at the
  segment's `prob_significant`, calibrated per segment on the v19 validation export
  (`/mnt/data1/models/DeepCORO_JEPA/v19/exports/v19e2_val_segment_predictions_with_probs.parquet`, 4,647 segments with
  a reference per segment, posterior LV branch excluded; no test data) and shipped as
  `data/severe_chance_calibration.json` (version `cir1`, knots with provenance; scripts in `docs/calibration/`).
  - **Method: centred isotonic regression** (Oron and Flournoy 2017): pool-adjacent-violators isotonic regression,
    blocks of fewer than 50 segments merged into the neighbour of closest rate, then linear interpolation between the
    block centres (11 to 25 knots per segment), constant outside. Compared, with the error cross-fitted on a patient
    split (two folds by SHA-256 of the anonymised patient id, the split of the severe display thresholds): plain
    isotonic regression is as well calibrated on average (mean error 0.0074) but steppy (the proximal LCx jumps from
    26% to 33% across one block edge near P 0.25); Platt scaling on logit(P) is smooth but its two parameters miss
    the shape (proximal LAD at P 0.137: 17% against an observed ~23%; error on flagged proximal LAD and LCx 0.040 and
    0.041 against 0.017 and 0.010); 10 quantile bins are coarser (error on flagged segments 0.033 against 0.021). The
    50-segment minimum removed an over-confident tail of the unmerged fit (37 'possible' segments with a
    cross-fitted chance ≥50%: mean 68%, observed 35%) and gave the lowest mean error (all segments 0.0060,
    'possible' segments 0.0268).
  - **Anchors** (full fit): proximal LAD P 0.137 → 20%, proximal LCx P 0.248 → 27%, mid LAD P 0.758 → 78%.
  - **Cross-fitted calibration** (expected calibration error, 10 equal-count bins over all segments, 5 bins over the
    segments that would be shown "possible"; mean cross-fitted chance and observed rate in that group):

| Segment | Positives / 4,647 | Shown possible | Error, all (2 folds / 5 folds) | Error, possible | Mean chance / observed, possible |
    |---|---|---|---|---|---|
    | Proximal RCA | 750 | 0 | 0.0038 / 0.0046 | – | – |
    | Mid RCA | 669 | 206 | 0.0051 / 0.0059 | 0.050 | 18% / 20% |
    | Distal RCA | 285 | 651 | 0.0068 / 0.0064 | 0.029 | 11% / 12% |
    | PDA | 268 | 1013 | 0.0057 / 0.0036 | 0.015 | 12% / 12% |
    | Posterolateral | 153 | 914 | 0.0040 / 0.0028 | 0.022 | 9% / 9% |
    | Left main | 325 | 464 | 0.0033 / 0.0032 | 0.046 | 13% / 13% |
    | Proximal LAD | 733 | 278 | 0.0078 / 0.0065 | 0.060 | 24% / 26% |
    | Mid LAD | 966 | 0 | 0.0147 / 0.0060 | – | – |
    | Distal LAD | 169 | 635 | 0.0022 / 0.0042 | 0.035 | 12% / 12% |
    | D1 | 537 | 1363 | 0.0104 / 0.0059 | 0.022 | 22% / 23% |
    | D2 | 291 | 1671 | 0.0055 / 0.0059 | 0.009 | 12% / 12% |
    | Proximal LCx | 547 | 524 | 0.0048 / 0.0043 | 0.016 | 22% / 23% |
    | Mid LCx | 340 | 982 | 0.0063 / 0.0039 | 0.037 | 15% / 16% |
    | Distal LCx | 93 | 1255 | 0.0031 / 0.0041 | 0.006 | 5% / 6% |
    | OM1 | 263 | 1415 | 0.0065 / 0.0045 | 0.020 | 15% / 15% |
    | OM2 | 329 | 1340 | 0.0060 / 0.0079 | 0.024 | 15% / 14% |
    | Ramus | 178 | 1577 | 0.0053 / 0.0036 | 0.011 | 8% / 9% |

    Pooled over the "possible" segments (14,288 on validation): chance 0-10% observed 8% (mean chance 6%), 10-20%
    observed 15% (14%), 20-30% observed 23% (24%), 30-40% observed 32% (33%), 40-50% observed 32% (44%, 103
    segments): the few highest chances are somewhat optimistic. A "possible" segment's chance is at most 43% (D1 at
    its severe display threshold); the proximal RCA and mid LAD have no "possible" segments (every flag there is
    shown ≥70%).
- **JSON** (new results): `severe_chance_calibration: "cir1"`, and per displayed segment `display_state` (`severe`,
  `possible`, `not_flagged`) and `p_severe_calibrated` (4 decimals); not assessed and unsupported segments get
  neither. `/inference/render-report` checks them (`display_state` must match `display_pct`, the occluded display and
  the flag). Results stored before 2.2.3 have neither and render exactly as before (two states, "Significant
  stenosis flagged").

**What 2.2.2 changes against 2.2.1:** same weights, thresholds and, with `SideMasking.enabled` false (the shipped
setting), the same probabilities. It fixes where the report draws a segment's attention and adds side figures.
A clinician saw "Second diagonal 23%" drawn on a right coronary injection: the map was the crop with the most
attention whatever its run, and v19 reads every segment from every run. Model v19 has no side-gated checkpoint (no
v18 revision or `not_imaged` key on Hugging Face), so nothing is retrained here.

- **The map uses the segment's own side.** With `additionalMetadata.coronaryViews`, the crop drawn for a left segment
  (left main, LAD, diagonals, circumflex, marginals, ramus) is chosen among the crops of Left Coronary runs, for a
  right segment among Right Coronary runs; the PDA and posterolateral branch follow the dominance (either side
  without one); a run of unknown side may be drawn for any segment. When no crop of the segment is on a run of its
  side, the card says "No left coronary view · Aucune vue coronaire gauche" instead of showing the other side
  (`explainability[].no_side_view`). Without view labels the map is chosen as before.
- **Captions name the run.** "Series 12 · Left Coronary, frame 9 of 16" (`series_number`, `view_label`) instead of
  "Video 9". Results stored before 2.2.2 keep "Video k".
- **Share of attention on the other side.** `side_attention.<segment>.opposite_side_attention` for every segment and
  `explainability[].opposite_side_attention` on each card: the share of the segment's attention on runs of the other
  coronary side, where the vessel is not on screen. The card flags it from **50%** (most of the reading then comes
  from views that cannot show the vessel). On 373 held-out test studies with both sides imaged (v19 unmasked, view
  labels from the cohort classifier), the share has median 0.11 and 90th percentile 0.34 over the
  segment readings, and 3.3% of readings reach 50%. The reported second diagonal had 51%.
- **Not imaged.** A coronary side with no run among those read (side check of 2.2.0) is drawn in light grey on the
  schema with "Left coronary: not imaged · Coronaire gauche : non imagée", and its segments are listed
  "Not imaged · Non imagé" with no value, in the verdict, the segment detail and the diagnosis text.
- **Display calibration cal2: ≥70% only above a severe display threshold** (`models/config.json`
  `Display.severe_anchor`, **on**; approved by the principal investigator, 2026-11-29). Display only: `stenosis_pct`,
  the probabilities, `prob_threshold` and every flag are unchanged. A segment is shown **70-99%** (left main 50-99%,
  the label definitions) only when `prob_significant` is above its **severe display threshold**
  (`data/severe_display_thresholds.json`, version `ppv50-1`): 70% (50%) at the threshold, rising in logit space to
  99% at P 0.99, never below the rescaled estimate. Otherwise it keeps the rescaled estimate and its category
  (normal 0%, mild 1-29, moderate 30-49, intermediate 50-69), capped at 69% (left main 49%); a flagged segment is
  still never shown as normal. The thresholds are the option "PPV ≥ 50% where reachable" fitted on the v19
  validation export (`v19e2_val_segment_predictions_with_probs.parquet`; patient-split cross-fitted PPV 0.40-0.51,
  sensitivity 0.19-0.88 by segment, in the JSON); D2, distal LCx, OM1 and ramus have none and are never shown ≥70%.
  Why not the significant flag: on validation it flags 21,624 segments with PPV 0.26, 70% of them with a report
  stenosis below 50%, so anchoring the % on it would show "≥70%" wrongly about 3 times in 4 (D2: PPV 0.12, 0.21
  even at 98% specificity). The flag itself is unchanged and can be set on a segment shown below 70%. New results
  carry `display_calibration: "cal2"` and `severe_display_thresholds: "ppv50-1"` (checked by
  `/inference/render-report`); results stored before keep the values they were returned with and render as
  `v19-cal1`. On the stored MHI results (42 stored 2.2.1 results, 631 segment readings: 20 change category, 3.2%: 14 intermediate→severe, 4 moderate→severe, 2 severe→intermediate (OM1, no severe threshold); ≥70% shown 35 → 51; newest result per study, 30 studies: 14 of 446 change category, ≥70% shown 22 → 34. The diagonals do not change: D2 is flagged in 14 of the 30 studies and stays shown at its rescaled value, mild).
- **Optional side masking of the score** (`models/config.json` `SideMasking.enabled`, **off by default**).
  With view labels, pass-2 crops are cut only on runs of the segment's side and instances of runs of the other side
  get attention 0 before the softmax (same rule as above; a side with no run keeps the unmasked reading and is
  reported not imaged). This is an inference-time change of the v19 attention pooling, which was trained without it
  (`models/deepcoro_model/integrated_model.py` `inference_side_allowed`, `_pool_study(allowed_runs=...)`,
  `forward_study(inference_sides=...)`; the only change to the vendored v19.2 code, off unless called). With it,
  `side_attention` also gives the unmasked share and `side_masking` says whether it ran.
  Validation, masking on against off, same container code, same GPU:
  - **Held-out test split** (training AVI files and cohort view labels, `main_structure_name`; report labels; up to
    12 diagnostic left/right coronary runs per study in training order; dominance unknown, so the PDA and
    posterolateral branch read either side): 501 studies (373 with both sides, 86 left only, 42 right only; median 5 runs). Masked minus unmasked: macro AUROC (17 segments, report ≥70%, left main ≥50%) 0.8871 against 0.8892, −0.0021 (study bootstrap 95% CI −0.0047 to +0.0006); significant flags sensitivity 0.829 against 0.834, specificity 0.800 against 0.805 (103 flags gained, 72 lost); P(significant) mean |difference| 0.007 (95th percentile 0.031, largest 0.82); estimate mean |difference| 0.67 points (largest 68); shown category changed for 4.5% of segment readings; LAD P(FFR abnormal) mean |difference| 0.017 (largest 0.30).
  - **MHI production path** (DICOMs from Orthanc, the study-service view labels and dominance of the stored 2.2.1
    run; the 7 studies of the 30 with a stored 2.2.1 result whose DICOMs are still in Orthanc): the container code reproduced the stored probabilities exactly in 5 studies (2 differed by up to 0.12, inputs or GPU numerics, not investigated); masked minus unmasked over 104 segment readings: P(significant) mean |difference| 0.014 (largest 0.48), 5 shown categories and 6 significant flags changed. In the reported exam the second diagonal reads P 0.161 → 0.143 (still flagged, shown 23% → 22%), the first diagonal loses its flag (0.150 → 0.094) and the second obtuse marginal is explained instead.
  - **Decision.** **off by default.** The rule fixed before the full numbers (macro AUROC not lower with CI lower bound ≥ −0.01, flag sensitivity not lower, specificity not lower by more than 0.5 point, no segment losing more than 0.02 AUROC with ≥ 20 positives) is not met: sensitivity and specificity both drop by 0.5 point and single readings move by up to 68 points, the change v19 was never trained for. Side masking of the score needs a model trained with it (the v18 gating path); until then the score reads every run, and the report shows how much of each segment's reading came from the other side.

**What 2.2.0 changes against 2.1.0:** it serves **model v19.2** (weights SHA-256 `8af2e27a…7eed`, epoch 2 of run
`78768630`, release dossier `DeepCoro_Integrated/v19/` on the model NAS) instead of v15. Model v16 was never deployed.
**Release status: v19 did not meet its pre-registered release rule**; the principal investigator released it
(2026-11-20) on a post-hoc endpoint, occlusion detection (epicardial AUPRC 0.461 [0.413, 0.513] against 0.384 for the
v16 CTO probability). Every key of the 2.1.0 JSON is still there with the same meaning; new keys are added.

- **Model code.** `models/deepcoro_model/` is the code of the Hugging Face revision `v19.2` (`code_v19` on the NAS):
  the loader enables the occluded head from the state dict; strict load.
- **Occluded display.** `segments.<g>.occluded_prob`, `.occluded` and `.occlusion_tag`. A segment is shown
  **"100% (occluded)"** when `occluded_prob` > **0.50** (`thresholds.json` `occluded_prob.display_pi_050_epicardial`,
  chosen by the PI on validation: sensitivity 0.35, specificity 0.997, PPV 0.66; test 0.34 / 0.997 / 0.63) and the
  segment is one of the 12 epicardial segments (`Thresholds.occluded_segments`); branches never. The tag is "CTO"
  when the CTO flag is set, else "acute/other" (no separately validated threshold: weak). This takes precedence over
  the display mapping and the flagged-never-normal rule. The `stenosis_pct` of an occluded segment is a conditional
  estimate (the v19 % head is trained on segments below 99%) and is never shown in its place.
- **CTO flag.** v19's `specificity_99` threshold **0.1343** (PI, 2026-11-21: the v15 override 0.70 is dropped). In v19
  a CTO flag alone is a lesion flag and the occlusion tag; it **no longer shows 100%** (`cto_flag_shown_occluded:
  false` in the v19 mapping). v15 and v13 results keep their rule when drawn again.
- **Possible stent** (annotation only, Robert 2026-11-16): `stent_prob` (procedure head) and `possible_stent`
  (`stent_prob` > **0.0891**, 95% specificity among untreated segments on the v19 validation post-PCI rows, sensitivity
  0.44, PPV 0.49; re-derived on v19 by the DeepCoro session, `stent_guard_v19.json`). Text and report add "possible
  stent: grade may be unreliable after PCI"; no flag, threshold or shown % changes.
- **FFR/iFR region.** `lad_physiology.region` (`["prox_lad", "mid_lad"]`), `.region_label`, `.region_segments` (the
  two segments' stenosis readings; when the side check finds no left run, their `significant` is false like the
  segments'). When FFR or iFR is predicted abnormal, the diagnosis names the proximal-mid LAD and
  the report marks the two rows ("FFR/iFR region"). The region is where pressure was measured in the training labels,
  not a localisation of the culprit lesion. No culprit-segment rule (declined by the PI).
- **Side check.** Optional `additionalMetadata.coronaryViews` = `[{"sopInstanceUID", "viewLabel"}, …]` (the angiogram
  classifier's view label of each run; cardio-agent study-service sends it). If every run read is labelled "Left
  Coronary" or "Right Coronary" and one side has no run, its segments (RCA; or left main, LAD, diagonals, LCx,
  marginals, ramus; PDA and posterolateral follow the dominance: caller's, else model's) get `assessed: false` and
  `not_assessed_reason`, all flags false, no display fields, and are listed as "Not assessed" instead of being
  reported; without a left run LAD physiology is not assessed. `side_check` says what was done (`available: false`
  with a reason when labels are missing). Evidence: 26% of validation studies are single-side; unseen-side r 0.27 /
  0.22 against 0.64 / 0.50 imaged.
- **Display calibration** cal1 refitted on v19 (10.5 / 23.5 / 33.5 / 42.5, rounded down); v15 mapping kept in
  `data/stenosis_display_v15.json` for stored v15 results. Header `v19-cal1`.
- **Thresholds** from `thresholds.json` of `v19.2` (names the weights' SHA-256): FFR/iFR 0.4805 / 0.5999, calcification
  0.3809, CTO 0.1343, dominance 0.0204; thrombus keeps the fixed 0.40.
- **Parity** (this PR, container code path on the 24 locked test studies of the dossier's `deployment/parity_inputs.csv`,
  NGC torch, Blackwell GPU): probabilities within 5e-6 of `parity_v19_2_inference.csv`, 0 stenosis / occluded / CTO /
  calcification / FFR / iFR call flips, exactly 5 segments shown "100% (occluded)" in 4 studies, all tagged CTO; the 2
  thrombus differences are the 0.40 override (the dossier uses `specificity_99` 0.0609). The image build and the
  cu128 runtime are not tested here (no Docker on the host).
- `docs/examples` is one parity study's output of this code (no identifiers); the 2.1.0 example is kept as
  `tests/fixtures/stored_v15_2.1.0_*` and is drawn as 2.1.0 drew it, plus one line in the performance section: its
  CTO flag (above 0.70) is not the 0.2134 the printed v15 CTO figures were measured at (validation only at 0.70:
  sensitivity 0.10, PPV 0.33).

**What 2.1.0 changes against 2.0.0:** same weights and probabilities. The CTO flag needs `cto_prob` above **0.70**
instead of 0.2134 (`lesion_threshold_overrides` now `{"thrombus": 0.4, "cto": 0.7}`; `operating_point` reads
`"specificity_99 (thrombus: fixed 0.40, cto: fixed 0.70)"`). The model owner chose it for a higher positive predictive value after
2.0.0 drew two occlusions that the angiography reports of three MHI studies did not describe. On the v15 validation
split (78,999 readings of the 17 shown segments, 551 with a CTO in the report): at 0.70, 172 segments are flagged, 57
with a CTO in the report (PPV 0.33, sensitivity 0.10) and 107 with a CTO or a 100 % stenosis (0.62); at 0.2134, 1,017
are flagged (PPV 0.18, 0.40 counting any reported occlusion, sensitivity 0.34). The PPV plateaus near 0.33 from 0.70
upwards, so a higher threshold only loses findings. Not evaluated on the test set. Because a CTO flag draws the
segment as occluded at 100 %, fewer segments are shown occluded. Results stored by 2.0.0 keep their flags.

**What 2.0.0 changes against 1.4.1:** it serves **model v15** (weights SHA-256 `23b8255b…c54c`, exported from epoch 1
of run `2563ce01`; release dossier on the model NAS, `DeepCoro_Integrated/v15/`) instead of v13. Every key of the
1.4.1 JSON is still there with the same meaning; the values come from the new weights and thresholds.

- **Performance against v13** (held-out test, 3,194 studies, paired differences v15 minus v13): stenosis is slightly
  lower (mean r over 17 segments 0.508 against 0.521, −0.014 [−0.020, −0.008]; macro AUROC 0.877 against 0.883,
  −0.006 [−0.009, −0.002]); the LAD pressure output is not distinguishable (0.674 against 0.689, −0.015
  [−0.059, 0.030]); lesion detection is better (mean of the six lesion AUPRCs +0.034 [0.012, 0.051]; thrombus,
  macro, 0.402 against 0.304, +0.098 [0.025, 0.159]). See "Verified performance".
- **Model code.** `models/deepcoro_model/` is the code of the Hugging Face revision `v15.1`: the loader enables the
  study lesion pooler, the dominance head and the procedure head from the keys of the state dict and loads strictly.
  The v13 weights still load with it (checked on CPU: 469 keys, no pooler or dominance head).
- **Thresholds** from `thresholds.json` of the same revision (it names the weights' SHA-256): stenosis `balanced`
  per segment, FFR/iFR `balanced` (0.5936 / 0.6939), calcification 0.3631 and CTO 0.2134 (`specificity_99`),
  dominance 0.0383 (`balanced`). The thrombus flag keeps the fixed threshold **0.40** of 1.4.1
  (`lesion_threshold_overrides`). On the v15 validation split (83,646 segment readings, 200 with thrombus in the
  report) 0.40 flags 166 segments, 43 of them with thrombus (PPV 0.26, sensitivity 0.215); the `specificity_99`
  threshold 0.0648 flags 912, 79 with thrombus (PPV 0.087, sensitivity 0.395). With the v13 weights 0.40 flagged 60
  segments (PPV 0.30, sensitivity 0.09). The 0.40 threshold has not been evaluated on the test set.
- **New in `predictions`** (additions only):
  - `model_version`: `"v15"`, the model that produced the result.
  - `study_lesions.study_calcif_prob`, `.study_thrombus_prob`, `.study_cto_prob`: probability that the finding is
    present in any segment of the study. A probability only: no threshold, no yes/no call, and no performance figure
    in the release dossier.
  - `model_dominance.dominance_left_prob`, `.dominance_left_threshold` (0.0383), `.dominance_left_pred` (`true` =
    left dominant), `.operating_point`, `.label_source`: the model's own dominance estimate. Test AUROC 0.923
    [0.908, 0.937] against labels derived from another model, not expert reads.
  - `unsupported_segments`: `["lvp"]`.
- **Dominance and the schema.** The caller-supplied `additionalMetadata.coronaryDominance` contract is unchanged:
  it is returned as `predictions.coronary_dominance` and it alone decides whether the schema is drawn left or right
  dominant. Without it the schema is still drawn right dominant with "dominance not provided"; the model's estimate
  is printed next to it as text ("Model estimate: left dominant (P(left) …, threshold 0.0383; …)") and in the
  diagnosis, and never changes the drawing, because its labels are model-derived.
- **Posterior LV branch (`lvp`).** `model_config.json` lists it under `unsupported_outputs`: it had no training
  target in v15 and its values are not meaningful. `segments.lvp` keeps its numeric keys (`stenosis_pct`,
  `prob_significant`, `prob_threshold`, the three lesion probabilities) as the model writes them, gets
  `unsupported: true`, and its four flags are **always `false`**: with the validation threshold 0.0001 the raw rule
  would flag it in many studies (3 of the 24 studies of the dossier's parity check). It has no `display_pct` or
  `display_category`, and is never in the report, the diagnosis or the explanations.
- **Display calibration `cal1` refitted on v15** (`data/stenosis_display.json`): normal below 9.5; 9.5 → 20,
  21.5 → 30, 34.5 → 50, 49.5 → 70, 100 → 100. The report header reads `v15-cal1`. The v13 mapping moved to
  `data/stenosis_display_v13.json` and is never applied to a v15 result. See "Displayed stenosis".
- **Stored results.** `/inference/render-report` draws a result with the display values, calibration note,
  performance figures, recommendation and header of the model that produced it. A result without `model_version`
  was stored by 1.1.0 to 1.4.1 and is a v13 result: its stored `display_pct` / `display_category` are shown as stored
  (1.4.x), or computed with the v13 mapping when it has none (1.2.0, 1.3.0); its header and `reportModelVersion` read
  `v13-cal1`. The 1.4.1 example (a real v13 response and its report, `tests/fixtures/`) renders byte for byte as
  1.4.1 drew it. A result of a model version without a mapping in this container answers 422.
- **Not produced.** The post-PCI outputs of v15 (stent, final TIMI flow, failed PCI) need post-PCI runs as input.
- **PyTorch build changed to 2.11.0 for CUDA 12.8** (`torch==2.11.0+cu128`, `torchvision==0.26.0+cu128`). The CUDA 13.0
  build pinned from 1.1.2 to 1.4.1 does not initialise CUDA on the MHI production server (RTX A5000 and RTX 3090, NVIDIA
  driver 570.124, which stops at CUDA 12.8): an image built from that pin loaded the model on the CPU there and a
  prediction did not finish within the proxy timeout (found on 2026-11-15 with the first image built by
  `release-model.py` on that server; the images that had run there until then were built on an older CUDA 12.1 layer).
  CUDA 12.8 is the only build line that serves both that driver and Blackwell GPUs. The other requirements are those
  of the dossier's `deployment/requirements.txt`.

**What v13 changes against v12:** it adds the calcification, thrombus and CTO outputs. Stenosis is unchanged on the
test set (macro AUROC 0.885 against 0.884). The pressure AUROC is lower (0.69 against 0.72; the difference is within
its confidence interval, see "Verified performance"), and the lesion outputs are not better than the reference
models. Version 1.0.0 stays buildable from commit `82492f2` of `master`.

**What 1.4.1 changes against 1.4.0:** same weights and probabilities. The thrombus flag needs `thrombus_prob` above
**0.40** instead of 0.0851 (`Thresholds.lesion_threshold_overrides` in `models/config.json`); `lesion_thresholds`
returns `thrombus: 0.4` and `operating_point: "specificity_99 (thrombus: fixed 0.40)"`. The value was chosen on the
validation split of the served weights (4,647 studies, 200 segments with thrombus in the report) to raise the positive
predictive value: at 0.40, 60 segments are flagged and 18 have thrombus in the report (PPV 0.30, sensitivity 0.09);
at 0.0851, 902 are flagged (PPV 0.08, sensitivity 0.36). A PPV of 0.80 is not reachable: above 0.85 one segment is
left. The 0.40 threshold has not been evaluated on the test set. Results stored by earlier versions keep their flags.

**What 1.4.0 changes against 1.3.0:** same weights and thresholds; `stenosis_pct` and every flag are unchanged.
The report shows a calibrated stenosis instead of the raw estimate (display calibration `cal1`,
`data/stenosis_display.json`, applied by `display_calibration.py`), and each segment of the JSON gets
`display_pct` and `display_category`. The report header reads `v13-cal1` (`reportModelVersion`); the HF tag `v13.1`
is the weights revision and is not changed. See "Displayed stenosis" below.
The schema also draws the three lesion flags (drawing only, `report_html.py`; a stored result re-rendered by
`/inference/render-report` gets the same drawing): a **calcified** segment lies on a grey band wider than the vessel;
beyond a **CTO** flag the vessel is grey, meaning no antegrade flow is shown: the rest of the occluded segment after
the block mark, every segment distal to it and the branches arising at or beyond the mark, following the drawn tree
(`PARENT`, `PARENT_LEFT` for a left-dominant schema); branches arising before the mark stay red. The mark sits at the
middle of the segment because the model does not localise the lesion inside a segment, so whether a branch of the
occluded segment itself is grey follows the drawing, not the angiogram. A **thrombus** flag is a clot symbol in the
lumen (lobulated, outlined, just proximal to the block mark when the segment is also a CTO). The calcified band also
carries pale calcium plates along the vessel wall. The legend shows the three cartoons at small size. No angiographic
image is drawn on the schema: the explanation crops stay in "Where the model looked", lower in the report.

**What 1.3.0 changes against 1.2.0:** same weights, thresholds, JSON values and report. `POST
/inference/render-report` with `{"result": <data of a JSON-mode predict>}` answers `{"htmlBase64", "modelVersion",
"reportModelVersion"}`: the HTML report of that stored result, byte for byte what HTML-mode predict returns for the
same prediction (both call `CustomPredictionService.report_html` on the JSON predictions). It runs on the CPU, never
loads the model, does not touch the inference semaphore or the idle timer, and works before the weights are loaded.
Bodies above 5 MB answer 413; a result the renderer cannot use answers 422 `INVALID_RESULT` with the path of the
first bad value (`report_input.py` checks types, ranges, segment names and that images are base64 JPEG).
`predictions.explainability[i].images` = `{crop, frame}` (base64 JPEG, about 20-40 KB each) is now kept in the JSON
so a stored result renders with its pictures; 1.2.0 results render with a note instead. `GET
/inference/model-info` advertises `capabilities.renderReport: true`.

`?language=en` or `?language=fr` (2.2.8) gives the report of a 2.2.4 or later result in that language only. Without it the
report is in English and French, as before. An older result has no French page and keeps its own page whatever
the language. The French page says CTO; the stored French text of 2.2.4 and later says OTC and is not changed. The drawing is in `coronary_report.py` and `final_reading.py`; copy both to
`DeepCoro_CLIP/generic` after a change (`scripts/tests/test_coronary_report_copies.py`).

**What 1.2.0 changes against 1.1.1:** same weights, thresholds and JSON values. The HTML report
(`report_html.py`, no torch) draws the 18 segments on a coronary schema: flagged segments in blue boxes, plaque
narrowing the lumen to the estimated stenosis, the CTO flag, then LAD physiology and per-vessel detail. The caller may
send `additionalMetadata.coronaryDominance` = `{call: left|right, method: majority|tie_mean_probability, leftVotes,
rightVotes, videoCount, meanLeftProbability, source}`: the study majority of the angiogram procedure classifier's
per-video dominance over the diagnostic videos sent to this model (cardio-agent computes it during diagnostic
selection). It is checked against its own votes, returned as `predictions.coronary_dominance`, appended to the
diagnosis and used to draw the schema left or right dominant. Without it the schema is drawn right dominant and says
so. A segment with a CTO flag is drawn blocked (vessel pale beyond the occlusion) and reported as 100% in the
report and the diagnosis, whatever its stenosis estimate; `stenosis_pct` in the JSON stays the model estimate. A
thrombus flag is drawn as a filling defect in the lumen. The posterior LV branch (`lvp`) is left out of the report and
the diagnosis but stays in the JSON. **Explainability** (`explain.py`): for each flagged stenosis segment (significant or CTO, at most 6, most
probable first) the report shows the tracked pass-2 crop with the highest bag attention, the within-crop token
attention the model used for that segment (softmax of the segment query and the mask prior, recomputed from the
captured `_pool_study` inputs of the same call, no extra encoder pass) at the time slot holding the most attention,
and the full frame with the crop box and the attention peak. `predictions.explainability` carries the same metadata
(SOP, frame, box, attention shares, peak position) without images. Attention shows where a segment was read, not a
measured lesion. `supportedAdditionalMetadata` stays empty because a non-empty list opens the user tagging page.

**What 1.1.2 changes against 1.1.1:** same weights, thresholds and code. `requirements.txt` now installs PyTorch
2.14.1 built for CUDA 13.0 instead of 2.5.1 built for CUDA 12.1, which does not run on NVIDIA Blackwell GPUs. The
numbers returned for a study are not identical to those of the environment in which the test metrics were computed;
see "Effect of the PyTorch build" under "Verification of this version". Image 1.1.1 was published on 2026-11-12 with
the CUDA 12.1 build; it is not usable on Blackwell GPUs.

**What 1.1.1 changes against 1.1.0** (commit `5b3a825`): same weights and thresholds. Probabilities are returned
with 6 decimals instead of 4, and every yes/no call is taken on the returned probability. In 1.1.0 the call was
taken on the unrounded probability, so a response could show a probability equal to its threshold next to a
positive call. On the saved test predictions (3,321 studies) that is the case for 17 of the 59,778 stenosis calls,
all in the left ventricular branch (threshold 0.0006), and for 2 calcification calls. It did not occur in the 40
studies of the verification below. The diagnosis sentence and the HTML report still print 2 or 3 decimals, but now
print more whenever fewer would show a probability on the other side of its threshold than the call, and they print
every threshold with 4 decimals (1.1.0 printed the pressure thresholds with 2, for example "P 0.26, threshold 0.26").

## How it differs from the CLIP models

There is no `VideoMILWrapper` and no zero-video padding.

- **Video set:** the model takes the real runs as a set.
- **Video selection** (`logic.select_videos`):
  1. Sort by **SeriesTime**, because the backend orders by UID suffix.
  2. Keep the first `dicomUploadMax` (12).
  3. Feed them in training order, i.e. by the `<StudyInstanceUID>_<SOPInstanceUID>` filenames the training videos
     carried. Crop selection breaks ties by order.
- **Preprocessing** (`logic.dicom_to_avi`):
  1. Convert the pixel array to an MJPG AVI at the DICOM frame rate, exactly as the training videos were made
     (verified bit-identical on MHI DICOMs).
  2. Read it back as grayscale.
  3. Sample 16 frames around peak opacification.
  4. The model scales frames to [0, 1] and normalizes them internally. There is no `dataset_mean`/`dataset_std`.
- **Weights:** `model.safetensors`, no pickle, plus `model_config.json` (structure, heads, `unsupported_outputs`)
  and `thresholds.json` (decision thresholds). All three come from the same pinned revision:
  `download_model.py --extra-file model_config.json --extra-file thresholds.json` checks the weights' SHA-256, and
  `load_thresholds` refuses a thresholds file that was derived for other weights.
- **Model code:** `models/deepcoro_model/` is the `deepcoro_model/` of the Hugging Face revision `v15.1`, with one
  line kept from the earlier copy: `load_encoder` imports EchoJEPA's ViT code from the vendored `echojepa_src/`
  (MIT), where the released file appends `/volume/EchoJEPA` to the path (a directory of the training server).
  `load_model` also checks that the heads named in `model_config.json` are the ones the weights have.

## Inputs and outputs

- **Upload:** 1-12 XA multi-frame DICOMs, diagnostic left/right coronary contrast runs.
- **No metadata step:** `supportedAdditionalMetadata` is `[]`, so there is no Step-2 page and uploads are not
  filtered. PCI, stent and ventriculography runs were not in training.
- **JSON `predictions`:**
  - `model_version` (2.0.0 on): the model that produced the result (`v15`).
  - `segments.<segment>`:
    - `stenosis_pct`: estimated % diameter stenosis (the model estimate, pulled toward the mean).
    - `display_pct`, `display_category` (1.4.0 on): the % the report shows and its category (`normal`, `mild` < 30,
      `moderate` 30-49, `intermediate` 50-69, `severe` ≥ 70, `occluded` for a CTO flag). See "Displayed stenosis".
    - `display_severity` (2.2.11 on, `final_reading.rules` fr7): the word of the exact `display_pct` (`normal`, `mild`,
      `mild_to_moderate`, `moderate`, `severe`, `critical`, `occluded`). A flagged lesion shown below 70% (left main 45%) has
      its band here and `display_state` `possible`.
    - `prob_significant`: probability that the report calls the segment significant.
    - `prob_threshold`: the decision threshold of that segment.
    - `significant`: `true` when `prob_significant` is strictly above `prob_threshold`.
      Every probability in the response has 6 decimals, and every yes/no value is taken on that returned number.
    - `significant_threshold_pct`: the label definition behind `prob_significant` (70; left main 50). It is not
      used to make the call.
    - `calcif_prob`, `thrombus_prob`, `cto_prob`: probability of calcification (moderate or severe, or a calcified
      nodule), thrombus and chronic total occlusion in that segment.
    - `calcif`, `thrombus`, `cto`: `true` when that probability is strictly above the threshold of the finding.
  - `unsupported_segments` (2.0.0 on): `["lvp"]`. For such a segment the numeric keys above are returned as the
    model writes them but are not meaningful; it has `unsupported: true`, `significant`, `calcif`, `thrombus` and
    `cto` are always `false` (the one exception to "flag = probability above threshold"), and it has no
    `display_pct` or `display_category`. Do not display it.
  - `lesion_thresholds`: `operating_point` and the three thresholds in use (`calcif`, `thrombus`, `cto`); one
    threshold per finding for all segments.
  - `study_lesions` (2.0.0 on): `study_calcif_prob`, `study_thrombus_prob`, `study_cto_prob`, the probability that
    the finding is present in any segment. No threshold and no yes/no call.
  - `lad_physiology`:
    - `ffr`, `ifr`: predicted values.
    - `ffr_abnormal_prob`: P(FFR ≤ 0.80); `ifr_abnormal_prob`: P(iFR ≤ 0.89).
    - `ffr_abnormal_threshold`, `ifr_abnormal_threshold`, and the calls `ffr_abnormal`, `ifr_abnormal`.
    - `operating_point`: which pressure thresholds were used.
  - `final_reading` (2.2.4 on): `rules`, `lines` (four vessels, then the dominance: `vessel`, `label_en`, `label_fr`, `en`,
    `fr`, `band`), and the whole text in `en` and `fr`.
    - `physiology` (2.2.11 on, rules fr7; absent without FFR/iFR outputs or without a left run): `call` (`abnormal` when
      either index is, else `not_abnormal`), `values.ffr` and `values.ifr` (`value`, `abnormal`, `abnormal_prob`), `text`
      (`en`, `fr`), `label_en`, `label_fr` and `band` (`yellow` when abnormal, else empty).
  - `model_dominance` (2.0.0 on): `dominance_left_prob` (P(left-dominant circulation)), `dominance_left_threshold`,
    `dominance_left_pred` (`true` when the probability is strictly above the threshold, i.e. left dominant;
    `inference.py` writes the same call as 0/1), `operating_point` (`balanced`) and `label_source`.
  - `coronary_dominance`: only when the caller sent `additionalMetadata.coronaryDominance` (unchanged since 1.2.0).
  - `n_videos` and `encoder_passes`; `explainability` (flagged segments, at most 6).
- **`diagnosis`:** lists the flagged segments (shown % and model estimate), the other segments shown at 30% or
  more, how many segments are shown as normal, the two pressure calls, the segments flagged for each lesion
  finding, the study-level lesion probabilities, the model's dominance estimate and, when sent, the caller's
  dominance.
- **HTML:** the segment table (threshold, flag and the three lesion probabilities) plus LAD physiology.
- **Example:** [`docs/examples/predict_response_json.json`](docs/examples/predict_response_json.json) and the HTML
  report [`docs/examples/predict_report.html`](docs/examples/predict_report.html), with every threshold in them.
  The same response is the example of `/inference/predict` in `docs/openapi.json`. It holds no patient or study
  identifier. **It is derived, not a live response of the built image** (see "Verification of this version"): the
  model outputs are those the released v15 `inference.py` wrote for one validation study in the dossier's parity
  check, passed through this container's `postprocess`, thresholds, display calibration, diagnosis and report
  code. To do: replace it with the response of the built 2.0.0 image for a study.
- **Failures:**
  - No readable run: the request succeeds with empty `predictions` and the text "No video could be extracted".
  - The model call fails (for example the GPU runs out of memory): the request fails with HTTP 500 and
    `errorCode` `PROCESSING_ERROR`. It is never reported as a missing video.

## Displayed stenosis

The regression head shrinks toward the mean. Printed as is, few segments read 0% and few lesions read 70% or more:
on the v15 validation split the raw estimate falls in the report's category for 24% of the segment readings. From
1.4.0 the report shows `display_pct`. The mapping belongs to one model version; this is the one of v15
(`data/stenosis_display.json`, method `cal1` refitted on v15):

| Model estimate (`stenosis_pct`) | Shown |
|---|---|
| below 9.5 | 0% (normal) |
| 9.5 → 21.5 → 34.5 → 49.5 → 100 | 20 → 30 → 50 → 70 → 100%, linear in between, rounded down |
| CTO flag | 100% (occluded) |
| significant flag and estimate below 9.5 | 20% (mild): a flagged segment is never shown as normal |

How it was chosen (segments pooled, because single segments have few lesions; all numbers from
`display_mapping.json` and `thresholds/display_mapping.json` of the v15 release dossier):

- **Data.** Validation split only, served v15 weights (epoch 1): 4,647 studies × 17 segments = 78,999 segment
  readings with the report stenosis. The posterior LV branch is not in the fit and is not displayed. No test data
  was used.
- **T0 (shown as normal below it).** Among cuts in steps of 0.5, the largest cut whose Youden's J for "report
  stenosis > 0%" is within 0.002 of the maximum: 9.5. With it 74.4% of the segments the report calls 0% are shown
  as normal. The dossier does not give the sensitivity, specificity, PPV and NPV of this cut.
- **Knots.** The estimate cuts for 30, 50 and 70% (1-point grid from T0 + 1) maximise the quadratic-weighted kappa
  of the five categories (0, < 30, 30-49, 50-69, ≥ 70): 21.5 / 34.5 / 49.5. They are used as fitted; the half points
  are not rounded. 5-fold cross-validation grouped by patient (3 seeds) gave T0 9.5 to 10.5 and knots 21-22 / 34-35
  / 47-50.5.
- **Rounding.** The fit assigns a category from the cuts (estimate < 21.5 is "< 30"). The interpolated value is
  therefore rounded **down**, so that an estimate of 21.4 is shown as 29% and 21.5 as 30%: the shown category is
  the fitted category for every estimate. (The v13 mapping rounds to the nearest integer, which moves its
  boundaries down by about half a shown point; it is left as it was.)
- **Result on validation.** Exact category agreement 23.8% → 64.4% and weighted kappa 0.393 → 0.584 for the mapping
  (cross-validated: 64.9% and 0.583). With the rule that a flagged segment is never shown as normal, which is what
  the report shows: 60.2% and 0.578 (the rule changes 4,154 readings).
- **Lesions shown as normal.** 11.6% of the lesions reported at 70% or more have an estimate below 9.5% and would
  be shown as normal by the mapping alone; with the flag rule 7.7% are. The raw estimate shows 0.4% of them as
  normal, and 16.9% of the report's 0% segments as normal (mapping: 74.4%; with the flag rule 68.4%). The flags,
  not the shown %, are the screening output.
- **Not in the dossier for v15:** per-vessel and per-segment kappa, the mean report value inside each shown
  category, and confidence intervals. They were published for the v13 mapping (README of 1.4.1).
- **Flags.** Unchanged by the display.

**Results of model v13.** The v13 mapping (`data/stenosis_display_v13.json`: normal below 10; 10 → 20, 23 → 30,
37 → 50, 51 → 70, 100 → 100; rounded to the nearest integer; fitted on the v13 validation split, cross-validated
agreement 66%, kappa 0.59) is kept only so that `/inference/render-report` can draw results stored by 1.1.0 to
1.4.1. Which mapping a result gets depends on the result, never on the served model:

| Stored result | Shown % | Header |
|---|---|---|
| has `display_pct` and `display_category` (1.4.0 on, any model) | the stored values, not recomputed | its own model version |
| no display fields, no `model_version` (1.2.0, 1.3.0: model v13) | computed with the v13 mapping | `v13-cal1` |
| no display fields, `model_version: "v15"` | computed with the v15 mapping | `v15-cal1` |
| `model_version` without a mapping here | refused (422), not drawn with another mapping | |

The same estimate is shown differently by the two models (22.0% → 29% for v13, 30% for v15), so the mappings must
not be exchanged.

## Decision thresholds

The thresholds are read from `thresholds.json` of the pinned Hugging Face revision (v15: derived for weights
`23b8255b…c54c`). They were chosen on the **validation** split only (4,647 studies). A call is positive when the
returned probability (6 decimals) is strictly above its threshold.

- **Stenosis, pressure and dominance:** the rule of the deployed DeepCORO-CLIP checkpoint, i.e. the threshold with
  the highest geometric mean of sensitivity and specificity (`balanced`).
- **CTO (since 2.1.0):** the fixed threshold 0.70 (`lesion_threshold_overrides`), not the `specificity_99` point
  0.2134; see "What 2.1.0 changes".
- **Calcification (and CTO up to 2.0.0):** the lowest threshold with a validation specificity of at least 0.99
  (`specificity_99`). The balanced point would raise two to four flags per study for each finding, nearly all false.
- **Thrombus:** the fixed threshold 0.40 (`lesion_threshold_overrides`, since 1.4.1, kept for v15 by the model
  owner), not the `specificity_99` point 0.0648. Validation split of v15 (83,646 segment readings, 200 with thrombus
  in the report): 166 segments flagged at 0.40, 43 with thrombus (PPV 0.26, sensitivity 0.215), against 912 flagged,
  79 with thrombus (PPV 0.087, sensitivity 0.395) at 0.0648. **The 0.40 threshold has not been evaluated on the test
  set.**
- **Study-level lesion probabilities:** no threshold and no call.
- **Posterior LV branch:** `thresholds.json` still holds a threshold for it (0.0001); the container returns it as
  `prob_threshold` but never raises the flag (`unsupported_outputs`).

The test split was used only to report the numbers below; the v15 thresholds were fixed on validation before the
test set was read (`thresholds/report.json` of the release dossier). The rounding check of 1.1.1 (calls on the
6-decimal probability against calls on the unrounded one) was done on v13 predictions and was not repeated for v15.
FFR ≤ 0.80 and iFR ≤ 0.89 are the label cut-offs the pressure head was trained on (the cut-offs of FAME and of
DEFINE-FLAIR / iFR-SWEDEHEART); for v15 the labels are proximal or mid LAD measurements only. The thresholds are
internal operating points, not validated clinical ones.

`models/config.json`:

```json
"Thresholds": {"path": "thresholds.json", "pressure_operating_point": "balanced", "lesion_operating_point": "specificity_99",
               "lesion_threshold_overrides": {"thrombus": 0.4, "cto": 0.7}}
```

| Key | Meaning | Default |
|---|---|---|
| `path` | Thresholds file inside `models/`, fetched at build | `thresholds.json` |
| `pressure_operating_point` | `balanced`, `high_sensitivity` or `high_specificity`; applies to FFR and iFR. Segments always use `balanced`. | `balanced` |
| `lesion_operating_point` | `specificity_99`, `specificity_95` or `balanced`; applies to calcification, thrombus and CTO. Required for every checkpoint, used by those with a lesion head. | `specificity_99` |
| `lesion_threshold_overrides` | Optional. Fixed threshold for one or more lesion findings, replacing the operating point for them: `{"thrombus": 0.4}` (since 1.4.1). Names: `calcif`, `thrombus`, `cto`; values strictly between 0 and 1. | `{"thrombus": 0.4}` |

All three keys are required. An unknown or missing key, an unknown operating point, a missing file, a missing output,
a threshold outside (0, 1) or a file derived for other weights stops the container at start-up. There is no fallback value.

LAD pressure calls on the held-out test split, v15 (proximal or mid LAD measurements. FFR: 76 measurements, 29
abnormal; iFR: 194, 94 abnormal, one of them without a prediction):

| Output | Operating point | Threshold | Sensitivity | Specificity | PPV | NPV |
|---|---|---|---|---|---|---|
| FFR ≤ 0.80 | `balanced` | 0.5936 | 0.759 | 0.702 | 0.611 | 0.825 |
| FFR ≤ 0.80 | `high_sensitivity` | 0.4326 | 0.862 | 0.362 | 0.455 | 0.810 |
| FFR ≤ 0.80 | `high_specificity` | 0.7571 | 0.310 | 0.894 | 0.643 | 0.677 |
| iFR ≤ 0.89 | `balanced` | 0.6939 | 0.532 | 0.720 | 0.641 | 0.621 |
| iFR ≤ 0.89 | `high_sensitivity` | 0.3024 | 0.851 | 0.350 | 0.552 | 0.714 |
| iFR ≤ 0.89 | `high_specificity` | 0.8222 | 0.287 | 0.860 | 0.659 | 0.562 |

Segment flags on the 3,194 test studies (`prob_significant` above the segment's threshold):

| Mean over | Sensitivity | Specificity | PPV | NPV |
|---|---|---|---|---|
| the 17 supported segments (mean of the per-segment values of `thresholds/report.json`) | 0.796 | 0.787 | 0.259 | 0.979 |
| 18 segments, posterior LV branch included (as printed in the dossier) | 0.781 | 0.794 | 0.246 | 0.980 |

Per segment, the test PPV goes from 0.05 (distal LCx) and 0.08 (ramus) to 0.47 (mid LAD); the full table with
confidence intervals is `thresholds/report.json`.

Calcification, thrombus and CTO flags on the same test studies: 57,492 study-segment pairs, of which 1,110 have
calcification (1.9%), 104 thrombus (0.2%) and 382 CTO (0.7%) in the report.

| Finding | Operating point | Threshold | Sensitivity | Specificity | PPV | NPV | Flags per study |
|---|---|---|---|---|---|---|---|
| Calcification | `specificity_99` (default) | 0.3631 | 0.195 | 0.9895 | 0.268 | 0.984 | 0.25 |
| Calcification | `specificity_95` | 0.1203 | 0.523 | 0.951 | 0.173 | 0.990 | 1.05 |
| Calcification | `balanced` | 0.0176 | 0.833 | 0.810 | 0.079 | 0.996 | 3.645 |
| Thrombus | `specificity_99` (not in use: the flag has the fixed threshold 0.40, which was not evaluated on this test set) | 0.0648 | 0.548 | 0.992 | 0.113 | 0.999 | 0.16 |
| Thrombus | `specificity_95` | 0.0103 | 0.712 | 0.961 | 0.032 | 0.9995 | 0.72 |
| Thrombus | `balanced` | 0.0030 | 0.740 | 0.885 | 0.012 | 0.9995 | 2.10 |
| CTO | `specificity_99` (default) | 0.2134 | 0.353 | 0.990 | 0.195 | 0.996 | 0.22 |
| CTO | `specificity_95` | 0.0284 | 0.634 | 0.950 | 0.079 | 0.997 | 0.965 |
| CTO | `balanced` | 0.0063 | 0.812 | 0.863 | 0.038 | 0.999 | 2.54 |

Left dominance (`dominance_left_pred`, threshold 0.0383), validation split only (3,764 studies with a label of
agreement weight ≥ 0.9, 228 left dominant): sensitivity 0.934, specificity 0.850, PPV 0.287, NPV 0.995. The dossier
gives no test operating point for dominance, only the test AUROC (see "Verified performance"). The labels are
model-derived.

Read the flags with these limits in mind:

- **A flag is a prompt to look, not a diagnosis.** One flagged segment in four is significant in the report
  (PPV 0.26). An unflagged segment is rarely significant (NPV 0.98).
- **Most studies get at least one flag.** At least one segment is flagged in 97% of the studies with a significant
  lesion, and in 41% of the studies without one (dossier figures, computed with the posterior LV branch flag that
  this container never raises; the figures without it are not in the dossier).
- **Rare segments have very low thresholds** (for example 0.0082 for distal LCx), because significant lesions there
  are rare in the validation split.
- **The flag comes from the probability, not from `stenosis_pct`.** The estimated percentage is pulled toward the
  mean, so a rule on the percentage misses most lesions (measured on v12: sensitivity 0.14).
- **Lesion flags miss most findings and most of them are false.** At the default point the model finds 19% of the
  calcified segments and 35% of the CTO segments on test, and 27% and 19% of those flags are right. For thrombus at
  0.40 only validation numbers exist (sensitivity 0.215, PPV 0.26). A missing flag does not exclude the finding.
- **Every study gets all the outputs.** The container does not check which arteries were filmed. A study with
  right coronary runs only still returns values for the left coronary segments and for LAD physiology, and these
  are not based on images of those vessels. The dominance estimate is less reliable without a right coronary run.
- **The FFR and iFR calls can disagree.** They are two outputs with two thresholds, and the model does not know
  which wire was used.
- **The model's dominance and the caller's dominance can disagree.** Both are returned; the schema follows the
  caller's.

## Verified performance

Held-out MHI test: 3,194 studies / 2,941 patients, with patient-bootstrap 95% CIs (1,000 replicates). The v15
checkpoint (epoch 1) was locked on validation, then the test set was read once. Numbers from `performance/` of the
v15 release dossier; "17 segments" leaves out the posterior LV branch.

| | v15 (served) | v13 | v12 | DeepCORO-CLIP | EchoJEPA |
|---|---|---|---|---|---|
| Stenosis macro AUROC, 17 segments | **0.877** | 0.883 | 0.881 | 0.846 | 0.848 |
| Stenosis macro AUROC, 18 segments | 0.877 [0.869, 0.885] | 0.885 [0.877, 0.892] | 0.884 [0.877, 0.891] | 0.850 | 0.851 |
| Mean per-segment Pearson r, 17 segments | **0.508** [0.495, 0.519] | 0.521 [0.510, 0.533] | 0.519 [0.507, 0.530] | 0.333 | 0.449 |
| Segments with r > 0.5 | 8 | 9 | 9 | 6 | 7 |
| Mean ICC(A,1), 17 segments | **0.438** [0.426, 0.449] | 0.461 [0.449, 0.473] | 0.465 [0.453, 0.476] | 0.190 | 0.300 |
| LAD FFR/iFR pooled AUROC, proximal or mid LAD (270 measurements) | **0.674** [0.605, 0.737] | 0.689 [0.624, 0.756] | 0.721 [0.654, 0.785] | not available | not available |
| Dominance AUROC, model-derived labels (2,943 studies, 203 left dominant) | **0.923** [0.908, 0.937] | no such output | | | |

Paired differences on the same studies, v15 minus v13:

- **Stenosis is slightly lower.** Mean r −0.014 [−0.020, −0.008]; mean ICC −0.023 [−0.028, −0.017]; macro AUROC
  (17 segments) −0.006 [−0.009, −0.002]. These intervals exclude zero. The per-model intervals of r overlap.
- **Pressure is not distinguishable.** −0.015 [−0.059, 0.030]. Against v12 it is lower: −0.047 [−0.094, −0.002].
  FFR alone 0.71 (76 measurements), iFR alone 0.67 (194).
- **Lesion detection is better.** Mean of the six lesion AUPRCs 0.222 against 0.189, +0.034 [0.012, 0.051];
  thrombus, macro, +0.098 [0.025, 0.159].
- **Weaker segments:** r is 0.24 to 0.45 for the posterolateral branch, distal LAD, distal LCx, diagonals, marginals
  and ramus.

Release decision, as recorded in `decision/release_rule.md`: the rule written before the test read-out (stenosis and
pressure no more than 0.01 below v13, lesions better) was **not met** for stenosis r (−0.014) and pressure
(−0.015). It was amended after the stenosis numbers were seen to "the per-model 95% CIs overlap", and v15 was
released under the amended rule.

Lesion outputs, area under the precision-recall curve (AUPRC; "macro" is the mean over the segments with at least
10 positive studies, "micro" pools all study-segment pairs). The reference models are DeepCORO-CLIP and the two
EchoJEPA lesion baselines (the dossier prints the better one per finding):

| Finding (macro / micro AUPRC) | v15 (served) | v13 | DeepCORO-CLIP | Best EchoJEPA baseline |
|---|---|---|---|---|
| Calcification | **0.122 / 0.188** | 0.117 / 0.181 | 0.116 / 0.180 | 0.125 / 0.203 (A) |
| Thrombus | **0.402 / 0.321** | 0.304 / 0.224 | 0.331 / 0.224 | 0.410 / 0.305 (B) |
| CTO | **0.139 / 0.160** | 0.133 / 0.171 | 0.125 / 0.170 | 0.139 / 0.201 (B) |

v15 is above v13 on five of the six numbers (CTO micro is lower, 0.160 against 0.171). Against the best EchoJEPA
baseline it is above on thrombus micro only, equal on CTO macro and below on the others; the dossier gives no
paired interval for these comparisons.

Not measured or not in the dossier: the study-level lesion probabilities (`study_lesions`); the thrombus flag at
0.40 on the test set; a test operating point for dominance; dominance against expert reads. The post-PCI heads
(treated against untreated diseased segments, AUROC 0.794 [0.763, 0.826] on 754 studies) are not emitted by this
container. The v13 numbers above are those of the v15 dossier; the README of 1.4.1 printed the pressure AUROC of
v13 on all 274 measurements (0.692) and its calcification macro AUPRC as 0.118.

## Verification of this version

**2.0.0 (model v15).** This version was written on the production server from the release dossier, without a GPU:
the model was not run by this container's code.

- **Done by the model team (release dossier, `deployment/`).** `inference.py` of the released code on 24 validation
  studies (the training AVI files) against the training-time validation predictions of epoch 1: largest difference
  0.0005 stenosis points and 0.000005 on every probability (stenosis, lesions per segment and per study, dominance,
  FFR, iFR), no stenosis call changed (`parity.json`). The v13 weights with the v15 code on 5 studies: largest
  stenosis difference 0.0005, no extra output key (`backward_compat_v13.json`).
- **Done here, on CPU.** The vendored model code built the model from `model_config.json` and loaded
  `model.safetensors` of the dossier strictly: 495 keys, none missing or unexpected, lesion head, study lesion
  pooler, dominance head, procedure head and physiology head present; the file's SHA-256 is the one in
  `data/model_info.json`; `load_thresholds` accepted `thresholds.json` (24 thresholds, thrombus 0.40, dominance
  0.0383). The v13 weights of image 1.4.1 loaded strictly with the same code (469 keys). The study lesion pooler
  and the dominance head were called on random features to check the shapes `postprocess` reads.
- **Example.** `docs/examples/` is derived from row 11 of the dossier's `deployment/parity_inference.csv`: the
  outputs of the released `inference.py` for one validation study (7 runs), given to this container's
  `postprocess` with the v15 thresholds, then to its diagnosis and report code. The derivation checks that every
  probability of the example equals the dossier's (which has 5 decimals, so the 6th decimal is 0), and that every
  call equals the released code's call, except the thrombus flags (0.40 here, `specificity_99` there) and the
  posterior LV branch (never flagged here). It has no `explainability` items, because those need the forward pass.
- **Stored results.** The response and the report that 1.4.1 documented (a real v13 result) are kept in
  `tests/fixtures/`; this code draws that result byte for byte as 1.4.1 did, with and without its display fields.
- **Not done, to do on a GPU with the built image.** No forward pass through `CustomPredictionService.predict`;
  no DICOM-path check for v15 (the dossier's parity check used the training AVI files); no comparison of this
  container's output with `inference.py` on the same DICOM files; no check of the encoder-pass count, the peak GPU
  memory (the study lesion pooler attends over all pass-1 tokens) or the explanation crops with v15; no rerun of
  the PyTorch-build comparison below, which was measured with v13: the v15 test metrics come from the development
  environment (NVIDIA build of PyTorch 2.14), not from the pinned build of this image. No image was built.

**Earlier versions (model v13, kept for reference).** Done on the development server as
`.claude/skills/pacs-ai-model-mapping` prescribes, on a sample of the test set:

- **Hugging Face code on the training videos.** `inference.py` of revision `v13.1` on 120 test studies (625
  videos) reproduces the locked test predictions: the largest difference is 0.0005 stenosis points, 0.00001 on the
  stenosis probability, 0 on the three lesion probabilities and 0.00005 on the pressure probability.
- **Hugging Face code on DICOM.** On 40 of these studies (208 DICOM files) the DICOM path gives the same numbers as
  the training videos for the 33 studies whose training videos were all stored as MJPG. The 7 studies with at least
  one training video stored as H.264 (35 of the 208 videos) differ, by up to 13.9 stenosis points and 0.25 in
  probability, and 9 of the 2,960 yes/no calls change (7 stenosis, 1 CTO, 1 pressure). The test metrics above were
  computed on the training videos, so they include this mix; the full test set was not rerun from DICOM for v13.
- **This container's code on DICOM.** `download_model.py` fetched the weights, `model_config.json` and
  `thresholds.json` at the pinned revision and checked the SHA-256; `logic.py` loaded them and answered the same 40
  studies through `CustomPredictionService.predict`, with the DICOM files of each study sent in shuffled order.
  Against `inference.py` on the same DICOM files (rerun with the code of 1.1.1): probabilities equal to the rounding
  (largest difference 0.000005, `inference.py` writes 5 decimals; 0.0005 on the estimated FFR and iFR values, which
  the container returns with 3 decimals), all 2,960 yes/no calls equal, 2 encoder passes in every study.
  `stenosis_pct` differs only because the container clips it to 0 to 100 (88 of 720 raw values were below 0, the
  lowest -4.6). The 2,960 calls are also the same as those of 1.1.0, and a second run gave the same output.
  `inference.py` takes its calls on the unrounded probability, the container on the returned 6-decimal one.
- **Fresh download.** A fresh `snapshot_download` of revision `v13.1` and its `inference.py` on 12 studies gives the
  same predictions as above (difference 0).
- **Effect of the PyTorch build (1.1.2).** The checks above ran in the development environment (an NVIDIA build of
  PyTorch 2.14, CUDA 13.4), in which the test metrics were also computed. The pinned requirements of 1.1.2 (PyTorch
  2.14.1, CUDA 13.0) were then installed in a clean environment and run on an RTX PRO 5000 Blackwell GPU. The inputs
  are the same (the decoded clips are identical bit for bit), but the outputs are not:
  - 120 test studies with `inference.py` (the training videos): 44 of the 8,880 yes/no calls differ (39 stenosis, 2
    calcification, 1 thrombus, 1 CTO, 1 pressure), in 31 studies. The stenosis probability differs by more than 0.01
    in 86 studies; the largest single differences are 0.57 in probability and 43 stenosis points. Against the reports
    of these 120 studies the two environments perform alike: pooled AUROC 0.908 and 0.908, macro AUROC over the 15
    segments with at least 3 positive studies 0.854 and 0.852, mean segment r 0.484 and 0.481.
  - The 40 DICOM studies through `CustomPredictionService.predict`: 10 of the 2,960 calls differ from the check
    above, largest differences 0.14 in probability and 8.4 stenosis points; 2 encoder passes in every study, peak 8.7
    GiB allocated.
  - Cause, as far as it was traced on 10 studies: the model runs in bfloat16, and its result depends on the build.
    Between the two builds the largest difference was 6.5 stenosis points in bfloat16 and 0.8 in float32; within one
    build, bfloat16 and float32 differ by up to 13 points. Small numerical differences are amplified by the steps
    that take a decision (which crops of a segment are kept).
  - Consequence: the metrics under "Verified performance" were measured in the development environment. The full
    test set was not rerun with the pinned requirements, so for this image they are supported only by the
    120-study comparison above. A single segment's number can change between PyTorch builds and should not be read
    as exact.
- **Example of 1.1.2 to 1.4.1.** The response of that code, with the pinned requirements of 1.1.2, to one of the 40
  studies (5 runs); now `tests/fixtures/stored_v13_1.4.1_response.json`.
- **Not done.** No Docker image was built or run on the development server, and the service was not called through
  the PACS.AI backend. The check above calls the same Python code that the image runs.

Checklist of `.claude/skills/pacs-ai-model-mapping`:

| Item | Status |
|---|---|
| `logic.py` and `download_model.py` are written for this model | yes |
| `supportedAdditionalMetadata` | `[]` on purpose: no variables page |
| Padding mask | does not apply: no `VideoMILWrapper`; the model takes a list of 1 to 12 clips |
| Normalisation constants | does not apply: the model normalises inside its forward pass |
| `dicomUploadMax` equals the largest number of views | 12 and 12; `dicomUploadMin` is 1 |
| Order of the runs | sorted in `logic.py` (acquisition time), checked with shuffled uploads |
| Weights file and access | `model.safetensors` of the private Hugging Face repository, read with `hf_token` at build |
| Provenance | commit-pinned revision (`ab6d12f7aa6c547cfdf5b47d3517d95566f6de0c`) and weight SHA-256 in `data/model_info.json`, checked at build and by the tests |
| Official image | to build after merge from the merged `master` commit with the release workflow, then repoint and redeploy |
| Registered `outputMode` | a redeploy keeps the registered mode; JSON and HTML are both supported |

## Build and run

Run every command from the root of a clean checkout of `master`.

**1. Candidate image** (builds, verifies the manifest and answers `model-info` from a temporary container; nothing is
pushed without `--publish`):

```bash
python3 scripts/release-model.py inference-models/DeepCORO-JEPA \
  --image-repository heartwisehub/deepcoro-jepa --hf-token-file /secure/path/hf_token
```

**2. Start it and wait until it answers.** The web server needs a few seconds after `docker run` returns, so poll
instead of calling at once:

```bash
docker run -d --rm --gpus all --name deepcoro-jepa -p 127.0.0.1:8080:80 heartwisehub/deepcoro-jepa:2.1.0
for i in $(seq 1 60); do
  curl -sf http://127.0.0.1:8080/api/inference/model-info > /dev/null && break
  sleep 2
done
curl -sf http://127.0.0.1:8080/api/inference/model-info
```

**3. Time limit of one prediction: 5 minutes.** nginx in the image stops waiting for the model after 300 seconds, and
the PACS.AI backend's own client also gives up after 5 minutes, so a longer client timeout does not help. The model is
loaded on the first `/inference/predict` call, which is therefore the slowest one.

**4. Publish** from `master` (the workflow refuses any other ref, and refuses to overwrite a version that exists):

```bash
gh workflow run publish-model-image.yml --ref master -f model_directory=inference-models/DeepCORO-JEPA
```

**5. Deploy.**
- Model already registered in a workspace: an owner or administrator selects the published version in Workspace
  Settings (see `docs/model-image-release.md`). Do not run `scripts/deploy-model.sh` again for it: the script removes
  the existing model first, and that deletes its ingestion jobs and processing history.
- First registration only: `scripts/deploy-model.sh inference-models/DeepCORO-JEPA --register-only`.

Notes:
- GPU required: about 1.7 GB resident and up to 9.9 GB peak (largest MHI test studies, bf16, measured with v12).
  With v13 the peak over the 40 verification studies (up to 9 runs each) was 8.7 GiB allocated. Declared 11 GB.
  Those figures are memory allocated by PyTorch. For 2.0.0 the whole process was measured with `nvidia-smi` on the
  built image (RTX 3090, driver 570.124, MHI, 2026-11-15): 1.5 GiB after loading; 8.6 GiB during a 7-run study and
  13.1 GiB during a 12-run study (the 12 longest runs of a 37-run study, 98 to 225 frames); 13.6 and 14.8 GiB were
  seen after three different 7-run studies in one process, with v15 and with v13 weights (the allocator keeps
  memory between studies of different shapes). The declared peak was **11 GB** up to 2.2.14
  (`resources.peakMemoryMiB` 11000; for 2.3.0 and 2.3.1 see the next points):
  the PACS-AI gateway reserves the declared peak times `MODEL_GPU_MEMORY_RESERVATION_PERCENT` (150% on MHI, so
  16.5 GB), which covers the process totals above. Declaring the process total itself (16000) made the gateway refuse
  every prediction on a 24 GB card ("model peak exceeds schedulable GPU budget": 24000 MiB reserved against 20468
  schedulable), which is what happened on the first deployment of 2.0.0 on 2026-11-15.
- **Peak memory of 2.3.1: 11600 MiB declared.** This is the whole process, not the tensors alone: at most 11,000 MiB reserved by PyTorch plus about 510 MiB
  of CUDA context (development server; 11,446 MiB seen on three exams of 12 runs with this image's packages). At 150% the gateway reserves 17,400 MiB. Not measured on the MHI card yet.
- **Peak memory of 2.3.0: 12500 MiB declared.** The second mask decoder keeps one more set of full-view masks. Three predictions of 12 runs
  each (development server, memory allocated by PyTorch): 11,437 to 11,758 MiB with v26 against 9,626 to 10,051 MiB with v19. At 150% the
  gateway reserves 18,750 MiB, below the 20,468 schedulable on the 24 GB card. Not measured on the MHI card before the merge.
- **PyTorch build.** `requirements.txt` pins `torch 2.11.0+cu128` and `torchvision 0.26.0+cu128` (CUDA 12.8) since
  2.0.0; 1.1.2 to 1.4.1 pinned `2.14.1+cu130` (CUDA 13.0), which was run on an RTX PRO 5000 Blackwell with driver
  615.71 but needs a driver newer than the 570 series. The CUDA 12.8 build contains kernels up to Blackwell (sm_120)
  and runs on driver 570; it was run on an RTX 3090 with driver 570.124 (MHI) and, outside Docker, on an RTX PRO 5000
  Blackwell with driver 615 (same torch and torchvision builds, the model's `inference.py`).
  **Not bit-identical to the evaluated model.** The test metrics of v15 were computed with an NVIDIA build of
  PyTorch 2.14. On 24 validation studies with identical inputs and identical decoded frames, the CUDA 12.8 build
  gives a stenosis estimate that differs by 0.2 points in median, 1.4 at the 90th percentile and 15.5 at most
  (correlation 0.996; 0.995 for the probability of a significant lesion), and 16 of the 78 yes/no or category
  outputs compared across those studies differ: small numeric differences occasionally change a crop or mask
  decision and one segment then moves. Accuracy is unchanged: on 300 random validation studies the
  17-segment mean correlation with the report is 0.4933 with the CUDA 12.8 build against 0.4932 for the evaluated
  reference; per segment the estimate differs by 0.25 points in median, 2.9 at the 95th percentile, 6.4 at the 99th
  and 49 at most (dossier `v15/deployment/parity_cu128.json`, 2026-11-15). So this image is numerically close to
  the evaluated model, with equal accuracy on those studies; an individual reading can differ by a few points and
  rarely by much more. The test-set metrics were not recomputed with this build. On MHI, the v13 weights in this image reproduced three stored 1.4.1 results
  (PyTorch 2.5.1, CUDA 12.1) to the returned precision. Versions up to 1.1.1 pinned a CUDA 12.1
  build that does not run on Blackwell GPUs. The index, torch and torchvision lines must name the same build; a test
  checks it.
- No Docker image was built or run on the development server; steps 1 to 5 are written from the release scripts and
  `docs/model-image-release.md`.

## Tests

```bash
cd inference-models/DeepCORO-JEPA && python -m pytest -q tests
```

If the host Python has no pytest, use a virtual environment (the tests run on CPU):

```bash
cd inference-models/DeepCORO-JEPA && python3 -m venv /tmp/deepcoro-jepa-venv
/tmp/deepcoro-jepa-venv/bin/pip install -r requirements.txt pytest
/tmp/deepcoro-jepa-venv/bin/python -m pytest -q tests
```

The tests cover:
- video selection and order;
- DICOM to MJPG conversion;
- the display calibration: knots, T0, the category boundaries at the fitted half points, the CTO and flag rules,
  monotonicity, the JSON fields, the report and the diagnosis wording, for the v15 mapping and for the v13 one;
- stored results: a v13 result with display fields, a v13 result without them (1.2.0, 1.3.0) and a new v15 result
  each get their own mapping, header, calibration note and performance figures; the real 1.4.1 example renders byte
  for byte; a result of an unknown model version is refused;
- the v15 outputs: study-level lesion probabilities without a call, the model's dominance and its threshold, the
  caller's dominance keeping the schema, and the posterior LV branch never flagged, displayed or explained;
- that the vendored loader builds the v15 heads from the state dict, loads strictly and still loads a v13 state
  dict;
- the coronary side rules of 2.2.2 (`tests/test_side_territory.py`): the reported case (a second diagonal whose
  heaviest crop is on a Right Coronary run is drawn on its Left Coronary crop), a left segment with crops only on
  right runs ("No left coronary view · Aucune vue coronaire gauche"), right segments, the PDA with and without a
  dominance, runs of unknown side, the opposite-side share and its 50% warning, the "Series N · view label"
  caption, the greyed-out schema and "Not imaged · Non imagé" rows of a side without a run, stored 2.2.2 results,
  and the inference side masking on a stub model (no crop and attention 0 on the other side, unchanged when every
  run is allowed or when the segment's side has no run, the config flag);
- the final reading of 2.2.4 (`tests/test_final_reading.py`): each phrase, the rounding, the colour bands, proximal
  to distal order and merged branches in EN and FR, quiet and not-imaged vessels, left dominance, no probability in
  the reading, the switch, the compact report, the stored-reading check and a 2.2.3 result drawn byte for byte;
- the three states of 2.2.3 (`tests/test_possible_state.py`): the calibration table (validation provenance, every
  displayed segment, monotone in [0, 1], the validation anchors), severe / possible / not flagged against the shown %
  and the flag (left main at 50%, occluded, D2 / OM1 / distal LCx / ramus always possible when flagged), nothing else
  in the output changing, the switch, not assessed segments, the report (classes, chance in English and French,
  summary cards, label boxes inside the drawing), the diagnosis text, stored 2.2.2 results drawn byte for byte as
  before and the render-report checks;
- output postprocessing, the yes/no calls and the strict "above the threshold" rule, for stenosis, pressure and the
  three lesion findings;
- that every call follows the returned 6-decimal probability, and that the diagnosis and the report never print a
  probability on the wrong side of its threshold;
- that the model facts name the training run of the served weights;
- that a wrong or incomplete thresholds file or `Thresholds` block fails loudly;
- provenance and weight-hash verification;
- that the OpenAPI examples match `data/`;
- that the example response in `docs/examples/` is the one in the OpenAPI file, carries the v15 thresholds and
  display values, agrees with its own thresholds, and that its diagnosis and report are what this code writes.

## License

Copyright (c) 2024-2026 HeartWise-AI. The code of this folder and the model weights are licensed under
[CC BY-NC 4.0](../../LICENSES/CC-BY-NC-4.0.txt): non-commercial use with attribution. Commercial use requires written
permission from HeartWise-AI. How to attribute, earlier versions and third-party parts: [NOTICE.md](../../NOTICE.md).

`models/deepcoro_model/echojepa_src/` is EchoJEPA code (Meta Platforms, Inc.) and stays under the MIT License in that
folder.
