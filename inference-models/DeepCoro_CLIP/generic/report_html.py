"""Report of a DeepCoro_CLIP generic result, drawn like the DeepCORO-JEPA report: final reading, schema, segment table and
the method collapsed. The drawing is coronary_report.py and final_reading.py, the same files in both containers; this
module turns the stored predictions into what they draw and says what this model does not give. Pure Python (no torch).

What is shown, from numbers the model returns (none is recomputed and none is changed in the JSON):

- the stenosis call: P(significant) above the segment's threshold in class_mapping.json. Flagged and shown at or above 70%
  is severe (so only a segment of PERCENT_SEGMENTS can be), and occluded at 100%; every other flagged segment has the
  state "possible" and reads the word of its %, without flag words (final reading rules fr9, those of DeepCORO-JEPA 2.2.14), or
  "flagged by the model, to verify" when it has no %, since it has no other word. A result stored by 1.2.2 or 1.2.3 (fr8) is
  drawn with fr9. A result stored by 1.2.1 or earlier names no rules and is drawn as before, with fr3 ("possible significant lesion");
- the %: only for the segments of PERCENT_SEGMENTS, from 5% up. It is the whole number of the estimate as the page and the
  stored diagnosis print it, with one decimal: 69.96 is printed 70.0% and is shown 70%, severe (1.2.2 showed 69%). The
  estimate of the others usually stays near 0% even when the segment is flagged, so a % there would read as "no stenosis". The estimate that is not shown is in the hover text and
  in the method details;
- nothing is called normal and nothing is green: the result does not say which coronary arteries were imaged, so a segment
  that is not flagged may also not have been seen. It is grey, "stenosis not flagged";
- calcification, thrombus and CTO calls: named in the vessel lines and tagged in the segment table, not drawn on the schema.
  Thrombus and CTO calls are also listed under the final reading. Most of their thresholds are low (many below 0.01) and
  they are raised in many studies, so the stored "urgent evaluation" text is not printed.
"""
from __future__ import annotations

from html import escape

import final_reading as fr
from coronary_report import (CSS, CSS_COMPACT, LESION_NAMES, band_legend, category, compact_table, dec, detail_rows, estimate_text, lesion_value,
                             printed_estimate, report_page, say, schema_svg, severe_from, shown)
from report_input import FINAL_READING_RULES, FINDINGS, segment_names

PERCENT_SEGMENTS = ("prox_rca", "mid_rca", "prox_lad", "mid_lad", "prox_lcx")
MIN_SHOWN_PCT = 5  # no % is shown for an estimate below this

DISCLAIMER = ("Research model, not for clinical decisions. Check every reading on the angiogram. The stenosis, "
              "calcification, thrombus and CTO flags raise many false alarms.")
DISCLAIMER_FR = ("Modèle de recherche, ne pas utiliser pour la décision clinique. Vérifier chaque lecture sur "
                 "l'angiographie. Les signalements de sténose, de calcification, de thrombus et de CTO donnent "
                 "beaucoup de fausses alertes.")
NOTES = (f"“–”: no % is shown, because the model gives no usable % for this segment or its estimate is below "
         f"{MIN_SHOWN_PCT}%. The estimate is in the hover text and the method details.",
         "Calcified, Thrombus and CTO flag: each segment has its own threshold, often below 0.03 and 0.5 for some; they are "
         "raised in many studies. They are not drawn on the schema; probabilities and thresholds are in the method details.",
         "Not provided by this model: coronary dominance, occlusion (100%), LAD FFR/iFR, stent, and the images where the "
         "model looked.")
NOTES_FR = (f"« – » : aucun % n'est affiché, car le modèle ne donne pas de % utilisable pour ce segment ou son estimation "
            f"est sous {MIN_SHOWN_PCT} %. L'estimation est dans le texte de survol et les détails de la méthode.",
            "Calcifié, Thrombus et CTO signalée : chaque segment a son seuil, souvent sous 0,03 et à 0,5 pour certains ; "
            "signalés dans beaucoup d'examens. Ils ne sont pas dessinés sur le schéma ; probabilités et seuils dans les "
            "détails de la méthode.",
            "Non fourni par ce modèle : dominance coronaire, occlusion (100 %), FFR/iFR de l'IVA, stent et images où le "
            "modèle a regardé.")
# From fr8: the % is the raw regression output (DeepCORO_CLIP docs/output_labels_and_thresholds.md: "compressed toward low values")
RAW_PCT = ("The % of this model is its raw output: it is not calibrated and tends to be too low, so a lesion flagged by the model can be "
           "more severe than the word of its % says.",
           "Le % de ce modèle est sa sortie brute : il n'est pas calibré et tend à être trop bas ; une lésion signalée par le modèle "
           "peut donc être plus sévère que ne le dit le mot de son %.")
NOT_PROVIDED = (("coronary dominance, occlusion (100%), LAD", "coronary dominance, a separate occlusion output (a flagged stenosis "
                 "shown at 100% reads occluded), LAD"),
                ("dominance coronaire, occlusion (100 %), FFR", "dominance coronaire, sortie propre à l'occlusion (une sténose "
                 "signalée affichée à 100 % se lit occluse), FFR"))


def table_notes(lang: str | None, rules: str) -> list[str]:
    """The notes under the segment table."""
    french, notes = lang == "fr", list(say(lang, NOTES, NOTES_FR))
    if rules not in fr.FLAG_WORDS_RULES:
        return notes
    return [RAW_PCT[french], *(n.replace(*NOT_PROVIDED[french]) for n in notes)]


SIDES = ("The result does not record which coronary arteries were imaged: “not flagged” can also mean not seen.",
         "Le résultat n'indique pas quelles coronaires ont été filmées : « non signalée » peut aussi vouloir dire non vue.")
NAME_LV = ("posterior LV branch", "branche ventriculaire gauche postérieure")


UNREAD = ("No reading: the model could not read any video of this study.",
          "Aucune lecture : le modèle n'a pu lire aucune vidéo de cet examen.")
UNREAD_NOTE = ("This says nothing about the coronary arteries. Read the angiogram, and run the model again if the images can be "
               "opened in the viewer.",
               "Cela ne dit rien des coronaires. Lire l'angiographie, et relancer le modèle si les images s'ouvrent dans le "
               "visualiseur.")
UNREAD_OLD = ("This result was stored by an earlier version, which gave the same answer when the analysis itself failed.",
              "Ce résultat a été enregistré par une version antérieure, qui donnait la même réponse quand l'analyse "
              "elle-même échouait.")


def unread_page(lang: str | None = None, old: bool = False) -> str:
    """The page of a study without a video the model could read: no schema, no segment, no finding. `lang` None: English,
    then French. `old`: a result of 1.1.3 or earlier, which does not tell this from a failed analysis."""
    texts = (UNREAD, UNREAD_NOTE, *((UNREAD_OLD,) if old else ()))
    cards = "".join(f'<section class="card" lang="{code}"><h2>{escape(texts[0][i])}</h2>'
                    + "".join(f'<p class="note-line">{escape(t[i])}</p>' for t in texts[1:]) + "</section>"
                    for i, code in enumerate(("en", "fr")) if lang in (None, code))
    return f"""<!doctype html>
<html lang="{lang or "en"}"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>{say(lang, "DeepCORO-CLIP Coronary Report", "Rapport coronarien DeepCORO-CLIP")}</title>
<style>{CSS}{CSS_COMPACT}</style></head><body>
<div class="wrap">
<header>
  <div><div class="eyebrow">{say(lang, "AI coronary angiography reading", "Lecture de la coronarographie par IA")}</div>
  <h1>DeepCORO-CLIP generic</h1></div>
  <div class="meta"><span class="research">{say(lang, "Research use only", "Recherche uniquement")}</span></div>
</header>
{cards}
</div></body></html>"""


def rules_text(lang: str | None, rules: str, stored_rules: str | None = None) -> str:
    """How the % and the colours are set, in the words of `rules` (fr3: results stored by 1.2.1 or earlier)."""
    if rules in fr.FLAG_WORDS_RULES:
        return rules_text_fr9(lang, *fr.rules_names(rules, stored_rules))
    if lang == "fr":
        return f"""<div><h3>Comment le % affiché et les couleurs sont établis</h3><ul class="small">
<li>Signalement significatif : P(significative) au-dessus du seuil du segment (class_mapping.json).</li>
<li>Sévère (rouge) : signalé et estimé à 70 % ou plus. Lésion significative possible (jaune, contour en tirets) : signalé, avec une estimation
plus basse ou non utilisable.</li>
<li>Le % est l'estimation du modèle, affichée seulement pour la CD proximale et moyenne, l'IVA proximale et moyenne et la Cx
proximale. Pour les autres segments, tronc commun compris, l'estimation reste le plus souvent près de 0 % même quand le
segment est signalé (381 résultats de l'ICM) ; aucun % n'est donc affiché. Une estimation sous {MIN_SHOWN_PCT} % n'est pas
affichée non plus. L'estimation non affichée est donnée ci-dessous (« est. »).</li>
<li>Gris : sténose non signalée et aucun % affiché. Ce n'est pas un résultat normal : le segment peut ne pas avoir été
filmé.</li>
<li>Lecture finale ({rules}) : règles fixes sur le % affiché et le signalement, sans modèle de langage. Les pourcentages
sont arrondis à la dizaine ; un segment qui n'est pas sévère n'affiche jamais plus de ~65 %.</li>
<li>Affichage seulement : les probabilités, estimations et signalements enregistrés sont inchangés.</li>
</ul></div>"""
    return f"""<div><h3>How the shown % and the colours are set</h3><ul class="small">
<li>Significant flag: P(significant) above the segment's threshold (class_mapping.json).</li>
<li>Severe (red): flagged and estimated at 70% or more. Possible significant lesion (yellow, dashed outline): flagged, with an estimate that
is lower or not usable.</li>
<li>The % is the model estimate, shown only for the proximal and mid RCA, proximal and mid LAD and proximal LCx. For the
other segments, left main included, the estimate usually stays near 0% even when the segment is flagged (381 MHI results),
so no % is shown. An estimate below {MIN_SHOWN_PCT}% is not shown either. An estimate that is not shown is given below
("est.").</li>
<li>Grey: stenosis not flagged and no % shown. This is not a normal finding: the segment may not have been imaged.</li>
<li>Final reading ({rules}): fixed rules on the shown % and the flag, no language model. Percentages are rounded to the
nearest 10; a segment that is not severe never shows more than ~65%.</li>
<li>Display only: the stored probabilities, estimates and flags are unchanged.</li>
</ul></div>"""


def rules_text_fr9(lang: str | None, rules_en: str, rules_fr: str) -> str:
    if lang == "fr":
        return f"""<div><h3>Comment le % affiché et les couleurs sont établis</h3><ul class="small">
<li>Signalement du modèle : P(significative), la probabilité d'une sténose rapportée de 70 % ou plus (tronc commun 50 %), au-dessus du seuil du segment (class_mapping.json).</li>
<li>Sévère (rouge) : sténose signalée et affichée à 70 % ou plus. Jaune, contour en tirets :
sténose signalée et affichée sous 70 %, ou signalée sans % affiché, quelle que soit l'estimation.</li>
<li>Le % est l'estimation du modèle, affichée seulement pour la CD proximale et moyenne, l'IVA proximale et moyenne et la Cx
proximale. Pour les autres segments, tronc commun compris, l'estimation reste le plus souvent près de 0 % même quand le
segment est signalé (381 résultats de l'ICM) ; aucun % n'est donc affiché et la lecture ne donne que le signalement. Une
estimation sous {MIN_SHOWN_PCT} % n'est pas affichée non plus. L'estimation non affichée est donnée ci-dessous (« est. »).</li>
<li>Gris : sténose non signalée et aucun % affiché. Ce n'est pas un résultat normal : le segment peut ne pas avoir été
filmé.</li>
<li>Lecture finale ({rules_fr}) : règles fixes sur le % affiché et le signalement, sans modèle de langage. Le mot suit le %
affiché exact : sous 30 % légère, 30–49 % légère à modérée, 50–69 % modérée, 70–89 % sévère, 90–99 % critique, 100 % occluse. Le % imprimé à
côté est arrondi à la dizaine, ou au multiple de 5 inférieur si la dizaine atteint le mot suivant (48 % se lit ~45 %). Une
sténose non signalée n'est jamais affichée au-dessus de 69 %.</li>
<li>Affichage seulement : les probabilités, estimations et signalements enregistrés sont inchangés.</li>
</ul></div>"""
    return f"""<div><h3>How the shown % and the colours are set</h3><ul class="small">
<li>Model flag: P(significant), the probability of a reported stenosis of 70% or more (left main 50%), above the segment's threshold (class_mapping.json).</li>
<li>Severe (red): flagged and shown at 70% or more. Yellow, dashed outline: flagged and shown
below 70%, or flagged without a shown %, whatever the estimate.</li>
<li>The % is the model estimate, shown only for the proximal and mid RCA, proximal and mid LAD and proximal LCx. For the
other segments, left main included, the estimate usually stays near 0% even when the segment is flagged (381 MHI results),
so no % is shown and the reading gives the flag alone. An estimate below {MIN_SHOWN_PCT}% is not shown either. An estimate that is
not shown is given below ("est.").</li>
<li>Grey: stenosis not flagged and no % shown. This is not a normal finding: the segment may not have been imaged.</li>
<li>Final reading ({rules_en}): fixed rules on the shown % and the flag, no language model. The word follows the exact shown %:
below 30% mild, 30–49% mild to moderate, 50–69% moderate, 70–89% severe, 90–99% critical, 100% occluded. The % printed next to it is rounded to
the nearest 10, or to the 5 below when that would reach the next word (48% reads ~45%). A segment that is not flagged is never
shown above 69%.</li>
<li>Display only: the stored probabilities, estimates and flags are unchanged.</li>
</ul></div>"""


def legend(lang: str | None, rules: str) -> str:
    grey = ("Stenosis not flagged (not a normal finding)", "Sténose non signalée" + (" (pas un résultat normal)" if lang else ""))
    if rules not in fr.FLAG_WORDS_RULES:
        return band_legend(lang, grey=grey, red=("Severe: flagged and ≥70%", "Sévère" if lang is None else "Sévère : signalé et ≥70 %"))
    return band_legend(lang, grey=grey, yellow=("Not severe: 1–69%", "Non sévère : 1–69 %"),
                       possible=("Dashed outline: stenosis shown below 70%, or without a %, with P(significant) above its threshold",
                                 "Contour en tirets : sténose affichée sous 70 %, ou sans %, avec P(significative) au-dessus de son seuil"),
                       red=("Severe: flagged and shown ≥70%; critical ≥90%; occluded 100%", "Sévère, critique ou occluse"
                            if lang is None else "Sévère : signalée et affichée ≥70 % ; critique ≥90 % ; occluse 100 %"))


METHOD = """<div><h3>How the reading is made</h3><p class="small">Up to 10 diagnostic left and right coronary runs (no PCI,
stent or post-PCI runs, selected by a procedure and view classifier) are read by a DeepCORO-CLIP video encoder and pooled
over the study. One output per segment gives the % stenosis, P(significant) and the calcification, thrombus and CTO
probabilities. The result does not say how many runs were read, or of which side.</p></div>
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
d'injections ont été lues, ni de quel côté.</p></div>
<div><h3>Performance sur l'ensemble test et limites</h3><ul class="small">
<li>DeepCORO-CLIP sur l'ensemble test ICM de DeepCORO-JEPA (3 194 examens) : AUROC macro de sténose 0,846 ; corrélation
moyenne du % avec le rapport 0,33. DeepCORO-JEPA sur le même ensemble : 0,879 pour la sténose.</li>
<li>Précision moyenne (macro) : calcification 0,12, thrombus 0,33, CTO 0,13. La plupart de ces signalements sont de fausses
alertes.</li>
<li>Le modèle repère le segment, pas la lésion à l'intérieur. Le schéma est dessiné en dominance droite pour tous les
examens.</li>
</ul><p class="muted small">Source : README du conteneur DeepCORO-JEPA (modèles de référence).</p></div>"""


def segments_of(predictions: dict, class_mapping: dict, rules: str = FINAL_READING_RULES) -> dict:
    """The stored predictions as the segments coronary_report.py draws. Under SEVERITY_RULES the shown % follows the estimate
    as it is printed, with one decimal; under fr3 (1.2.1 or earlier) the raw estimate."""
    segs = {}
    for g, name in segment_names(class_mapping).items():
        p = predictions[name]
        cut = {k: class_mapping[f"{g}_{suffix}"]["threshold"] for k, (suffix, *_) in FINDINGS.items()}
        estimate, flagged = p["regression"], p["stenosis_prob"] > cut["stenosis"]
        pct, printed = None, printed_estimate(estimate) if rules in fr.SEVERITY_RULES else estimate
        if g in PERCENT_SEGMENTS and printed >= MIN_SHOWN_PCT:
            pct = int(printed)
        if pct is not None and not flagged:
            pct = min(pct, severe_from(g) - 1)
        severe = flagged and pct is not None and pct >= severe_from(g)
        segs[g] = {"stenosis_pct": estimate, "prob_significant": p["stenosis_prob"], "prob_threshold": cut["stenosis"],
                   "significant": flagged, "display_pct": pct, "display_category": None if pct is None else category(pct),
                   "display_state": "severe" if severe else "possible" if flagged else "not_flagged",
                   "below_severe": True}
        for k in LESION_NAMES:
            prob = p[FINDINGS[k][1]]
            segs[g].update({k: prob > cut[k], f"{k}_prob": prob, f"{k}_threshold": cut[k]})
    return segs


def posterior_lv_text(v: dict, lang: str | None, flag_words: bool = False) -> str:
    """The posterior LV branch is not on the schema (as in DeepCORO-JEPA): its outputs are given with the method."""
    p = dec(lang, f"{shown(v['prob_significant'], v['prob_threshold'], 4)} / {v['prob_threshold']:.4f}")
    estimate = estimate_text(v, lang, whole=not flag_words)
    lesions = " · ".join(f"{'CTO' if k == 'cto' else (en, french)[lang == 'fr']} {lesion_value(v, {}, k, lang)}"
                         for k, en, french in (("calcif", "calcification", "calcification"),
                                               ("thrombus", "thrombus", "thrombus"), ("cto", "CTO", "CTO")))
    flag = say(lang, "flagged" if v["significant"] else "not flagged", "signalée" if v["significant"] else "non signalée")
    return say(lang, f"Posterior LV branch, not shown on the schema or in the reading: {flag}, P(significant) {p}, est. {estimate}; {lesions}.",
               f"Branche ventriculaire gauche postérieure, absente du schéma et de la lecture : {flag}, P(significative) {p}, est. {estimate} ; "
               f"{lesions}.")


def reading_notes(segs: dict) -> dict:
    """What a reader must see with the final reading, {"en": [...], "fr": [...]}: the segments with a thrombus or CTO call,
    the calls of the posterior LV branch, which has no vessel line, and that the imaged arteries are not known."""
    notes = {"en": [], "fr": []}
    for i, code in enumerate(notes):
        names, colon = {**(fr.NAME_EN, fr.NAME_FR)[i], "lvp": NAME_LV[i]}, (": ", " : ")[i]
        listed = [f"{fr.CALLS[k][i].capitalize() if k != 'cto' else fr.CALLS[k][i]}{colon}{', '.join(names[g] for g in hit)}. "
                  for k in ("thrombus", "cto") if (hit := [g for g, v in segs.items() if v[k]])]
        if listed:
            notes[code].append("".join(listed) + ("These flags raise many false alarms: check them on the angiogram.",
                                                  "Ces signalements donnent beaucoup de fausses alertes : à vérifier sur "
                                                  "l'angiographie.")[i])
        lvp = segs["lvp"]
        found = [word[i] for hit, word in ((lvp["significant"], ("stenosis", "sténose")), (lvp["calcif"], ("calcification",) * 2),
                                           (lvp["thrombus"], ("thrombus",) * 2), (lvp["cto"], ("CTO",) * 2)) if hit]
        if found:
            notes[code].append((f"Flagged on the {NAME_LV[0]}, which is not on the schema: ",
                                f"Signalé sur la {NAME_LV[1]}, absente du schéma : ")[i] + ", ".join(found) + ".")
        notes[code].append(SIDES[i])
    return notes


def render_report(predictions: dict, class_mapping: dict, lang: str | None = None, rules: str = FINAL_READING_RULES) -> str:
    """The report of checked predictions (report_input.checked_predictions). `lang`: "en", "fr", or None for headings and
    final reading in English and French, the rest in English. `rules`: those of the result (report_input.reading_rules)."""
    stored_rules, rules = rules, fr.drawn_rules(rules)
    flag_words = rules in fr.FLAG_WORDS_RULES
    segs = segments_of(predictions, class_mapping, rules)
    notes = reading_notes(segs)
    posterior_lv = segs.pop("lvp")
    if rules in fr.SEVERITY_RULES:  # a flagged estimate of 100% is occluded (what is not flagged is shown below 70%)
        segs = {g: {**v, "display_category": "occluded", "occluded_by_estimate": True} if v["display_pct"] == 100 else v
                for g, v in segs.items()}
    segs = fr.with_severity(segs, rules)  # the word of each shown %; nothing under fr3
    # the lesion calls are named in the vessel lines, not drawn on the schema; their probabilities are in the hover text
    drawn = {g: {**v, **dict.fromkeys(LESION_NAMES, False), "calls": [k for k in LESION_NAMES if v[k]]} for g, v in segs.items()}
    states = {g: v["display_state"] for g, v in segs.items()}
    schema = schema_svg(drawn, {}, states=states, band_of={g: fr.band(v, g) for g, v in drawn.items()},
                        pct_label=lambda v, g: fr.rounded_text(v, g, lang), lang=lang, flag_words=flag_words)
    method = f"""{rules_text(lang, rules, stored_rules)}
<div><h3>{say(lang, "Per segment: probabilities and thresholds", "Par segment : probabilités et seuils")}</h3>
<p class="muted small" style="margin-bottom:8px">{say(lang, "Bar on a square-root scale; the tick is the segment's threshold. Each value: probability / threshold.",
                                                   "Barre à l'échelle racine carrée ; le trait est le seuil du segment. Chaque valeur : probabilité / seuil.")}</p>
<div class="details">{detail_rows(segs, {}, states=states, lang=lang, flag_words=flag_words)}</div>
<p class="muted small">{posterior_lv_text(posterior_lv, lang, flag_words)}</p></div>
{say(lang, METHOD, METHOD_FR)}"""
    return report_page("DeepCORO-CLIP", "generic", {**fr.final_reading({"segments": drawn}, rules), "notes": notes}, schema,
                       say(lang, "Right dominant (not provided)", "Dominance droite (non fournie)"), legend(lang, rules),
                       compact_table({}, segs, {}, (), round_pct=True, lang=lang, flag_words=flag_words), table_notes(lang, rules),
                       say(lang, DISCLAIMER, DISCLAIMER_FR), method, lang)
