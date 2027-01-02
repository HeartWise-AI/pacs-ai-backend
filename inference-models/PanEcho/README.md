# PanEcho inference image

The production image downloads the official PanEcho v1.0 checkpoint and task metadata from
`CarDS-Yale/PanEcho` during the build. The source revision and SHA-256 fingerprints are fixed by
`data/model_info.json` and verified by `download_model.py`; ignored files under `content/` are not
part of the build context.

Build and verify a local candidate with the repository release tooling:

```bash
python3 scripts/release-model.py inference-models/PanEcho \
  --image-repository heartwisehub/pacs-ai-pan-echo \
  --hf-token-file /secure/path/hf_token
```

Official images are published only after merge through the protected `Publish inference model
image` workflow. The immutable semantic-version tag and registry digest identify the deployed
artifact; `latest` is optional and non-authoritative.

## View selection (1.2.0)

The image packages the EchoPrime 20-view classifier (MViT-v2-S). Its original Hugging Face
repository (`VoyagerWSH/20EchoViewClassifier`) is private and no longer reachable, so the Dockerfile
copies the checkpoint from the published image that packaged it, pinned by digest
(`heartwisehub/echo-prime_view-classifier@sha256:b2f785a4…`), and `download_model.py
--verify-view-classifier` fails the build unless its SHA-256 is
`5bf6010b17c945b44a8d8890baf02995bfb00ed932c5adbda031c2b4f5174af2` (same bytes as the team copy on
the NAS, `models/PanEcho/view_classifier/`). No token is needed. `config.json` sets
`view_classifier_required`, so the model refuses to load without it rather than predicting on every
clip.

For each request PanEcho:

1. keeps multi-frame clips (single frames and Doppler stills are dropped, as before);
2. skips the study with `TEE_NOT_SUPPORTED` when a clip's study/series description or protocol says
   TEE/ETO/trans-oesophageal, or its `TransducerData` names a TEE probe (e.g. Philips `X8-2t`);
3. classifies every clip on its own (per SOPInstanceUID, since 1.1.0) and keeps those classified as
   A2C, A4C, A5C, PLAX or PSAX, including their zoomed/LV/deep/AV variants (substring match);
4. skips the study with `NO_STANDARD_TTE_VIEWS` when no clip is kept (e.g. non-cardiac ultrasound),
   or `NO_VIDEO_CLIPS` when there is no multi-frame clip.

A skip is a normal answer: `predictions` is empty, `modelRecommendations` explains it in English and
French, and `viewSelection.status` is `skipped` with the `skipReason`. Request
`additionalMetadata` keyed by SOPInstanceUID or SeriesInstanceUID still overrides the classifier.

Every JSON result carries `viewSelection`:

```json
{"status": "used", "skipReason": null, "totalClips": 16, "clipsUsed": 9,
 "standardViews": ["A2C", "A4C", "A5C", "PLAX", "PSAX"],
 "viewCounts": {"A4C": 3, "PLAX": 2, "SUBCOSTAL": 2, "...": 0}, "usedViewCounts": {"A4C": 3, "...": 0},
 "method": "PanEcho view classifier",
 "classifier": {"name": "EchoPrime 20-view classifier (MViT-v2-S)", "sha256": "5bf6010b…"},
 "clips": [{"seriesNumber": 1, "instanceNumber": 3, "view": "A4C", "confidence": 0.97, "used": true}]}
```

Clips are named by series and instance number only, never by UID.

## Structured echo report (1.1.4)

The HTML report (and `structuredReport` in the JSON output) is a complete structured echo report built by
`utils/echo_report.py` from `data/echo_report_thresholds.json`:

- Sections in standard echo order: left ventricle (size, wall thickness, LVEF and systolic function, wall motion,
  diastolic function, LVOT), right ventricle, atria, valves (aortic, mitral, tricuspid, pulmonic), aorta,
  pericardium and other. Empty sections are omitted.
- In each section the measured SR values come first, then the AI estimates (labelled, with ± the mean absolute error
  against the MHI SR where known). Measured values are available when the study's echo SR (TID 5200) is sent with the
  request: `utils/echo_sr.py` is the study-service `echo-sr-measurements` parser (identical results on 8 MHI SR
  studies). SR measurements go to a section by their Finding Site (`srRouting`).
- The aortic valve is one subsection: the measured AS grade first, then the AI screening scores (the 1.1.3
  MHI-calibrated label, P(severe AS), P(any AS), AV Vmax AI estimate with the uncorrected value).
- The report ends with "Conclusion / Résultats pertinents": positive, actionable findings only, grouped by structure;
  measured abnormalities first, then AI findings above their released or calibrated threshold with the probability.
  The percentage is the probability of the class the line names: "Moderate or severe LV dilation" gives P(moderate or
  severe), without the mild class. Aortic stenosis gives P(any AS), named as such. A mild line also gives P(moderate or
  severe) when it is 20 % or more (`alsoNamed` in the thresholds file): "Mildly reduced LV systolic function (AI estimate,
  36 %; moderately or severely reduced: 35 %)". The item then has `moderateOrSevereProbability`.
  When the SR has a value for a finding, the measured grading wins; a disagreement with the AI is noted. Without any
  positive finding: "No significant abnormality detected" with its sources: "(measured + AI)" when at least one
  measured value was compared with a cut-off, "(AI only)" when none was, "(measured)" when no AI rule was evaluated.
  `structuredReport.conclusionSources` holds the same two facts. When neither contributed although the
  model ran, or the report code fails, `structuredReport` is null and `reportNotAssessed` holds `text` ("Not assessed: this
  report could not interpret any result"), `aiFlagged` (what the AI flagged, EN and FR) and `complete` (false when some AI
  result, or all of them, could not be read); the HTML page shows the same.
- The HTML page gives the class of an AI output in the words of the viewer, in English and in French ("Flagged · Signalé" for the class
  `1.0`), and `abnormalNotRetained` as a note under the conclusion, not as a finding. The JSON keeps the class of the model.
  A skipped study has neither `structuredReport` nor `reportNotAssessed`: `viewSelection.skipReason` says why.
- An incomplete report says so. When the measured values or some AI results could not be read, `noAbnormality` is
  false, the sentence is "Not assessed: the measured values of the study were not read" (or "some AI results could not be
  read"), and the optional field `incompleteText` (EN, FR) holds "Incomplete report: ...". The field is there whenever
  something was not read; the page draws it only below findings. `noAbnormalityText` is null beside a finding.
- Each fact is read once (`read_inputs`), from its numbers: the probabilities, values and measurements, with the cuts and
  thresholds of the thresholds file. Every other field that says the same (class, grade, call, threshold, summary, text) must
  be equal to what the numbers give. When one differs, or an output is missing, nothing of that result is shown and the
  report names it as not read. Sections, conclusion and notes are all built from what was read.
- The last step checks the finished report (`contradiction`) and the finished page (`checked_page`): one that says "no
  abnormality" beside an abnormal row, a note, or something that was not read is not returned.
- An abnormal AI estimate that is not kept stays in its section, and the conclusion says "Abnormal AI estimate(s) shown in the sections but not listed here: see the highlighted lines and any section notes"
  with `noAbnormality` false. Beside findings (since thresholds 2026-12-25.13) the same sentence is the last item of
  `structuredReport.conclusion` (`concept` "abnormalNotRetained", no structure in its `line`) when a highlighted row is not represented
  by a line, or when a section has a note. A line, of the AI or measured, represents a row of the same abnormality whose grade is not worse
  (`conclusionGrades`): a severe AI LVEF is represented by a severe measured one and by "Moderately or severely reduced LV systolic function", not
  by a mildly reduced one, also when that line gives P(moderate or severe). The grade of a number goes by its value as displayed (RV systolic
  pressure 46 and 61 mmHg, strain 14 and 10 %), without the gaps between the classes of the model. An LVEF above 72 % is never represented.
  An RV systolic pressure is compared with the line of the TR gradient; a high E/e' is not a diastolic dysfunction. A
  row is never represented when the measured value of its own quantity is normal. The item is also there when a result of
  1.1.2, without a calibrated label, has P(any AS) at or above the threshold of the calibration. A report without a model (`build_report(None, None, measured, sex)`) uses the
  measured values only; a model given with an empty result counts as not read.
- That item says which rows it points to and why (since thresholds 2026-12-26.1). `rows` is a list of `{structure, key, reason}`: `key` is the one
  of the row in `sections[].ai` (`aortic_stenosis_grade` or "Aortic valve stenosis" for the stenosis screening). `reason` is `worseThanLine` (the line of
  the same abnormality has a lower grade: an LVEF of 19.7 % beside "Moderately reduced LV systolic function"), `notListed` (no line represents the
  row) or `sectionNote` (a note of a section speaks of it: the measured value is normal). `detail` (en, fr) says the same in words, for the first five rows
  and "+N". `text` and `line` stay the sentence of 2026-12-25.13. Without a finding the sentence means every highlighted row and names none.
- What a reader has to accept: the thresholds version 2026-12-26.1 and, on that item only, the two new fields. A reader that shows text prints `detail`
  when it is there, else `line`. One that builds the report again and compares it (the viewer) builds both fields too. An unknown version must
  read "not assessed", so the readers are released before the model.
- IVC dilation, a pacemaker and mild pulmonary hypertension of EchoAlign are no finding: an exam with only these reads "No significant abnormality
  detected (AI only)". Whether they should be is an open clinical decision (`openDecisions` in the thresholds file, which no code reads).
- An RV systolic pressure of the AI at or above 46 mmHg, the lowest band that PanEcho `models/output_class_mapping.json`
  calls at least moderate, has no line in the conclusion. Its row is highlighted with "at or above 46 mmHg" and the conclusion
  says the sentence above, `noAbnormality` false. A normal measured TR gradient adds the discordance note, except when the
  measured IVC is dilated: the gradient is without the right atrial pressure (`aiHighlights.rvPressureBand`, `noNoteWith`).
- Any other number that PanEcho itself calls abnormal (the class in its text, as "4.3 cm (Mildly Dilated)") and that is no finding has
  the class in its row: "PanEcho class: Mildly Abnormal" (`aiHighlights.abnormalClass`). For LVEF, GLS, RV systolic pressure,
  TR gradient, RV S', TAPSE and E/e' the row is highlighted and the conclusion says the sentence above. The cut-offs of the
  volumes and dimensions are not indexed to body size, so they are no finding by themselves: their row is not highlighted,
  says "(cut-off not indexed to body size)" and the conclusion does not change. "Borderline", "Indeterminate" and the gap
  between two classes that are not abnormal (E/e' 8 to 9, GLS 17.9 to 18 %) are not abnormal. The LV diameters at diastole,
  wall thicknesses, LA diameter and aortic root have limits by sex; the model is not given the sex for them and always writes
  "Normal", so they have no such row. The aortic peak velocity has no class since 1.1.3.
- A normal class (LV size, LV systolic function, RV size, LA size) whose abnormal classes together are printed as 50 % or more
  is treated the same way: its row says "Normal; mild, moderate or severe dilation: 53 %". From 0.20, the probability of
  moderate or severe alone is printed beside "Normal"; this alone does not highlight the row or change the conclusion. Both are
  `aiHighlights.doubtfulNormal`. The text is in the new optional field `detail` (EN, FR) of the AI row.
- The predictions, diagnosis, asScreening and modelRecommendations fields are identical to 1.1.3. New JSON fields:
  `binaryProbabilities` (sigmoid of each binary head, P(class index 1)) and `structuredReport`.

Thresholds file: `echo_report_thresholds.json`, version **2026-12-26.1** (same file in PanEcho, EchoAlign, the PACS-AI viewer and CardioAgent).

| Finding (structure) | Measured value | Cut-offs (levels) | Reference |
|---|---|---|---|
| Mild LV dilation / Moderate LV dilation / Severe LV dilation (lv) | LVIDd (cm) | male: > 5.8, > 6.3, > 6.8; female: > 5.2, > 5.6, > 6.1 | ase2015 |
| LV dilation (end-diastolic volume index) (lv) | LVEDV index (mL/m²) | male: > 74; female: > 61 | ase2015 |
| Mild LV hypertrophy (wall thickness) / Moderate LV hypertrophy (wall thickness) / Severe LV hypertrophy (wall thickness) (lv) | max wall thickness (cm) | male: > 1.0, > 1.3, > 1.6; female: > 0.9, > 1.2, > 1.5 | ase2015 |
| Mildly reduced LVEF / Moderately reduced LVEF / Severely reduced LVEF (lv) | LVEF (%) | < 50, < 40, < 30 | ase2015 |
| Reduced global longitudinal strain (lv) | GLS (%) | < 16 | ase2015strain |
| Regional wall motion abnormality (lv) | WMSI () | > 1.0 | ase2015 |
| Elevated E/e' (> 14): raised LV filling pressure likely (lv) | E/e' () | > 14 | ase2016 |
| LVOT gradient ≥ 30 mmHg (obstruction) / LVOT gradient ≥ 50 mmHg (significant obstruction) (lv) | LVOT peak gradient (mmHg) | ≥ 30, ≥ 50 | acc2020hcm |
| RV systolic dysfunction (TAPSE < 1.7 cm) (rv) | TAPSE (cm) | < 1.7 | ase2015 |
| RV systolic dysfunction (S' < 9.5 cm/s) (rv) | RV S' (cm/s) | < 9.5 | ase2015 |
| RV dilation (basal diameter > 4.1 cm) (rv) | RV basal diameter (cm) | > 4.1 | ase2015 |
| Mild LA enlargement / Moderate LA enlargement / Severe LA enlargement (la) | LAVI (mL/m²) | > 34, > 41, > 48 | ase2015 |
| RA enlargement (area > 18 cm²) (ra) | RA area (cm²) | > 18 | rudski2010 |
| Dilated IVC (> 2.1 cm): raised RA pressure possible (ra) | IVC (cm) | > 2.1 | rudski2010 |
| Aortic stenosis (aortic valve) | AV Vmax, mean gradient, AVA (echo-sr asGrading) | mild Vmax 2.6–2.9 m/s; moderate Vmax 3.0–3.9 or MG 20–39 mmHg; severe Vmax ≥ 4.0 or MG ≥ 40; AVA < 1.0 cm² with non-severe gradients = discordant | ase2017as |
| Short AR pressure half-time (< 200 ms): severe aortic regurgitation possible (av) | AR pressure half-time (ms) | < 200 | ase2017regurg |
| Elevated mitral mean gradient (≥ 5 mmHg): mitral stenosis possible / High mitral mean gradient (≥ 10 mmHg): severe mitral stenosis possible (mv) | MV mean gradient (mmHg) | ≥ 5, ≥ 10 | ase2009stenosis |
| Elevated TR gradient (> 35 mmHg): pulmonary hypertension possible / High TR gradient (> 50 mmHg): pulmonary hypertension likely (tv) | TR peak gradient (mmHg) | > 35, > 50 | rudski2010 |
| Pulmonic valve gradient ≥ 36 mmHg (moderate stenosis range) / Pulmonic valve gradient ≥ 64 mmHg (severe stenosis range) (pv) | PV peak gradient (mmHg) | ≥ 36, ≥ 64 | ase2009stenosis |
| Dilated aortic root (≥ 4.0 cm) / Dilated aortic root (≥ 4.5 cm) / Aortic root aneurysm (≥ 5.0 cm) (aorta) | Aortic root (cm) | ≥ 4.0, ≥ 4.5, ≥ 5.0 | esc2024aorta |
| Dilated ascending aorta (≥ 4.0 cm) / Dilated ascending aorta (≥ 4.5 cm) / Ascending aortic aneurysm (≥ 5.0 cm) (aorta) | Ascending aorta (cm) | ≥ 4.0, ≥ 4.5, ≥ 5.0 | esc2024aorta |

Sex-specific cut-offs use the male values when the patient sex is unknown. Values are graded as displayed (rounded). AI findings count as positive at the model's released threshold (PanEcho: 0.5 for binary heads, the called class for multi-class heads, the MHI-calibrated AS label from 1.1.3; EchoAlign: the authors' released thresholds and grade cuts); AI regressions use the same cut-offs as the measured values. No treatment or drug content.

Possible values (since 2026-12-25.11, `plausibleRanges`). A measured value or an AI estimate outside its range is not read: it is
left out, the report never says "no abnormality", and it names the value ("impossible value left out: AV Vmax -4.6 m/s"; new
optional field `structuredReport.impossibleValues`). The ranges are wide on purpose: they are for corrupt numbers, not for
rare patients. A measured value in another unit than the one of its quantity, after the conversions of `utils/echo_sr.py`, is not
read either, nor is any measurement in a unit that is not in `plausibleRanges.units`.

The sign of a measurement that has no range of its own (`plausibleRanges.sign`; since 2026-12-25.12, by its kind since 2026-12-25.13).
The code of the measurement (`codes`: LOINC) says what it is, else its unit, else its name; only a difference, a score and a blood pressure go by name before
the unit. The kinds:
- signed, can be negative or 0: a velocity (m/s, cm/s), its integral, a displacement, a slope, an acceleration, dP/dt, a strain or strain
  rate, an angle, a difference (change, variation, delay, "Ar-A Duration", "T(E-e')").
- absent, never negative, can be 0: a pressure or gradient; a regurgitation, jet, PISA, vena contracta, effusion, defect or IVC (`canBeZero`, by
  name or site) and any flow that the SR calls regurgitant or retrograde.
- present, never negative and never 0: a dimension, area, volume, mass, heart rate, cardiac output or index, time interval, ratio, ejection
  fraction, fractional shortening or area change, antegrade flow. A value that the page would print as 0 counts as 0.

A value that cannot be is impossible: left out and named, as above. When neither the code, the unit nor the name says whether a negative value
or a 0 can be ("Other" -3 cm, a volume flow of 0 without a direction), or when it is real but not of a normal exam (a wall that thins, a vein that
widens in inspiration), the value is shown in its section and the exam is not called normal: "negative or zero value not verified: Other -3 cm"
(in `noAbnormalityText` or `incompleteText`; new optional field `structuredReport.uncertainValues`, with the items of `impossibleValues`).
An item for a measurement without a range of its own also has the `code`, `site` and `flowDirection` of the SR when they are there, as
its row would: the sign was judged by them.
A measurement that no page shows (Patient, Unspecified) is not checked. An IVC of 0 cm (collapsed) is read.
The rows stored up to 0.1.12 have no code and no direction of the flow. Neither is guessed from the label: a 0 that a regurgitation could have
is "not verified" there, unless the unit or the name of the measurement clears it. A negative value goes by unit and name. Those rows can be in
a unit that is not read since: mm, mm/s, m and s have a limit for them (`plausibleRanges.earlierUnits`); a value in any other unit is drawn as it was. Without a unit the limit is 1000 whatever the name, and
a negative value or a 0 that the name does not explain is not verified. In s and m a value counts as 0 below 0.0005.
A result with an output that is not of the model is not read at all, also when it is new: "Not assessed", never "no abnormality".
`plausibleRanges.before` has the rules of 2026-12-25.12, with which a report stored by PanEcho 1.3.3 or EchoAlign 0.1.13 is compared.

| Quantity | Range |
|---|---|
| LVEF | 1–100 % |
| GLS (either sign when measured; the output of PanEcho has none) | 0.1–50 % |
| LVIDd | 1–15 cm |
| LVIDs (AI estimate only) | 0.5–15 cm |
| LVEDV | 10–1500 mL |
| LVESV (AI estimate only) | 2–1500 mL |
| LV stroke volume (AI estimate only) | 2–500 mL |
| IVSd | 0.2–6 cm |
| LVPWd | 0.2–6 cm |
| WMSI | 1–5 |
| LVOT peak gradient | 0.1–400 mmHg |
| LVOT diameter | 0.5–5 cm |
| LVOT VTI | 1–150 cm |
| LVOT Vmax | 0.05–12 m/s |
| E/e' | 0.5–150 |
| septal e' | 0.3–60 cm/s |
| lateral e' | 0.3–60 cm/s |
| mitral E | 0.05–6 m/s |
| mitral A | 0.05–6 m/s |
| mitral E/A | 0.05–30 |
| MV mean gradient | 0.1–100 mmHg |
| TAPSE | 0.1–6 cm |
| RV S' | 0.5–60 cm/s |
| RV basal diameter | 0.5–15 cm |
| RV systolic pressure (AI estimate only) | 1–250 mmHg |
| pulmonary artery pressure (AI estimate only) | 1–250 mmHg |
| LA dimension (AI estimate only) | 0.5–20 cm |
| LA volume | 2–3000 mL |
| LAVI | 1–1500 mL/m² |
| RA area | 1–300 cm² |
| RA length (AI estimate only) | 0.5–25 cm |
| IVC | 0–6 cm |
| AV Vmax | 0.1–12 m/s |
| AV mean gradient | 0.1–250 mmHg |
| AV peak gradient | 0.1–400 mmHg |
| AV VTI | 1–300 cm |
| AVA | 0.05–15 cm² |
| AVA (VTI) | 0.05–15 cm² |
| AVA (Vmax) | 0.05–15 cm² |
| AVA (planimetry) | 0.05–15 cm² |
| AR pressure half-time | 10–5000 ms |
| TR peak gradient | 0.5–250 mmHg |
| TR Vmax | 0.1–8 m/s |
| PV peak gradient | 0.1–300 mmHg |
| Aortic root | 0.5–20 cm |
| Ascending aorta | 0.5–20 cm |
| BSA | 0.3–5 m² |
| Any other SR measurement (shown only) | magnitude up to a limit per unit (`plausibleRanges.units`); without a unit, only a ratio or a score, up to 1000 (`withoutUnit`); its sign and 0 by `plausibleRanges.sign` |

The estimates of the models have a lower limit (since 2026-12-25.13, `plausibleRanges.aiMax`): 12 cm for a chamber (LVIDd, LVIDs, RV basal
diameter, LA dimension, RA length), 8 cm for the aortic root, 8 m/s for AV Vmax, 200 mmHg for a pressure, the TR gradient and the AV mean
gradient, 256 mmHg for the AV peak gradient (8 m/s). A measured value keeps the range of the table.
The rows "AI estimate only" are not applied to the SR: the same measurement in an SR is only shown, and has the limit of its unit.

References:

- `ase2015`: Lang RM et al. Recommendations for cardiac chamber quantification by echocardiography in adults: an update from the ASE and the EACVI. J Am Soc Echocardiogr 2015;28:1-39.
- `ase2016`: Nagueh SF et al. Recommendations for the evaluation of left ventricular diastolic function by echocardiography: an update from the ASE and the EACVI. J Am Soc Echocardiogr 2016;29:277-314.
- `ase2017as`: Baumgartner H et al. Recommendations on the echocardiographic assessment of aortic valve stenosis: a focused update from the EACVI and the ASE. J Am Soc Echocardiogr 2017;30:372-392.
- `ase2017regurg`: Zoghbi WA et al. Recommendations for noninvasive evaluation of native valvular regurgitation: a report from the ASE. J Am Soc Echocardiogr 2017;30:303-371.
- `ase2009stenosis`: Baumgartner H et al. Echocardiographic assessment of valve stenosis: EAE/ASE recommendations for clinical practice. J Am Soc Echocardiogr 2009;22:1-23.
- `rudski2010`: Rudski LG et al. Guidelines for the echocardiographic assessment of the right heart in adults: a report from the ASE. J Am Soc Echocardiogr 2010;23:685-713.
- `acc2020valve`: Otto CM et al. 2020 ACC/AHA guideline for the management of patients with valvular heart disease. Circulation 2021;143:e72-e227.
- `acc2020hcm`: Ommen SR et al. 2020 AHA/ACC guideline for the diagnosis and treatment of patients with hypertrophic cardiomyopathy. Circulation 2020;142:e558-e631.
- `esc2022ph`: Humbert M et al. 2022 ESC/ERS guidelines for the diagnosis and treatment of pulmonary hypertension. Eur Heart J 2022;43:3618-3731.
- `esc2024aorta`: Mazzolai L et al. 2024 ESC guidelines for the management of peripheral arterial and aortic diseases. Eur Heart J 2024;45:3538-3700.
- `ase2015strain`: Voigt JU et al. Definitions for a common standard for 2D speckle tracking echocardiography: consensus document of the EACVI/ASE/Industry Task Force. J Am Soc Echocardiogr 2015;28:183-193.


## Changelog

- 1.3.5: report only; predictions, thresholds, calls, highlighted rows and the lines of the findings as in 1.3.4. The item of the conclusion that
  points to highlighted rows without a line names them and says why (`rows`, `detail`).
- 1.3.4: report only; predictions, thresholds and calls as in 1.3.3. Beside findings, the conclusion ends with "Abnormal AI
  estimate(s) shown in the sections but not listed here..." when a section has a note or no line represents a highlighted row. AI estimates that no
  patient can have are not read (`plausibleRanges.aiMax`). The sign and the zero of a measurement that is only shown are judged by what it
  is (`plausibleRanges.sign`), and one that nothing explains is shown and named (`uncertainValues`). `POST /inference/render-report` draws a
  stored result (1.3.3 and later), a skipped study and an error of the model, and refuses (422) a result that is damaged or of another model;
  before, the model did not declare `capabilities.renderReport` and api-pacs answered 404.
- 1.3.3: report only; predictions, thresholds, calls and the lines that appear are as in 1.3.2. A mild line also gives P(moderate or severe) when it is 20 % or more (new optional field `moderateOrSevereProbability` of the conclusion item). `read_inputs` derives each fact once from its probabilities, values or measurements, and every other field that says the same must be equal to it; a number that no patient can have (`plausibleRanges`) is not read (`impossibleValues`). A report whose measured values or AI results could not be read never says "no abnormality": it says "Not assessed: ..." or, beside a finding, "Incomplete report: ..." (`incompleteText`). An abnormal AI estimate that is no finding also takes that sentence away: "Abnormal AI estimate(s) shown in the sections but not listed here: see the highlighted lines and any section notes" (`abnormalNotRetained`). That is so of a result that a normal measured value overrules, of an RV systolic pressure of 46 mmHg or more, of an LVEF, GLS, RV systolic pressure, TR gradient, RV S', TAPSE or E/e' that PanEcho itself calls abnormal, and of a normal class of LV size, LV systolic function, RV size or LA size when the abnormal classes together are printed as 50 % or more (`aiHighlights`; the row is highlighted and has a `detail`). No discordance note is written for the pressure when the measured IVC is dilated: the TR gradient is without the right atrial pressure. `contradiction` and `checked_page` check the finished report and page; a page that cannot be drawn says "Not assessed", never an HTTP error. `reportNotAssessed` lists regression findings (LVEF 25 %), the bicuspid cut-off, and the model's own labels when the thresholds file cannot be read; `complete` is false when no AI result could be read. The shared code reads `viewSelection.skipReason`. Thresholds file 2026-12-25.12. No `sameOutputsAs`: the stored text changes.
- 1.3.2: report percentages only; predictions, thresholds, calls and the lines that appear are as in 1.3.1. A conclusion line for LV size, LV systolic function, RV size or LA size gives the probability of the class it names. Versions 1.1.4 to 1.3.1 gave P(mild) + P(moderate or severe) for both lines, e.g. 73 % where 38 % is right. The field `probability` of the conclusion item changes with it. Results stored by earlier versions are not changed, and PanEcho has no endpoint that draws a stored result again: the class probabilities are in their `predictions`. No `sameOutputsAs`: the stored text changes.
- 1.3.1: report wording only; predictions, thresholds and calls as in 1.3.0. A conclusion without a finding names only the sources that contributed: "(AI only)" when no measured value was compared with a cut-off, where 1.3.0 said "(measured + AI)". New field `structuredReport.conclusionSources`; `hasMeasured` is true only when a measured value is shown or graded; `noAbnormalityText` is null beside a finding; a report that cannot be built is null, with "not assessed" and what the AI flagged in the new field `reportNotAssessed`; measurements that break the report no longer remove the AI findings. Results stored by earlier versions are not changed. No `sameOutputsAs`: the stored text changes.
- 1.3.0: 1.1.5 plus the 1.2.0 view filter (released from the 1.1.x line, which carries the AS calibration, the structured report and the bicuspid cut-off that master's 1.2.x never had). The image ships the pinned EchoPrime 20-view classifier, so PanEcho predicts only from A2C/A4C/A5C/PLAX/PSAX clips, skips TEE and studies without a standard TTE view with an explicit reason (`viewSelection.skipReason`), and returns `viewSelection`. Predictions change for most studies; the AS screening, structured report and thresholds are unchanged.
- 1.1.4: presentation only, outputs identical to 1.1.3. Structured echo report (see above): sections in echo order, measured SR values first, the aortic valve as one subsection, conclusion of positive findings by structure; new JSON fields `binaryProbabilities` and `structuredReport`.
- 1.1.3: MHI aortic stenosis calibration (panecho-calib). The AVStenosis and AVPkVel heads use the upstream-aligned input (`utils/upstream_preprocess.py`): crop to the 2D ultrasound regions from SequenceOfUltrasoundRegions, square pad, 224 with the correct aspect, 4 evenly spaced 16-frame clips per video with the logits averaged, then probabilities averaged per study, as the PanEcho authors evaluated. The label (`models/as_calibration.json`, `utils/as_calibration.py`) is `Significant AS likely` when P(Mild|Moderate)+P(Severe) >= 0.2935, else `No significant AS suspected`, labelled as MHI-calibrated screening, not a diagnosis. The AV peak velocity is corrected (2.6045 x raw - 2.7346) and the raw value is kept as `Aortic valve peak velocity (uncorrected)`. `asScreening.calibrated` carries the label and thresholds. Fitted on 235 MHI development studies; locked test of 157: sensitivity 0.81 for moderate or severe AS, specificity 0.91 against echos without AS, velocity MAE 1.04 -> 0.68 m/s. The other 38 heads keep the 1.1.x input and are unchanged: the upstream-aligned input made LVEF, IVSd, LVPWd, LVEDV and LA diameter slightly worse against the MHI SR. Built on 1.1.2 (#609), with no view classifier.
- 1.1.2: aortic stenosis is presented as a screening score, not a diagnosis. PanEcho reads the 2D clips only (no continuous-wave Doppler) and on MHI read severe AS (measured Vmax 3.9-4.8 m/s, TAVI patients) as none or mild at argmax, with the AV peak velocity shrunk towards the training mean (severe AS predicted at about 2.5 m/s). The `diagnosis` value of "Aortic valve stenosis" is now `Screening score, not a diagnosis: P(severe AS) x.xx, P(any AS) x.xx` (P(any AS) = P(Mild|Moderate) + P(Severe); head order Mild|Moderate, None, Severe), "Aortic valve peak velocity" is labelled `AI estimate, under-estimates severe AS` instead of a Normal/stenosis category, the JSON output carries `asScreening` (`pSevere`, `pAny`, `pMildModerate`, `pNone`, `avVmaxEstimate`, `note` en/fr), the HTML report shows them in an "Aortic stenosis screening (AI)" section outside the normal/abnormal counts, and AS no longer drives the recommendation text. `predictions` (raw head outputs), the weights and the other 38 outputs are unchanged.
- 1.1.1: security patch of 1.1.0 only. torch 2.8.0 -> 2.13.0 and torchvision 0.23.0 -> 0.28.0 (cu126 wheels); the other direct dependencies are pinned to the versions the 1.1.0 image already had. Same weights as 1.1.0. torchvision 0.28 resizes uint8 frames with a native kernel that differs by one grey level from 0.23 on about 12% of pixels (LV volumes moved by up to 0.15 mL), so the transform now does the resize the way 0.23 did (float, antialias, rounded): preprocessing is bit-identical to 1.1.0 and predictions are unchanged (side-by-side numbers in the PR). Does not include the 1.2.0 view-classifier changes.
- 1.2.0 (master only, superseded by 1.3.0): ships the pinned view-classifier checkpoint, so the per-clip view filter runs: PanEcho predicts only from A2C/A4C/A5C/PLAX/PSAX clips, skips TEE and studies without a standard TTE view with an explicit reason, and returns `viewSelection`. Predictions change for most studies.
- 1.1.0: the view classifier's results are kept per clip (SOPInstanceUID) instead of per series. Echo studies that store every clip in one series used to take the last clip's view for all clips, so the view filter kept or dropped the whole study by that one view. Predictions change for those studies. Includes the unreleased 1.0.4 changes below.
- 1.0.4: `read_body` reserves at most 64 MiB from `Content-Length` and grows as bytes arrive (PR #520); model-info reports the runtime `PACS_AI_MODEL_VERSION` (PR #526). Predictions unchanged.

## Request handling and performance (1.0.3)

A heavy echo study reaches `POST /inference/predict` as about 2 GB of JSON. Since 1.0.3 the
endpoint reads the body into one buffer, keeps the base64 payloads out of the JSON parser
(`utils/fast_request.py`), decodes each instance once, and decodes only the 16 frames PanEcho
samples from each 8-bit clip. Predictions are unchanged. Every request logs its stage timings:

```text
PanEcho request: 1835 MiB received in 3.9s, parsed in 0.3s
PanEcho predict timings: base64=0.5s dicom_parse=0.5s pixel_decode=0.4s clip_transform=0.6s model_forward=0.9s total=3.0s
```

The model loads without network access: the released checkpoint supplies every backbone tensor,
so the ImageNet initialisation is no longer downloaded and an incomplete checkpoint is rejected.

JPEG-LS input (transfer syntaxes 1.2.840.10008.1.2.4.80/.81) is decoded with the CharLS plugin
(`pyjpegls`) and gives the same pixels and predictions as uncompressed input. Decoding costs
about 10 ms per frame, so a JPEG-LS study is smaller to transfer but slower for the model than
the same study sent uncompressed.

`nginx.conf` allows 1800 s for the upstream response; with the 60 s default nginx answered 504
on long studies while the model was still computing.
