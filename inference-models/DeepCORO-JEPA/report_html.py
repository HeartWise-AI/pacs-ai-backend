"""HTML report of DeepCORO-JEPA: the 18 segments drawn on a coronary schema (Schéma coronaire), plus the LAD
physiology, lesion thresholds and per-vessel detail. Pure Python (no torch), so it renders from a JSON response.

The schema follows the coronary dominance given in the request metadata (study majority of the angiogram
classifier); without it the tree is drawn right dominant and the report says the dominance was not provided. The
model's own dominance estimate (v15 on, `model_dominance`) is printed as text and never changes the drawing.

A report is drawn for the model version of the result it is given (`predictions.model_version`; v13 for results
stored before 2.0.0): the shown % are the stored `display_pct` when the result has them, else the mapping of that
model version, and the calibration note and the performance figures are those of that model version.

v19 results (container 2.2.0) add the occluded display ("100% (occluded) - CTO / acute/other"; in v19 a CTO flag
alone is a lesion tag, not a 100% display), the "possible stent" annotation, the FFR/iFR measurement region (the
proximal and mid LAD rows are marked when FFR or iFR is predicted abnormal) and segments not assessed by the side
check (no run of their coronary side), which are listed but get no %, flag or drawing.

Results from container 2.2.3 (`severe_chance_calibration`) are drawn in three states: "Severe" (blue, shown >= 70%,
left main >= 50%, or occluded), "Possible significant lesion · Lésion significative possible" (amber outline: flagged
significant but shown below that, with its calibrated "chance ≥70%") and not flagged (grey). Earlier results keep the
two-state drawing (flagged / not flagged).

Results from container 2.2.4 (`final_reading`) are drawn by report_compact.render_compact: final reading first,
severity colours (green / yellow / red), a short table, technical detail collapsed. Earlier results are drawn here,
byte for byte as their containers drew them.
"""
from __future__ import annotations

import json
import math
import sys
from html import escape
from typing import Optional

from coronary_report import (CSS, CSS_POSSIBLE, CSS_V19, HIDDEN_SEGMENTS, LESION_NAMES, NOT_IMAGED, POSSIBLE,
                             SEGMENT_NAMES, SIDE_LABEL, chance_text, dec, detail_rows, displayed_pct, is_flagged,
                             is_occluded, legend_cartoon, lesion_name, pct_text, prob_bar, say, schema_svg, severity, shown)
from display_calibration import (LEGACY_MODEL_VERSION, anchor_pct, anchored, calibration, display_state,
                                 result_display_version, result_model_version, with_display)

# Warning when a segment's reading leans on runs of the other coronary side (the vessel is not on screen there):
# at or above this share of its attention. See OPPOSITE_SIDE_NOTE.
OPPOSITE_SIDE_WARN = 0.5
OPPOSITE_SIDE_NOTE = ("Share of the segment's attention on runs of the other coronary side, where the segment is not "
                      "on screen; flagged at 50% or more (most of the reading then comes from views that cannot show "
                      "the vessel).")


def states_of(preds: dict, segs: dict, model_version: str) -> dict | None:
    """{segment: "severe" | "possible" | "not_flagged"} for a 2.2.3 result (`severe_chance_calibration`), else None
    (two-state drawing of earlier results). The stored `display_state` when present."""
    if not preds.get("severe_chance_calibration"):
        return None
    return {g: v.get("display_state") or display_state(v, g, model_version) for g, v in segs.items()}


def occluded_text(v: dict) -> str:
    """'100% (occluded) - CTO' for a v19 occluded segment, '100%' for a v13/v15 CTO flag."""
    return f"100% (occluded) - {v.get('occlusion_tag') or 'acute/other'}" if v.get("occluded") else "100%"


def physiology_card(p: dict, model_version: str = LEGACY_MODEL_VERSION, segs: dict | None = None) -> str:
    if p.get("assessed") is False:
        return (f'<section class="card"><h2>LAD physiology</h2><p class="muted small">Not assessed: '
                f'{escape(p.get("not_assessed_reason", ""))}.</p></section>')

    def row(k, label, cutoff):
        hit = p[f"{k}_abnormal"]
        prob, thr = p[f"{k}_abnormal_prob"], p[f"{k}_abnormal_threshold"]
        return (f'<div class="phys-row"><div class="phys-head"><span class="phys-name">{label}</span>'
                f'<span class="call {"bad" if hit else "ok"}">{"Abnormal" if hit else "Normal"}</span></div>'
                f'<div class="phys-value">{p[k]:.2f}<span class="muted"> estimated</span></div>'
                f'{prob_bar(prob, thr, hit)}'
                f'<div class="muted small">P({label} ≤ {cutoff}) {shown(prob, thr, 2)}, threshold {thr:.4f}</div></div>')
    region = ""
    if "region" in p:
        region = (f'<p class="muted small region-note">Region: {escape(p.get("region_label", "proximal and mid LAD"))} '
                  '(where pressure was measured in the training data; not a localisation of the culprit lesion).</p>')
        if p["ffr_abnormal"] or p["ifr_abnormal"]:
            segs = segs or {}
            def seg(g):
                v = segs.get(g)
                if v is None:
                    return f"{SEGMENT_NAMES[g]}: not shown"
                return (f"{SEGMENT_NAMES[g]} {occluded_text(v) if is_occluded(v) else pct_text(v)}"
                        f" ({'flagged' if v['significant'] else 'not flagged'})")
            region += (f'<p class="small region-call">Predicted abnormal FFR/iFR refers to the proximal-mid LAD: '
                       f'{escape(seg("prox_lad"))}; {escape(seg("mid_lad"))}.</p>')
    return (f'<section class="card"><h2>LAD physiology</h2>{row("ffr", "FFR", "0.80")}{row("ifr", "iFR", "0.89")}{region}'
            f'<p class="muted small">Operating point: {escape(p["operating_point"])}. '
            f'{pressure_auroc_text(model_version)}does not replace invasive FFR/iFR.</p></section>')




ADDENDUM_TEMPLATE = """<section class="card addendum" id="method"><h2>Addendum: how this reading is made</h2>
<ol class="steps">
<li><b>Input.</b> 1 to 12 diagnostic left and right coronary contrast runs of the study (no PCI, stent or
ventriculography runs), 16 frames each, every second frame, centred on peak opacification.</li>
<li><b>Pass 1, segmentation.</b> One EchoJEPA ViT-L video encoder reads every run at 224 px. A mask decoder predicts
the model's own 26-class SYNTAX segment masks on every frame, with no manual tracing. The 26 classes are grouped
into the report segments (for example PDA = SYNTAX 4 and 19, posterolateral = 20 to 23).</li>
<li><b>Masking.</b> Each segment's features are pooled inside its own mask, so a segment is read from the pixels
the model assigned to it. On 10 test studies, 32% to 86% of the attention inside a crop fell on the segment's
mask.</li>
<li><b>Pass 2, tracked crops.</b> From those masks the model cuts up to 4 crops per segment at 320 px that follow
the segment across frames, and reads them with the same encoder. The encoder runs at most twice per study.</li>
<li><b>Readout.</b> Attention pooling over videos and crops, one bag per segment, gives the % stenosis,
P(significant) and the calcification, thrombus and CTO probabilities. A separate head on the left main, LAD and
diagonal features gives LAD FFR and iFR.@@READOUT@@</li>
</ol>
<div class="addendum-grid">
<div><h3>Lesion localization</h3><p>The model reliably finds the right segment; finding the lesion inside the
segment is not shown. On an external expert-annotated set (ARCADE, 300 images, 386 stenosis boxes) its attention
peak fell inside the expert box 53% of the time, against 50% for the centre of the segment mask. The marks on the
schema are therefore placed at the middle of each segment, not at the lesion's position on the angiogram.</p></div>
@@NOT_IN_REPORT@@
@@PERFORMANCE@@
</div>
@@SOURCES@@
</section>"""

# What the report says about the model that produced the result. A stored result is drawn with the figures of its
# own model version, never with those of the served one. Every model version with a display mapping has an entry.
MODEL_REPORT_FACTS = {
    "v13": {
        "pressure_auroc": "0.69",
        "readout": "",
        "not_in_report": """<div><h3>Not in this report</h3><p>The masks, crops and attention computed for this study are used internally but
not returned by this version, so they cannot be shown on the angiogram yet. The posterior LV branch is read but not
shown. Dominance comes from a separate angiogram classifier (majority of the diagnostic videos sent).</p></div>""",
        "performance": """<div><h3>Held-out performance (MHI test set, 3,194 studies)</h3><dl>
<dt>Stenosis, macro AUROC (18 segments)</dt><dd>0.885 (DeepCORO-CLIP 0.850)</dd>
<dt>Segment flags: sensitivity / specificity</dt><dd>0.80 / 0.80</dd>
<dt>Segment flags: PPV / NPV</dt><dd>0.25 / 0.98</dd>
<dt>LAD FFR/iFR, AUROC</dt><dd>0.69</dd>
<dt>Calcification / thrombus / CTO flags: sensitivity</dt><dd>0.19 / 0.51 / 0.37</dd>
<dt>Same flags: PPV</dt><dd>0.27 / 0.10 / 0.21</dd>
</dl><p class="muted small">Distal and branch segments agree less with the report (Pearson r 0.20 to 0.48).
Trained on 22,515 MHI studies; thresholds come from the MHI validation split and have not been validated at
another site.</p></div>""",
        "sources": """<p class="muted small">Sources: DeepCORO-JEPA model documentation (container README, model card and the DeepCORO
model and experiment pages, v6 to v13).</p>""",
    },
    "v15": {
        "pressure_auroc": "0.67",
        "readout": (" A study-level reader over all pass-1 tokens adds to the lesion probabilities and gives one "
                    "probability per finding for the whole study; one more head estimates the coronary dominance."),
        "not_in_report": """<div><h3>Not in this report</h3><p>The masks, crops and attention computed for this study are used internally but
not returned by this version, so they cannot be shown on the angiogram yet. The posterior LV branch had no training
target in model v15: its outputs are not meaningful and it is not shown. The schema is drawn from the dominance of a
separate angiogram classifier (majority of the diagnostic videos sent); the model's own dominance estimate was trained
on labels derived from another model, is printed as text and does not change the drawing. The post-PCI outputs of
model v15 need post-PCI runs and are not produced.</p></div>""",
        "performance": """<div><h3>Held-out performance (MHI test set, 3,194 studies)</h3><dl>
<dt>Stenosis, macro AUROC (17 segments)</dt><dd>0.877 (model v13 0.883, DeepCORO-CLIP 0.846)</dd>
<dt>Segment flags: sensitivity / specificity</dt><dd>0.80 / 0.79</dd>
<dt>Segment flags: PPV / NPV</dt><dd>0.26 / 0.98</dd>
<dt>LAD FFR/iFR (proximal / mid LAD), AUROC</dt><dd>0.67</dd>
<dt>Calcification / CTO flags: sensitivity</dt><dd>0.19 / 0.35</dd>
<dt>Same flags: PPV</dt><dd>0.27 / 0.19</dd>
<dt>Thrombus flag (above 0.40), validation set only</dt><dd>sensitivity 0.22, PPV 0.26</dd>
<dt>Dominance estimate, AUROC (model-derived labels)</dt><dd>0.92</dd>
</dl><p class="muted small">Distal and branch segments agree less with the report (Pearson r 0.24 to 0.45).
Against model v13, stenosis agreement is slightly lower (mean r 0.508 against 0.521), the pressure output is not
distinguishable and lesion detection is better. Training split: 34,146 MHI studies; thresholds come from the MHI
validation split and have not been validated at another site.</p></div>""",
        "sources": """<p class="muted small">Sources: DeepCORO-JEPA model documentation (container README, model card and the DeepCORO
model and experiment pages and the v15 release dossier, v6 to v15).</p>""",
    },
    "v19": {
        "pressure_auroc": "0.71",
        "readout": (" A study-level reader over all pass-1 tokens adds to the lesion probabilities and gives one "
                    "probability per finding for the whole study; one more head estimates the coronary dominance, "
                    "another the probability that each segment is 100% occluded, and a procedure head the probability "
                    "that a stent is visible in the segment."),
        "not_in_report": """<div><h3>Not in this report</h3><p>The masks, crops and attention computed for this study are used internally but
not returned by this version, so they cannot be shown on the angiogram yet. The posterior LV branch had no training
target: its outputs are not meaningful and it is not shown. The schema is drawn from the dominance of a separate
angiogram classifier; the model's own dominance estimate is printed as text. When the runs read include only one
coronary side, the segments of the other side are listed as not assessed: the model always outputs every segment,
but a vessel that is not on screen cannot be read (test agreement r about 0.25 against 0.5 to 0.64 when imaged).
Model v19 was released by the principal investigator's decision although its pre-registered release rule was not met;
the release rests on a post-hoc endpoint (occlusion detection).</p></div>""",
        "performance": """<div><h3>Held-out performance (MHI test set, 3,194 studies)</h3><dl>
<dt>Stenosis, macro AUROC (17 segments)</dt><dd>0.879 (v15 0.877, DeepCORO-CLIP 0.850)</dd>
<dt>Segment flags: sensitivity / specificity</dt><dd>0.78 / 0.80</dd>
<dt>Segment flags: PPV / NPV</dt><dd>0.25 / 0.98</dd>
<dt>100% (occluded) shown, main vessels: sensitivity / specificity</dt><dd>0.34 / 0.997</dd>
<dt>Same: PPV</dt><dd>0.63</dd>
<dt>LAD FFR/iFR (proximal / mid LAD), AUROC</dt><dd>0.71</dd>
<dt>Calcification / CTO flags: sensitivity</dt><dd>0.19 / 0.36</dd>
<dt>Same flags: PPV</dt><dd>0.26 / 0.19</dd>
<dt>Thrombus flag (above 0.40): sensitivity / PPV</dt><dd>0.38 / 0.42</dd>
<dt>Possible stent (post-PCI validation): sensitivity / PPV</dt><dd>0.44 / 0.49</dd>
</dl><p class="muted small">Distal and branch segments agree less with the report. Of the segments shown 100% (occluded)
on test, 63% were reported 100%, 14% 90-95% and 20% below 70%. The CTO / acute tag has no separately validated
threshold and is weak. Thresholds come from the MHI validation split and have not been validated at another
site.</p></div>""",
        "sources": """<p class="muted small">Sources: DeepCORO-JEPA model documentation (container README, model card, the DeepCORO
model and experiment pages and the v19 release dossier, v6 to v19).</p>""",
    },
    "v26": {
        "pressure_auroc": "0.68",
        "readout": (" A study-level reader over all pass-1 tokens adds to the lesion probabilities and gives one "
                    "probability per finding for the whole study; one more head estimates the coronary dominance, "
                    "another the probability that each segment is 100% occluded, and a procedure head the probability "
                    "that a stent is visible in the segment. Two mask decoders share the encoder: one weights the full "
                    "views, the other places and weights the crops."),
        "not_in_report": """<div><h3>Not in this report</h3><p>The masks, crops and attention computed for this study are used internally but
not returned by this version, so they cannot be shown on the angiogram yet. The posterior LV branch had no training
target: its outputs are not meaningful and it is not shown. The schema is drawn from the dominance of a separate
angiogram classifier; the model's own dominance estimate is printed as text. When the runs read include only one
coronary side, the segments of the other side are listed as not assessed: the model always outputs every segment,
but a vessel that is not on screen cannot be read. Model v26 is the average of three trained models (v16, v17 and
v19) in one set of weights; it met its pre-registered release rule.</p></div>""",
        "performance": """<div><h3>Held-out performance (MHI test set, 2,148 studies, read once)</h3><dl>
<dt>Stenosis, macro AUROC (17 segments)</dt><dd>0.911 (v19 0.900 on the same studies)</dd>
<dt>Stenosis %, mean Pearson r (17 segments)</dt><dd>0.56 (v19 0.55)</dd>
<dt>Segment flags: sensitivity / specificity</dt><dd>0.83 / 0.84</dd>
<dt>Shown severe: sensitivity / specificity</dt><dd>0.60 / 0.96</dd>
<dt>LAD FFR/iFR (proximal / mid LAD), AUROC</dt><dd>0.68 (v19 0.67)</dd>
</dl><h3>At the thresholds in use (MHI validation set, 4,647 studies)</h3><dl>
<dt>Segment flags: PPV / NPV</dt><dd>0.27 / 0.98</dd>
<dt>100% (occluded) shown, main vessels: sensitivity / specificity</dt><dd>0.31 / 0.995</dd>
<dt>Same: PPV</dt><dd>0.50</dd>
<dt>Calcification / CTO flags: sensitivity</dt><dd>0.23 / 0.37</dd>
<dt>Same flags: PPV</dt><dd>0.30 / 0.20</dd>
<dt>Thrombus flag (above 0.25): sensitivity / PPV</dt><dd>0.26 / 0.24</dd>
<dt>Possible stent (post-PCI validation): sensitivity / PPV</dt><dd>0.45 / 0.49</dd>
</dl><p class="muted small">Distal and branch segments agree less with the report. Of the segments shown 100% (occluded)
on validation, 50% were reported 100%, 9% 90-98% and 34% below 70%. The CTO / acute tag has no separately validated
threshold and is weak. Thresholds were chosen on the same validation split and have not been validated at another
site.</p></div>""",
        "sources": """<p class="muted small">Sources: DeepCORO-JEPA model documentation (container README, model card, the DeepCORO
model and experiment pages and the v26 release dossier).</p>""",
    },
}


def pressure_auroc_text(model_version: str) -> str:
    auroc = MODEL_REPORT_FACTS.get(model_version, {}).get("pressure_auroc")
    return f"Test AUROC about {auroc}; " if auroc else ""


# The CTO threshold the printed CTO figures were measured at, per model version, and what is known at other thresholds
# a result may carry (2.1.0 served v15 with a fixed CTO threshold of 0.70, evaluated on the validation split only).
CTO_MEASURED_THRESHOLD = {"v15": 0.2134, "v19": 0.1343, "v26": 0.1588}
CTO_OTHER_THRESHOLD_FIGURES = {("v15", 0.7): "validation set only (not evaluated on the test set): sensitivity 0.10, PPV 0.33"}


def cto_threshold_note(model_version: str, cuts: Optional[dict]) -> str:
    """A line qualifying the CTO figures when the result's CTO threshold is not the one they were measured at."""
    measured, used = CTO_MEASURED_THRESHOLD.get(model_version), (cuts or {}).get("cto")
    if measured is None or not isinstance(used, (int, float)) or abs(used - measured) < 1e-6:
        return ""
    known = CTO_OTHER_THRESHOLD_FIGURES.get((model_version, round(float(used), 4)), "not evaluated")
    return (f"<dt>CTO flag of this result (above {used:.2f}, not the {measured:g} the CTO figures above were measured "
            f"at)</dt><dd>{escape(known)}</dd>\n")


def addendum(model_version: str, cuts: Optional[dict] = None) -> str:
    facts = MODEL_REPORT_FACTS[model_version]
    performance = facts["performance"]
    note = cto_threshold_note(model_version, cuts)
    if note:
        performance = performance.replace("</dl>", note + "</dl>", 1)
    return (ADDENDUM_TEMPLATE.replace("@@READOUT@@", facts["readout"]).replace("@@NOT_IN_REPORT@@", facts["not_in_report"])
            .replace("@@PERFORMANCE@@", performance).replace("@@SOURCES@@", facts["sources"]))



ANCHOR_LEGEND = ("≥70% is shown only when the model's probability is above a per-segment threshold set so that at "
                 "least half of such displays were ≥70% on validation; D2, OM1, distal LCx and ramus are never shown "
                 "≥70%. · ≥70 % n'est affiché que si la probabilité du modèle dépasse un seuil propre au segment, choisi "
                 "pour qu'au moins la moitié de ces affichages aient été ≥70 % en validation; D2, OM1, Cx distale et "
                 "ramus ne sont jamais affichés ≥70 %.")


# Validation figures quoted next to the chance >= 70%, per model version
CHANCE_FIGURES = {
    "v19": {"ppv": "0.26", "all": ("0.002", "0.015"), "possible": ("0.006", "0.060")},
    "v26": {"ppv": "0.27", "all": ("0.003", "0.011"), "possible": ("0.005", "0.075")},
}
POSSIBLE_NOTE = (" Possible significant lesion: the significant flag (P(significant) above its segment threshold, PPV "
                 "about @@PPV@@ on validation) on a segment shown below 70% (left main 50%); its % is not raised. Chance "
                 "≥70% is the probability that the reported stenosis is ≥70% (left main ≥50%) at this P(significant), "
                 "calibrated per segment on the @@MODEL@@ validation set (centred isotonic regression, @@VERSION@@; "
                 "patient-split cross-fitted calibration error @@ALL@@ by segment, @@POSSIBLE@@ among the "
                 "segments shown possible). D2, OM1, distal LCx and "
                 "ramus are never shown ≥70%: a flag there is always a possible lesion with its chance.")


def possible_note(model_version: str, chance_version: str) -> str:
    f = CHANCE_FIGURES[model_version]
    return (POSSIBLE_NOTE.replace("@@VERSION@@", chance_version).replace("@@PPV@@", f["ppv"]).replace("@@MODEL@@", model_version)
            .replace("@@ALL@@", " to ".join(f["all"])).replace("@@POSSIBLE@@", " to ".join(f["possible"])))


def calibration_note(model_version: str = LEGACY_MODEL_VERSION, display_version: str | None = None,
                     chance_version: str | None = None) -> str:
    t = calibration(model_version)
    xs, ys = t["knots"]["estimate_pct"], t["knots"]["display_pct"]
    knots = ", ".join(f"{x:g}→{y:g}" for x, y in zip(xs, ys))
    if anchored(model_version, display_version):
        return escape(f"Shown % ({t['version']}): the model estimate is pulled toward the mean, so it is rescaled for "
                      f"display. Estimates below {t['zero_below_pct']:g}% are shown as 0% (normal); above, the estimate "
                      f"is mapped through {knots} (mild <30, moderate 30-49, intermediate 50-69%). ≥70% (left main "
                      "≥50%) is shown only when P(significant) is above the segment's severe display threshold (chosen "
                      "on validation so that at least half of such displays had a report stenosis ≥70%, left main "
                      "≥50%; none for D2, OM1, distal LCx and ramus), from 70% (50%) at that threshold to 99% at P 0.99, "
                      "never below the rescaled estimate; otherwise the shown % stays at most 69% (left main 49%). A "
                      "segment flagged for significant stenosis is never shown as normal; the flag itself uses its own "
                      "threshold and can be set on a segment shown below 70%. A segment whose P(occluded) is above its "
                      "display threshold (main vessels only) is shown as 100% (occluded), tagged CTO when the CTO flag "
                      "is set, else acute/other. The model estimate, the probabilities and the flags are unchanged. "
                      f"Mapping fitted on {t['provenance']['dataset_short']}."
                      + (possible_note(model_version, chance_version) if chance_version else ""))
    return escape(f"Shown %: the model estimate is pulled toward the mean, so it is rescaled for display "
                  f"({display_version or t['version']}). Estimates below {t['zero_below_pct']:g}% are shown as 0% (normal); above, the "
                  f"estimate is mapped through {knots} so the shown values follow the angiographic categories "
                  f"<30, 30-49, 50-69 and ≥70%. A segment flagged for significant stenosis is never shown as normal; "
                  + ("a CTO flag is shown as 100%. " if t.get("cto_flag_shown_occluded", True) else
                     "a segment whose P(occluded) is above its display threshold (main vessels only) is shown as "
                     "100% (occluded), tagged CTO when the CTO flag is set, else acute/other; the CTO flag alone does "
                     "not show 100%. ")
                  + f"The flags come from the probability, not from the shown %. "
                  f"Fitted on {t['provenance']['dataset_short']}.")


VIEW_LABEL_FR = {"Left Coronary": "Coronaire gauche", "Right Coronary": "Coronaire droite"}


def run_name(it: dict, lang: Optional[str] = None) -> str:
    """"Series 12 · Right Coronary" when the result names the run (2.2.2 on), else the position of the video read."""
    if it.get("series_number"):
        view = it.get("view_label")
        return " · ".join(x for x in (f"{say(lang, 'Series', 'Série')} {it['series_number']}",
                                      say(lang, view, VIEW_LABEL_FR.get(view, view))) if x)
    return f"{say(lang, 'Video', 'Vidéo')} {it['video'] + 1}"


def side_share_text(it: dict) -> str:
    """The share of the segment's attention on runs of the other coronary side, flagged at OPPOSITE_SIDE_WARN; with
    side masking, the unmasked model's share is given too. "" when the result has no side figures (no view labels or
    before 2.2.2)."""
    share = it.get("opposite_side_attention")
    if share is None:
        return ""
    unmasked = it.get("opposite_side_attention_unmasked")
    warn = share >= OPPOSITE_SIDE_WARN
    text = (f"Attention on the other coronary side: {share * 100:.0f}%"
            + (f" (side masking on; {unmasked * 100:.0f}% without it)" if unmasked is not None else "")
            + (" · lecture surtout hors du côté du segment" if warn else "") + ".")
    return (f' <span class="side-share{" warn" if warn else ""}" title="{escape(OPPOSITE_SIDE_NOTE)}">'
            f'{"⚠ " if warn else ""}{escape(text)}</span>')


def explain_section(items: list[dict], segs: dict) -> str:
    """Where the model read each flagged segment: the crop with the highest attention, at pixel level, on a run of the
    segment's own coronary side (results from 2.2.2 on: left segments on Left Coronary runs, right segments on Right
    Coronary runs, the PDA and posterolateral branch on the dominant side)."""
    if not items:
        return ""
    cards = []
    for it in items:
        g = it["segment"]
        v = segs.get(g, {})
        head = (f'<h3>{escape(SEGMENT_NAMES.get(g, g))} <span class="pct {severity(displayed_pct(v)) if v else ""}">'
                f'{pct_text(v)}</span></h3>' if v else f"<h3>{escape(g)}</h3>")
        if not it.get("has_crop"):
            if it.get("no_side_view") in SIDE_LABEL:
                en, fr = SIDE_LABEL[it["no_side_view"]]
                cards.append(f'<figure class="xcard none">{head}<p class="muted small">No {en} view: none of this '
                             f'segment\'s tracked crops is on a {en.title()} run, so no picture is shown (a picture from '
                             f'the other coronary side would not show this vessel). · Aucune vue {fr} : aucun des crops '
                             f'suivis de ce segment ne provient d\'une injection {fr}, aucune image n\'est affichée.'
                             f'{side_share_text(it)}</p></figure>')
                continue
            cards.append(f'<figure class="xcard none">{head}<p class="muted small">No tracked crop for this segment '
                         f'(its mask was too small in every video); the reading comes from the full views only.'
                         f'{side_share_text(it)}</p></figure>')
            continue
        img = it.get("images")
        view = it.get("max_full_view_attention")
        share = (f"This crop carried {it['bag_attention'] * 100:.0f}% of the segment's attention"
                 + (f" (best full view {view * 100:.0f}%)." if view is not None else "."))
        pictures = (f'<div class="ximgs">'
                    f'<img src="data:image/jpeg;base64,{img["crop"]}" alt="Tracked crop of {escape(SEGMENT_NAMES.get(g, g))} '
                    f'with the model attention overlaid" width="320" height="320">'
                    f'<img src="data:image/jpeg;base64,{img["frame"]}" alt="Full frame with the crop box"></div>'
                    if img else '<p class="muted small">The images were not stored with this result '
                                '(results before version 1.3.0 kept only the metadata).</p>')
        cards.append(
            f'<figure class="xcard">{head}{pictures}<figcaption class="muted small">{escape(run_name(it))}, frame {it["frame"] + 1} of 16. {share} '
            f'The top 10% of crop pixels hold {it["top10pct_token_share"] * 100:.0f}% of the attention; + marks the peak.'
            f'{side_share_text(it)}</figcaption></figure>')
    return (f'<section class="card explain"><h2>Where the model looked</h2>'
            f'<p class="muted small">For each flagged segment: the tracked crop that weighed most in its reading, with '
            f'the attention the model applied inside it (bright = more weight), and the full frame with the crop box. '
            f'Attention shows where the segment was read, not a measured lesion; its peak fell inside the expert '
            f'lesion box about half the time on an external set.</p><div class="xgrid">{"".join(cards)}</div></section>')


def model_dominance_text(model_dom: dict | None) -> str:
    """The model's own dominance estimate (v15 on) as one sentence, or "". Text only: it never draws the schema."""
    if not model_dom:
        return ""
    p, cut = model_dom["dominance_left_prob"], model_dom["dominance_left_threshold"]
    return (f" Model estimate: {'left' if model_dom['dominance_left_pred'] else 'right'} dominant (P(left) "
            f"{shown(p, cut, 3)}, threshold {cut:.4f}; trained on model-derived labels, not used for the drawing).")


def study_lesion_text(study: dict | None, lang: Optional[str] = None) -> str:
    """Study-level lesion probabilities (v15 on): a probability for the whole study, without a yes/no call."""
    if not study:
        return ""
    return " · ".join(f"{'CTO' if k == 'cto' else lesion_name(k, lang)} {dec(lang, format(study[f'study_{k}_prob'], '.2f'))}"
                      for k in LESION_NAMES if f"study_{k}_prob" in study)


def model_dominance_note(dom: dict | None, model_dom: dict | None, lang: Optional[str] = None) -> str:
    """The model's own dominance estimate as a secondary line next to the classifier's call (v19 reports and the
    compact report). Says plainly whether it agrees; no threshold: its 'balanced' cut (about 0.02) is set for
    sensitivity and calls most uncertain studies left, so printing it next to the headline reads as a contradiction."""
    if not model_dom:
        return ""
    call = "left" if model_dom["dominance_left_pred"] else "right"
    p = f"{model_dom['dominance_left_prob']:.2f}"
    if lang == "fr":
        side = "gauche" if call == "left" else "droite"
        if dom and dom.get("call") == call:
            return f" L'estimation propre à DeepCORO-JEPA concorde (P(gauche) {dec(lang, p)})."
        if dom:
            return (f" L'estimation secondaire de DeepCORO-JEPA diffère ({side}, P(gauche) {dec(lang, p)} ; entraînée sur "
                    "des étiquettes dérivées d'un modèle) ; le classificateur d'angiographie décide du schéma.")
        return (f" Estimation propre à DeepCORO-JEPA : dominance {side} (P(gauche) {dec(lang, p)} ; entraînée sur des "
                "étiquettes dérivées d'un modèle).")
    if dom and dom.get("call") == call:
        return f" DeepCORO-JEPA's own estimate agrees (P(left) {p})."
    if dom:
        return (f" Secondary estimate from DeepCORO-JEPA disagrees ({call}, P(left) {p}; trained on model-derived "
                "labels); the angiogram classifier decides the drawing.")
    return f" DeepCORO-JEPA's own estimate: {call} dominant (P(left) {p}; trained on model-derived labels)."


def dominance_text(dom: dict | None, model_dom: dict | None = None, v19: bool = False) -> tuple[str, str]:
    """(value, detail) for the summary strip. `dom` is the caller-supplied dominance; it alone decides the drawing."""
    note = model_dominance_note(dom, model_dom) if v19 else model_dominance_text(model_dom)
    if not dom:
        return "Not provided", "Schema drawn right dominant (the usual anatomy)." + note
    votes = f"{dom['left_votes'] if dom['call'] == 'left' else dom['right_votes']} of {dom['video_count']} diagnostic videos"
    how = (f"majority, {votes}" if dom["method"] == "majority"
           else f"tie ({dom['left_votes']}/{dom['right_votes']}) broken by mean P(left) {dom['mean_left_probability']:.2f}")
    return f"{dom['call'].capitalize()} dominant", f"Angiogram classifier, {how}." + note


def render_report(preds: dict, model_version: str, recommendation: str, lang: Optional[str] = None) -> str:
    """`lang` applies to the compact report only: an earlier result is drawn as its own container drew it, whatever
    the language asked for (`recommendation` excepted)."""
    if preds.get("final_reading"):  # 2.2.4: compact report (report_compact.py); earlier results are drawn below
        from report_compact import render_compact
        return render_compact(preds, model_version, recommendation, lang)
    version = result_model_version(preds)  # the model that produced this result, not necessarily the served one
    off = {g: v.get("not_assessed_reason", "not assessed") for g, v in preds["segments"].items() if v.get("assessed") is False}
    hidden = HIDDEN_SEGMENTS | set(preds.get("unsupported_segments") or ()) | set(off)
    segs = {g: with_display(v, version) for g, v in preds["segments"].items() if g not in hidden}
    cuts = preds.get("lesion_thresholds", {})
    dom = preds.get("coronary_dominance")  # caller-supplied; the model's own estimate never draws the schema
    flagged = [g for g, v in segs.items() if is_flagged(v)]
    dom_value, dom_detail = dominance_text(dom, preds.get("model_dominance"), v19="occluded_threshold" in preds)
    states = states_of(preds, segs, version)
    seg_text = lambda g: (f"{SEGMENT_NAMES[g]} ({occluded_text(segs[g]) if segs[g].get('occluded') else pct_text(segs[g])}"
                          f"{', occluded' if is_occluded(segs[g]) and not segs[g].get('occluded') else ''})")
    if states is None:
        verdict = [("alert" if flagged else "", "Significant stenosis flagged", ", ".join(map(seg_text, flagged)) or "None", "")]
    else:
        severe = [g for g in segs if states[g] == "severe"]
        possible = [g for g in segs if states[g] == "possible"]
        chance = lambda g: chance_text(segs[g], anchor_pct(g))[0]
        verdict = [("alert" if severe else "", "Severe · Sévère", ", ".join(map(seg_text, severe)) or "None · Aucune",
                    "Shown ≥70% (left main ≥50%) or occluded. · Affiché ≥70 % (tronc commun ≥50 %) ou occlus."),
                   ("possiblec" if possible else "", POSSIBLE,
                    ", ".join(f"{SEGMENT_NAMES[g]} ({pct_text(segs[g])}" + (f", {chance(g)}" if chance(g) else "") + ")"
                              for g in possible) or "None · Aucune",
                    "Flagged but shown below 70% (left main 50%); chance ≥70% = calibrated probability of a reported "
                    "stenosis ≥70%. · Signalée mais affichée sous 70 % (tronc commun 50 %) ; probabilité calibrée "
                    "d'une sténose rapportée ≥70 %." if possible else "")]
    verdict.append(("", "Coronary dominance", dom_value, dom_detail))
    side = (preds.get("side_check") or {}).get("not_assessed_side")
    if off:
        en_fr = SIDE_LABEL.get(side)
        verdict.append(("warnc", NOT_IMAGED, ", ".join(SEGMENT_NAMES[g] for g in off if g not in HIDDEN_SEGMENTS),
                        f"No {en_fr[0]} run among the runs read; the model's values for these segments come from "
                        f"a vessel that is not on screen and are not reported. · Aucune injection {en_fr[1]} parmi "
                        "les injections lues : ces segments ne sont pas rapportés." if en_fr else ""))
    stent = [g for g, v in segs.items() if v.get("possible_stent")]
    if stent:
        verdict.append(("warnc", "Possible stent", ", ".join(SEGMENT_NAMES[g] for g in stent),
                        "Grade may be unreliable after PCI; post-PCI runs are read less reliably."))
    for k, label in LESION_NAMES.items():
        if k in cuts:
            hit = [g for g, v in segs.items() if v.get(k)]
            verdict.append(("warnc" if hit else "", label.capitalize(),
                            ", ".join(f"{SEGMENT_NAMES[g]} (P {shown(segs[g][k + '_prob'], cuts[k], 2)})" for g in hit) or "None flagged", ""))
    phys = preds.get("lad_physiology")
    if phys:
        call = lambda k: "abnormal" if phys[f"{k}_abnormal"] else "normal"
        if phys.get("assessed") is False:
            verdict.append(("", "LAD physiology", "Not assessed", phys.get("not_assessed_reason", "")))
        else:
            hit = phys["ffr_abnormal"] or phys["ifr_abnormal"]
            verdict.append(("alert" if hit else "", "LAD physiology",
                            f"FFR {call('ffr')} · iFR {call('ifr')}" + (" (proximal-mid LAD)" if "region" in phys else ""),
                            "Measurement region: proximal and mid LAD (marked in the segment detail)." if hit and "region" in phys else ""))
    region = (tuple(phys["region"]) if phys and "region" in phys and phys.get("assessed") is not False
              and (phys["ffr_abnormal"] or phys["ifr_abnormal"]) else ())
    verdict_html = "".join(f'<div class="vcell {c}"><span class="k">{k}</span><span class="v">{escape(v)}</span>'
                           + (f'<span class="muted small">{escape(d)}</span>' if d else "") + "</div>"
                           for c, k, v, d in verdict)
    thr = ""
    if cuts:
        thr = ('<section class="card thresholds"><h2>Lesion flag thresholds</h2><dl>'
               + "".join(f"<dt>{LESION_NAMES[k].capitalize()}</dt><dd>&gt; {cuts[k]:.4f}</dd>" for k in LESION_NAMES if k in cuts)
               + f'</dl><p class="muted small" style="margin-top:8px">Operating point {escape(cuts["operating_point"])}: '
               'few false alarms, misses many of these findings.</p>'
               + (f'<p class="muted small" style="margin-top:8px">Study-level probability (any segment; no yes/no '
                  f'call): {escape(study)}.</p>' if (study := study_lesion_text(preds.get("study_lesions"))) else "")
               + '</section>')
    n = preds["n_videos"]
    v19_rule = "occluded_threshold" in preds
    occ_short = "occluded" if v19_rule else "CTO"
    occ_legend = ("Occluded: P(occluded) above its display threshold (main vessels), shown 100% (occluded) and tagged "
                  "CTO or acute/other; no antegrade flow shown distal to it (grey vessel)" if v19_rule else
                  "Occluded (CTO flag): reported as 100%; no antegrade flow shown distal to it (grey vessel)")
    left = bool(dom and dom["call"] == "left")
    anchor_legend = (f'<span>{escape(ANCHOR_LEGEND)}</span>' if anchored(version, result_display_version(preds, version))
                     else "")
    not_imaged_legend = (f'<span><i class="sw notimaged"></i>{NOT_IMAGED}: no {SIDE_LABEL[side][0]} run read · aucune '
                         f'injection {SIDE_LABEL[side][1]}</span>' if off and side in SIDE_LABEL else "")
    drawn = ("Left dominant" if left else "Right dominant") + ("" if dom else " (dominance not provided)")
    if states is None:
        state_legend = (f'<span><i class="sw flag"></i>Flagged: P(significant) above its segment threshold, or {occ_short}</span>\n'
                        '      <span><i class="sw lbl"></i>Not flagged</span>')
    else:
        state_legend = (f'<span><i class="sw flag"></i>Severe: shown ≥70% (left main ≥50%) or {occ_short} · Sévère : '
                        f'affiché ≥70 % (tronc commun ≥50 %) ou {"occlus" if v19_rule else "OTC"}</span>\n'
                        f'      <span><i class="sw possible"></i>{escape(POSSIBLE)}: P(significant) above its segment '
                        'threshold but shown below 70% (left main 50%), with the calibrated chance that the reported '
                        'stenosis is ≥70% · signalée (probabilité au-dessus du seuil du segment) mais affichée sous 70 % '
                        '(tronc commun 50 %), avec la probabilité calibrée d\'une sténose rapportée ≥70 %</span>\n'
                        '      <span><i class="sw lbl"></i>Not flagged · Non signalé</span>')
    return f"""<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>DeepCORO-JEPA Coronary Report</title>
<style>{CSS}{CSS_V19 if v19_rule else ""}{CSS_POSSIBLE if states is not None else ""}</style></head><body>
<div class="wrap">
<header>
  <div><div class="eyebrow">AI coronary angiography reading</div>
  <h1>DeepCORO-JEPA {escape(model_version)}</h1></div>
  <div class="meta"><span><b>{n}</b> video{'' if n == 1 else 's'}</span><span><b>{preds['encoder_passes']}</b> encoder passes</span>
  <span><b>{len(segs)}</b> segments shown</span><span class="research">Research use only</span></div>
</header>
<div class="verdict">{verdict_html}</div>
<div class="main">
  <section class="card schema-card">
    <div class="schema-title"><h2>Schéma coronaire</h2><span class="muted small">{drawn}. Estimated % diameter stenosis per segment, calibrated for display (see the note under the segment detail); hover a label for the model estimate and the probabilities.</span></div>
    <div class="scroll">{schema_svg(segs, cuts, left_dominant=left, not_imaged={g: side for g in off} if side else None, states=states)}</div>
    <div class="legend">{state_legend}{anchor_legend}<span><i class="sw plq"></i>Plaque, lumen narrowed to the shown % (≥15%)</span>
      <span>{legend_cartoon("cto")}{occ_legend}</span>
      <span>{legend_cartoon("calcif")}Calcification flag: grey band with calcium plates along the segment</span>
      <span>{legend_cartoon("thrombus")}Thrombus flag: clot in the lumen</span>{not_imaged_legend}</div>
  </section>
  <aside class="side">{physiology_card(phys, version, segs) if phys else ''}{thr}</aside>
</div>
{explain_section(preds.get("explainability") or [], segs)}
<section class="card"><h2>Segment detail</h2>
  <p class="muted small" style="margin-bottom:10px">Bar: P(significant stenosis) on a square-root scale; the black tick is the segment's validation threshold. Significant means ≥70% (≥50% for left main).</p>
  <p class="muted small" style="margin-bottom:10px">{calibration_note(version, result_display_version(preds, version), preds.get("severe_chance_calibration") if states is not None else None)}</p>
  <div class="details">{detail_rows(segs, cuts, region, off, states)}</div></section>
<p class="disclaimer">{escape(recommendation)}</p>
{addendum(version, cuts)}
</div></body></html>"""


if __name__ == "__main__":
    # python3 report_html.py docs/examples/predict_response_json.json docs/examples/predict_report.html [header]
    # Same report as HTML-mode predict and /inference/render-report for that response (header "v15-cal1").
    from display_calibration import label
    data = json.load(open(sys.argv[1]))["data"]
    mv = result_model_version(data["predictions"])
    out = render_report(data["predictions"], sys.argv[3] if len(sys.argv) > 3 else label(mv, result_display_version(data["predictions"], mv)),
                        data["modelRecommendations"]["en"])
    open(sys.argv[2], "w").write(out + "\n")
