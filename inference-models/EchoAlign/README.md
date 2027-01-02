# EchoAlign

> EchoAlign weights and code are CC BY-NC 4.0: non-commercial use with attribution.

EchoAlign is an echocardiography vision-language foundation model by Ahmed Aly, Darya Taratynova,
Lotfi Abdelkrim Mecharbat, Roman A. Sandler, Joseph Z. Sokol, Joshua Penn, Klaus H. Maier-Hein,
Numan Saeed and Mohammad Yaqub (MBZUAI BioMedIA, with iCardio.ai and DKFZ).

- Paper: https://arxiv.org/abs/2611.27517
- Code: https://github.com/BioMedIA-MBZUAI/EchoAlign (package copied in `models/echoalign/` from commit 7f0d78a)
- Weights and probes: https://huggingface.co/EchoAlign/EchoAlign, revision `7ceeb3e3e3dc342b4e36ecf0312a50edb120adde`
- License: [CC BY-NC 4.0](https://creativecommons.org/licenses/by-nc/4.0/) for code and weights.

The weights are not in git. `download_model.py` fetches `EchoAlign.pt` and the released probes from Hugging Face at the
pinned revision and checks every file's sha256 during the Docker build.

## What the container does

- Input: a transthoracic echo study (DICOM, `seriesInstanceImages`), as for PanEcho. TEE and non-image instances are skipped.
  By default only multi-frame clips are used, which is the set PanEcho receives. `additionalMetadata.instanceSelection: "all"`
  also uses still images (the developers' MIMIC evaluation did this).
- Each clip: 16 frames at 24 fps, crop to the DICOM ultrasound regions, square pad, 224 px, then the TimeSformer clip encoder.
- Study: EchoAlign's study transformer pools all clips into 13 vectors, then a PCA embedding of 832 numbers.
  The 53 released linear probes are applied with the developers' thresholds and grade cuts. No view classifier.
- Output (JSON): AS grade and P(severe), P(moderate or severe), AV Vmax / mean / peak gradient estimates, LVEF,
  AR/MR/TR grades, every head (`allHeads`), zero-shot scores, and per-clip AS/Vmax/EF.

## PACS-AI policy

- Registered as "EchoAlign" (0.1.8 onward; "EchoAlign (research use only)" before). Visible like any other model.
- Runs on demand, and automatically when its gateway ingestion job is RUNNING.
  Guards for automatic runs: a request above 16 GiB (`ECHOALIGN_MAX_REQUEST_BYTES`) or a study with more than
  200 usable clips (`ECHOALIGN_MAX_CLIPS`) is skipped with `STUDY_TOO_LARGE`; one inference at a time.
  Skips (TEE_NOT_SUPPORTED, NO_VIDEO_CLIPS, STUDY_TOO_LARGE) are successful results with `predictions.skipReason`.
- The viewer shows EchoAlign with the PanEcho template (PACS-AI #591); the HTML report uses PanEcho's layout.

## Structured echo report (0.1.6)

The HTML report (and `structuredReport` in the JSON output) is the same structured echo report as PanEcho 1.1.4,
built by `utils/echo_report.py` from `data/echo_report_thresholds.json` (shared with PanEcho, the viewer and
CardioAgent):

- Sections in standard echo order: left ventricle, right ventricle, atria, valves (aortic, mitral, tricuspid,
  pulmonic), aorta, pericardium and other. Measured SR values first (SR instances sent with the study, or
  `measured` in the `/inference/render-report` body), then EchoAlign's estimates with ± the mean absolute error
  against the MHI SR where known.
- The aortic valve is one subsection: the measured AS grade first, then P(severe AS), P(any AS), the released
  ≥ moderate classifier and the AV Vmax estimate.
- Conclusion / Résultats pertinents at the end: positive findings only, by structure; measured first, then
  EchoAlign findings at the authors' released thresholds with the probability; measured values win when present.
  The percentage of a graded line sums the grades it names, e.g. "Moderate LV dilation (AI estimate, P(moderate or
  severe) 60 %)": the grade comes from the expected grade, so its own probability can be below that of a worse one.
- Without a finding (0.1.11): "No significant abnormality detected" with its sources: "(measured + AI)" when at least one
  measured value was compared with a cut-off, "(AI only)" when none was, "(measured)" when no AI rule was evaluated.
  `structuredReport.conclusionSources` holds the same two facts. When neither contributed although the
  model ran, or the report code fails, `structuredReport` is null and `reportNotAssessed` holds `text` ("Not assessed: this
  report could not interpret any result"), `aiFlagged` (what the AI flagged, EN and FR) and `complete` (false when some AI
  result, or all of them, could not be read); the HTML page shows the same.
- The HTML page gives the class of an AI output in the words of the viewer, in English and in French ("Flagged · Signalé" for
  `called`), and `abnormalNotRetained` as a note under the conclusion, not as a finding. The JSON keeps the class of the model.
  A skipped study has a `structuredReport` with `aiSkipped`, also when it was refused for its size (0.1.13);
  with more than 200 clips, an SR that comes after them is read too.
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
  by a mildly reduced one, also when that line gives the chance of a worse class. The grade of a number goes by its value as displayed, without
  the gaps between the classes of the model. An RV systolic pressure is compared with the line of the TR gradient; a high E/e' is not a diastolic dysfunction. A
  row is never represented when the measured value of its own quantity is normal. The same holds for `asScreening.flagged`. A report without a model (`build_report(None, None, measured, sex)`) uses the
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
- `/inference/render-report` draws a result stored by 0.1.10 or earlier (no `conclusionSources`) with the wording of
  that time. The labels, classes and margins of the AI rows are in the words of the viewer; the rest of the page is byte for byte the same (also a study that 0.1.11 or 0.1.12 refused for its size: its measured rows). For a newer result without `measured` in the body, the report is
  built again from the outputs of the model and the measured rows of its stored `structuredReport`, with its patient sex. It
  is drawn when it is equal to the stored one, which gives the page of the prediction; otherwise the answer is 422 (0.1.13).
  A stored report that shows a value now called impossible (an estimate above `aiMax`, or a measurement that is only shown: a negative
  size, a deceleration time of -180 ms) is compared in the same way and then drawn with the rules of today, without the value, which it
  names: it no longer says "no abnormality", and has the thresholds version of today (0.1.14). The same for a value whose sign or 0 nothing
  explains (`uncertainValues`): it stays on the page and is named. A graded measurement of 0.1.11 or 0.1.12 that is impossible is still refused.
  `sex` in the body counts only with `measured`.
- Up to 0.1.12 an ejection fraction or LAVI without a site in the SR was graded and had no row in the report. When that is the
  only difference, the page is drawn from the rest: "measured values not verifiable in this stored report", with the name of
  the value when the stored report named it and "abnormal value in the stored report" when it was abnormal, never its number.
  The AI findings that the value had overruled are listed again, and the page never says "no abnormality". Any other difference is 422.
- A result of 0.1.10 or earlier whose stored conclusion has a measured finding, sent without `measured`, is drawn with
  "the measured values of the study were not read". Before 0.1.13 that finding was missing from the page without a word. The same
  when its measured rows, the computed ones included, hold a value that cannot be, that nothing explains or that cannot be read, whatever
  thresholds version the report gives (0.1.14). An output that is not of the
  model is refused (422) in a result of any version (0.1.14).
  A study that was not run is no longer called normal when no measured value was graded.
- An SR sent with a transesophageal study no longer turns `TEE_NOT_SUPPORTED` into `NO_VIDEO_CLIPS` (0.1.11).
- `/inference/render-report` accepts `{"result": ..., "measured": <echo-sr-measurements/1 result>, "sex": "F"|"M"}`
  (`measured` and `sex` optional).
- Predictions are identical to 0.1.5. 0.1.5 (built and published, not deployed) is included: TEE, no-clip and
  too-large studies are successful results with `skipReason`.

Known limits: `rvsp`, `pa_pressure`, `transaortic_peak_velocity` and `aortic_root_dimension` stay in a narrow range across exams,
whatever the patient (observed on the stored results of one site; the released weights give the same picture without any exam). A
pressure, velocity or diameter of these outputs is not a measurement, and no cut-off can be applied to it. `lavi` tends high; its
row is only shown, and LA enlargement is from `la_enlargement_grade`. Since 0.1.13 their rows
say "this output stays in a narrow range across exams; do not read it as a measurement" (`aiHighlights.notAnEstimate`; for
the velocity `asScreening.vmaxDetail`), have no error band, are never highlighted and change nothing in the conclusion. The numbers
stay in the JSON. No rule of the report uses them: the stenosis finding is from `aortic_stenosis_classification`, the highlighted
grade from `aortic_stenosis_grade`, the dilated root from `aortic_root_dilation`, pulmonary hypertension from
`pulmonary_hypertension_grade`.

Thresholds file: `echo_report_thresholds.json`, version **2026-12-26.1** (same file in PanEcho, EchoAlign, the PACS-AI viewer and CardioAgent).
0.1.15 ships this version of the file: the names of the rows that a conclusion points to are new, every rule is the one of 0.1.14. In 0.1.14 (2026-12-25.13), predictions, cut-offs, calls and the lines of the findings are as in 0.1.13. What differs is the last
item of a conclusion that leaves a highlighted row or a note out, the impossible estimates (`plausibleRanges.aiMax`, below), and the sign and
the 0 of a measurement that is only shown (`plausibleRanges.sign`, below). A result of 0.1.13 is still drawn as it was, but for the words of the AI rows and the place of the note, unless it holds an estimate
or a measurement that is now impossible or not verified.
0.1.13 shipped 2026-12-25.12; predictions, cut-offs, calls and the lines of the findings are as in 0.1.12. For a
result that is read in full and has no abnormal AI estimate outside the conclusion, the conclusion is the one of 0.1.12 too. What
differs then: the text and the missing error band of the four rows above (`detail`, `band` null, `asScreening.vmaxDetail`,
`vmaxBand` null), the source of each measured row (`code`, `method`, `summaryKeys`...) and `bodySurfaceArea` of a computed one, a row for an LVEF or LAVI
without a site, the French space before a colon, `structuredReport.thresholdsVersion` and the foot of the page. No `sameOutputsAs`:
its check compares the whole JSON result and that field is in it.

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

Since 0.1.13 a measured row stores the source of its measurement (`code`, `method`, `flowDirection`, `cardiacPhase`, `mode`, `view`,
`summaryKeys`) and a computed row its `bodySurfaceArea`. A stored report is drawn only when its measured values are in its rows:
no value is taken from its sentences. Up to 0.1.12 an ejection fraction or LAVI without a Finding Site in the SR had no row: such a
report is drawn as "measured values not verifiable in this stored report" (above); since 0.1.13 the value has a row.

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


## MHI evaluation (2026-11-27, nothing fitted on MHI data)

The study set was 54 transthoracic studies with structured-report truth: 5 severe AS, 12 any AS, and 6 with LVEF < 40. Four of them are TAVI patients.

| Metric | PanEcho live | EchoAlign (same clips) |
|---|---|---|
| Severe AS AUROC | 0.94 (0.84-1.00) | 0.94 (0.83-1.00) |
| Any AS AUROC | 0.95 (0.88-0.99) | 0.95 (0.88-0.99) |
| Severe AS called by the model's own rule | 0/5 | 0/5 |
| Severe AS graded at least moderate | – | 3/5 (specificity 48/49) |
| AV Vmax r / MAE / slope | 0.80 / 0.56 / 0.32 | 0.79 / 1.10 / 0.12 |
| LVEF < 40 AUROC | 0.96 | 0.96 |

EchoAlign did not call any of the 4 TAVI patients severe. It graded 2 of them moderate, 1 mild and 1 normal. Its AV Vmax
estimate is compressed toward the middle of the range: severe AS comes out at about 2.9 m/s. Use the measured Doppler values.
