"""Report of a DeepCoro_CLIP generic result, drawn like the DeepCORO-JEPA report: final reading, schema, segment table and
the method collapsed. The drawing is coronary_report.py and final_reading.py, the same files in both containers; this
module turns the stored predictions into what they draw and says what this model does not give. Pure Python (no torch).

What is shown, from numbers the model returns (none is recomputed and none is changed in the JSON):

- the stenosis call: P(significant) above the segment's threshold in class_mapping.json. Flagged and shown at or above 70%
  is severe; every other flagged segment is a possible significant lesion;
- the %: only for the segments of PERCENT_SEGMENTS. The estimate of the others stays between 0 and a few % even when the
  segment is flagged, so a % there would read as "no stenosis". A flagged segment with an estimate below 5% has no % either;
- calcification, thrombus and CTO calls: tags in the segment table, not on the schema and not in the final reading. Their
  thresholds are very low (many below 0.01) and they are raised in many studies.
"""
from __future__ import annotations

import final_reading as fr
from coronary_report import (LESION_NAMES, band_legend, category, compact_table, dec, detail_rows, lesion_value, report_page,
                             say, schema_svg, severe_from, shown)
from report_input import FINDINGS, segment_names

PERCENT_SEGMENTS = ("prox_rca", "mid_rca", "prox_lad", "mid_lad", "prox_lcx")
MIN_SHOWN_PCT = 5  # an estimate below this is shown 0% when the segment is not flagged, and not shown when it is

DISCLAIMER = ("Research model, not for clinical decisions. Check every reading on the angiogram. The stenosis, "
              "calcification, thrombus and CTO flags use low thresholds and raise many false alarms.")
DISCLAIMER_FR = ("Modèle de recherche, ne pas utiliser pour la décision clinique. Vérifier chaque lecture sur "
                 "l'angiographie. Les signalements de sténose, de calcification, de thrombus et de CTO utilisent des seuils "
                 "bas et donnent beaucoup de fausses alertes.")
NOTES = ("“–”: the model gives no usable % for this segment; only whether it is flagged.",
         "Calcified, Thrombus and CTO flag: very low thresholds, raised in many studies. They are not on the schema or in "
         "the final reading; probabilities and thresholds are in the method details.",
         "Not provided by this model: coronary dominance, occlusion (100%), LAD FFR/iFR, stent, and the images where the "
         "model looked.")
NOTES_FR = ("« – » : le modèle ne donne pas de % utilisable pour ce segment ; seulement s'il est signalé.",
            "Calcifié, Thrombus et CTO signalée : seuils très bas, signalés dans beaucoup d'examens. Ils ne sont ni sur le "
            "schéma ni dans la lecture finale ; probabilités et seuils dans les détails de la méthode.",
            "Non fourni par ce modèle : dominance coronaire, occlusion (100 %), FFR/iFR de l'IVA, stent et images où le "
            "modèle a regardé.")


def rules_text(lang: str | None) -> str:
    if lang == "fr":
        return f"""<div><h3>Comment le % affiché et les couleurs sont établis</h3><ul class="small">
<li>Signalement significatif : P(significative) au-dessus du seuil du segment (class_mapping.json).</li>
<li>Sévère (rouge) : signalé et estimé à 70 % ou plus. Lésion significative possible (orange) : signalé, avec une estimation
plus basse ou non utilisable.</li>
<li>Le % est l'estimation du modèle, affichée seulement pour la CD proximale et moyenne, l'IVA proximale et moyenne et la Cx
proximale. Pour les autres segments, tronc commun compris, l'estimation reste près de 0 % même quand le segment est signalé ;
aucun % n'est donc affiché.</li>
<li>Une estimation sous {MIN_SHOWN_PCT} % est affichée 0 % quand le segment n'est pas signalé ; quand il l'est, aucun %
n'est affiché. Un segment non signalé n'affiche jamais 70 % ou plus.</li>
<li>Lecture finale ({fr.RULES}) : règles fixes sur le % affiché et le signalement, sans modèle de langage. Les pourcentages
sont arrondis à la dizaine.</li>
<li>Affichage seulement : les probabilités, estimations et signalements enregistrés sont inchangés.</li>
</ul></div>"""
    return f"""<div><h3>How the shown % and the colours are set</h3><ul class="small">
<li>Significant flag: P(significant) above the segment's threshold (class_mapping.json).</li>
<li>Severe (red): flagged and estimated at 70% or more. Possible significant lesion (orange): flagged, with an estimate that
is lower or not usable.</li>
<li>The % is the model estimate, shown only for the proximal and mid RCA, proximal and mid LAD and proximal LCx. For the
other segments, left main included, the estimate stays near 0% even when the segment is flagged, so no % is shown.</li>
<li>An estimate below {MIN_SHOWN_PCT}% is shown 0% when the segment is not flagged; when it is flagged no % is shown. A
segment that is not flagged never shows 70% or more.</li>
<li>Final reading ({fr.RULES}): fixed rules on the shown % and the flag, no language model. Percentages are rounded to the
nearest 10.</li>
<li>Display only: the stored probabilities, estimates and flags are unchanged.</li>
</ul></div>"""


METHOD = """<div><h3>How the reading is made</h3><p class="small">Up to 10 diagnostic left and right coronary runs (no PCI,
stent or post-PCI runs, selected by a procedure and view classifier) are read by a DeepCORO-CLIP video encoder and pooled
over the study. One output per segment gives the % stenosis, P(significant) and the calcification, thrombus and CTO
probabilities. The result does not say how many runs were read.</p></div>
<div><h3>Test performance and limits</h3><ul class="small">
<li>DeepCORO-CLIP on the MHI test set of DeepCORO-JEPA (3,194 studies): stenosis macro AUROC 0.846; mean correlation of the %
with the report 0.33. DeepCORO-JEPA on the same set: 0.879 for stenosis.</li>
<li>Average precision (macro): calcification 0.12, thrombus 0.33, CTO 0.13. Most of these flags are false alarms.</li>
<li>The model finds the segment, not the lesion inside it. The schema is drawn right dominant for every study.</li>
</ul><p class="muted small">Source: DeepCORO-JEPA container README (reference models).</p></div>"""
METHOD_FR = """<div><h3>Comment la lecture est faite</h3><p class="small">Jusqu'à 10 injections diagnostiques des coronaires
gauche et droite (sans ICP, stent ni injection post-ICP, choisies par un classificateur de procédure et de vue) sont lues
par un encodeur vidéo DeepCORO-CLIP et regroupées pour l'examen. Une sortie par segment donne le % de sténose,
P(significative) et les probabilités de calcification, de thrombus et de CTO. Le résultat n'indique pas combien
d'injections ont été lues.</p></div>
<div><h3>Performance sur l'ensemble test et limites</h3><ul class="small">
<li>DeepCORO-CLIP sur l'ensemble test ICM de DeepCORO-JEPA (3 194 examens) : AUROC macro de sténose 0,846 ; corrélation
moyenne du % avec le rapport 0,33. DeepCORO-JEPA sur le même ensemble : 0,879 pour la sténose.</li>
<li>Précision moyenne (macro) : calcification 0,12, thrombus 0,33, CTO 0,13. La plupart de ces signalements sont de fausses
alertes.</li>
<li>Le modèle repère le segment, pas la lésion à l'intérieur. Le schéma est dessiné en dominance droite pour tous les
examens.</li>
</ul><p class="muted small">Source : README du conteneur DeepCORO-JEPA (modèles de référence).</p></div>"""


def segments_of(predictions: dict, class_mapping: dict) -> dict:
    """The stored predictions as the segments coronary_report.py draws."""
    segs = {}
    for g, name in segment_names(class_mapping).items():
        p = predictions[name]
        cut = {k: class_mapping[f"{g}_{suffix}"]["threshold"] for k, (suffix, *_) in FINDINGS.items()}
        estimate, flagged = p["regression"], p["stenosis_prob"] > cut["stenosis"]
        pct = None
        if g in PERCENT_SEGMENTS:
            pct = int(estimate) if estimate >= MIN_SHOWN_PCT else None if flagged else 0
        if pct is not None and not flagged:
            pct = min(pct, severe_from(g) - 1)
        severe = flagged and pct is not None and pct >= severe_from(g)
        segs[g] = {"stenosis_pct": estimate, "prob_significant": p["stenosis_prob"], "prob_threshold": cut["stenosis"],
                   "significant": flagged, "display_pct": pct, "display_category": None if pct is None else category(pct),
                   "display_state": "severe" if severe else "possible" if flagged else "not_flagged"}
        for k in LESION_NAMES:
            prob = p[FINDINGS[k][1]]
            segs[g].update({k: prob > cut[k], f"{k}_prob": prob, f"{k}_threshold": cut[k]})
    return segs


def posterior_lv_text(v: dict, lang: str | None) -> str:
    """The posterior LV branch is not on the schema (as in DeepCORO-JEPA): its outputs are given with the method."""
    p = dec(lang, f"{shown(v['prob_significant'], v['prob_threshold'], 4)} / {v['prob_threshold']:.4f}")
    lesions = " · ".join(f"{'CTO' if k == 'cto' else (en, french)[lang == 'fr']} {lesion_value(v, {}, k, lang)}"
                         for k, en, french in (("calcif", "calcification", "calcification"),
                                               ("thrombus", "thrombus", "thrombus"), ("cto", "CTO", "CTO")))
    flag = say(lang, "flagged" if v["significant"] else "not flagged", "signalée" if v["significant"] else "non signalée")
    return say(lang, f"Posterior LV branch, not shown on the schema or in the reading: {flag}, P(significant) {p}; {lesions}.",
               f"Branche ventriculaire gauche postérieure, absente du schéma et de la lecture : {flag}, P(significative) {p} ; "
               f"{lesions}.")


def render_report(predictions: dict, class_mapping: dict, lang: str | None = None) -> str:
    """The report of checked predictions (report_input.checked_predictions). `lang`: "en", "fr", or None for headings and
    final reading in English and French, the rest in English."""
    segs = segments_of(predictions, class_mapping)
    posterior_lv = segs.pop("lvp")
    # the schema and the final reading do not take the lesion flags; their probabilities stay in the hover text
    drawn = {g: {**v, **dict.fromkeys(LESION_NAMES, False)} for g, v in segs.items()}
    states = {g: v["display_state"] for g, v in segs.items()}
    schema = schema_svg(drawn, {}, states=states, band_of={g: fr.band(v, g) for g, v in drawn.items()},
                        pct_label=lambda v: fr.rounded_text(v, lang), lang=lang)
    legend = band_legend(lang, green=("Not flagged, 0% or no %", "Non signalé" if lang is None else "Non signalé, 0 % ou sans %"),
                         red=("Severe: flagged and ≥70%", "Sévère" if lang is None else "Sévère : signalé et ≥70 %"))
    method = f"""{rules_text(lang)}
<div><h3>{say(lang, "Per segment: probabilities and thresholds", "Par segment : probabilités et seuils")}</h3>
<p class="muted small" style="margin-bottom:8px">{say(lang, "Bar on a square-root scale; the tick is the segment's threshold. Each value: probability / threshold.",
                                                   "Barre à l'échelle racine carrée ; le trait est le seuil du segment. Chaque valeur : probabilité / seuil.")}</p>
<div class="details">{detail_rows(segs, {}, states=states, lang=lang)}</div>
<p class="muted small">{posterior_lv_text(posterior_lv, lang)}</p></div>
{say(lang, METHOD, METHOD_FR)}"""
    return report_page("DeepCORO-CLIP", "generic", fr.final_reading({"segments": drawn}), schema,
                       say(lang, "Right dominant (not provided)", "Dominance droite (non fournie)"), legend,
                       compact_table({}, segs, {}, (), round_pct=True, lang=lang), list(say(lang, NOTES, NOTES_FR)),
                       say(lang, DISCLAIMER, DISCLAIMER_FR), method, lang)
