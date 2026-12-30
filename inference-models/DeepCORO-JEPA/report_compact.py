"""Compact report of container 2.2.4 results (`predictions.final_reading`): the final reading at the top, the schema
coloured by severity (green: no CAD; yellow: 1-69%, a lesion flagged below the limit included, dashed; red: severe or
occluded), a short table (segment, %, category) and the attention crops. Probabilities, thresholds, the display rules
and the method sit in one collapsed "Method details" section. Results stored before 2.2.4 are drawn by
report_html.render_report exactly as before. `lang`: "en" or "fr" for a report in one language; None for the report
that prints headings and the final reading in English and French, with the method in English. Pure Python (no torch).
"""
from __future__ import annotations

from html import escape

import final_reading as fr
from coronary_report import (LESION_NAMES, NOT_IMAGED_TEXT, SIDE_LABEL, band_legend, both, compact_table, dec, detail_rows,
                             displayed_pct, is_occluded, legend_cartoon, lesion_name, percent, report_page, say,
                             schema_svg, seg_name, shown)
from display_calibration import calibration
from report_html import CHANCE_FIGURES, MODEL_REPORT_FACTS, OPPOSITE_SIDE_WARN, model_dominance_note, run_name, states_of, study_lesion_text

METHOD_STEPS = """<ol class="steps">
<li><b>Input.</b> Up to 12 diagnostic left and right coronary runs (no PCI, stent or ventriculography runs), 16 frames
each, every second frame, centred on peak opacification.</li>
<li><b>Pass 1.</b> An EchoJEPA ViT-L video encoder reads each run at 224 px and predicts 26 SYNTAX segment masks on
every frame. The masks are grouped into the 18 report segments.</li>
<li><b>Masking.</b> Each segment is read from the pixels inside its own mask.</li>
<li><b>Pass 2.</b> Up to 4 crops per segment (320 px) follow the segment across frames and are read by the same
encoder.</li>
<li><b>Readout.</b> Attention pooling over runs and crops gives, per segment, the % stenosis, P(significant), the
calcification, thrombus and CTO probabilities, P(occluded) and P(stent). Other heads give LAD FFR/iFR, study-level
lesion probabilities and a dominance estimate.</li>
</ol>"""

METHOD_STEPS_FR = """<ol class="steps">
<li><b>Entrée.</b> Jusqu'à 12 injections diagnostiques des coronaires gauche et droite (sans ICP, stent ni
ventriculographie), 16 images chacune, une image sur deux, centrées sur l'opacification maximale.</li>
<li><b>Passe 1.</b> Un encodeur vidéo EchoJEPA ViT-L lit chaque injection à 224 px et prédit 26 masques de segments
SYNTAX sur chaque image. Les masques sont regroupés en 18 segments du rapport.</li>
<li><b>Masquage.</b> Chaque segment est lu à partir des pixels de son propre masque.</li>
<li><b>Passe 2.</b> Jusqu'à 4 recadrages par segment (320 px) suivent le segment d'une image à l'autre et sont lus par
le même encodeur.</li>
<li><b>Sorties.</b> Une agrégation par attention sur les injections et les recadrages donne, par segment, le % de
sténose, P(significative), les probabilités de calcification, de thrombus et de CTO, P(occlusion) et P(stent). D'autres
sorties donnent la FFR/iFR de l'IVA, les probabilités de lésion pour l'examen et une estimation de la dominance.</li>
</ol>"""

PERFORMANCE = """<div><h3>Test performance (MHI, 3,194 studies)</h3><dl>
<dt>Stenosis, macro AUROC (17 segments)</dt><dd>0.879</dd>
<dt>Significant flag: sensitivity / specificity</dt><dd>0.78 / 0.80</dd>
<dt>Significant flag: PPV / NPV</dt><dd>0.25 / 0.98</dd>
<dt>100% (occluded), main vessels: sensitivity / specificity</dt><dd>0.34 / 0.997</dd>
<dt>100% (occluded): PPV</dt><dd>0.63</dd>
<dt>LAD FFR/iFR, AUROC</dt><dd>0.71</dd>
<dt>Calcification / CTO flags: sensitivity</dt><dd>0.19 / 0.36</dd>
<dt>Calcification / CTO flags: PPV</dt><dd>0.26 / 0.19</dd>
<dt>Thrombus flag: sensitivity / PPV</dt><dd>0.38 / 0.42</dd>
<dt>Possible stent (post-PCI validation): sensitivity / PPV</dt><dd>0.44 / 0.49</dd>
</dl><p class="muted small">Of segments shown 100% (occluded) on test, 63% were reported 100%, 14% 90–95% and 20% below
70%. Distal segments and branches agree less with the report. Thresholds were set on the MHI validation split and
have not been tested at another site.</p></div>"""

PERFORMANCE_FR = """<div><h3>Performance sur l'ensemble test (ICM, 3 194 examens)</h3><dl>
<dt>Sténose, AUROC macro (17 segments)</dt><dd>0,879</dd>
<dt>Signalement significatif : sensibilité / spécificité</dt><dd>0,78 / 0,80</dd>
<dt>Signalement significatif : VPP / VPN</dt><dd>0,25 / 0,98</dd>
<dt>100 % (occlus), vaisseaux principaux : sensibilité / spécificité</dt><dd>0,34 / 0,997</dd>
<dt>100 % (occlus) : VPP</dt><dd>0,63</dd>
<dt>FFR/iFR de l'IVA, AUROC</dt><dd>0,71</dd>
<dt>Signalements de calcification / CTO : sensibilité</dt><dd>0,19 / 0,36</dd>
<dt>Signalements de calcification / CTO : VPP</dt><dd>0,26 / 0,19</dd>
<dt>Signalement de thrombus : sensibilité / VPP</dt><dd>0,38 / 0,42</dd>
<dt>Stent possible (validation post-ICP) : sensibilité / VPP</dt><dd>0,44 / 0,49</dd>
</dl><p class="muted small">Parmi les segments affichés 100 % (occlus) sur l'ensemble test, 63 % étaient rapportés à
100 %, 14 % à 90–95 % et 20 % sous 70 %. Les segments distaux et les branches concordent moins avec le rapport. Les
seuils ont été fixés sur la validation de l'ICM et n'ont pas été évalués dans un autre centre.</p></div>"""

PERFORMANCE_V26 = """<div><h3>Held-out performance (MHI test set, 2,148 studies, read once)</h3><dl>
<dt>Stenosis, macro AUROC (17 segments)</dt><dd>0.911</dd>
<dt>Stenosis %, mean Pearson r (17 segments)</dt><dd>0.56</dd>
<dt>Significant flag: sensitivity / specificity</dt><dd>0.83 / 0.84</dd>
<dt>Shown severe: sensitivity / specificity</dt><dd>0.60 / 0.96</dd>
<dt>LAD FFR/iFR, AUROC</dt><dd>0.68</dd>
</dl><h3>At the thresholds in use (MHI validation set, 4,647 studies)</h3><dl>
<dt>Significant flag: PPV / NPV</dt><dd>0.27 / 0.98</dd>
<dt>100% (occluded), main vessels: sensitivity / specificity</dt><dd>0.31 / 0.995</dd>
<dt>100% (occluded): PPV</dt><dd>0.50</dd>
<dt>Calcification / CTO flags: sensitivity</dt><dd>0.23 / 0.37</dd>
<dt>Calcification / CTO flags: PPV</dt><dd>0.30 / 0.20</dd>
<dt>Thrombus flag: sensitivity / PPV</dt><dd>0.26 / 0.24</dd>
<dt>Possible stent (post-PCI validation): sensitivity / PPV</dt><dd>0.45 / 0.49</dd>
</dl><p class="muted small">Of the segments shown 100% (occluded) on validation, 50% were reported 100%, 9% 90–98% and 34%
below 70%. Distal and branch segments agree less with the report. Thresholds were chosen on the MHI validation split and
have not been tested at another site.</p></div>"""

PERFORMANCE_V26_FR = """<div><h3>Performance sur l'ensemble test (ICM, 2 148 examens, lu une seule fois)</h3><dl>
<dt>Sténose, AUROC macro (17 segments)</dt><dd>0,911</dd>
<dt>% de sténose, r de Pearson moyen (17 segments)</dt><dd>0,56</dd>
<dt>Signalement significatif : sensibilité / spécificité</dt><dd>0,83 / 0,84</dd>
<dt>Affiché sévère : sensibilité / spécificité</dt><dd>0,60 / 0,96</dd>
<dt>FFR/iFR de l'IVA, AUROC</dt><dd>0,68</dd>
</dl><h3>Aux seuils utilisés (validation de l'ICM, 4 647 examens)</h3><dl>
<dt>Signalement significatif : VPP / VPN</dt><dd>0,27 / 0,98</dd>
<dt>100 % (occlus), vaisseaux principaux : sensibilité / spécificité</dt><dd>0,31 / 0,995</dd>
<dt>100 % (occlus) : VPP</dt><dd>0,50</dd>
<dt>Signalements de calcification / CTO : sensibilité</dt><dd>0,23 / 0,37</dd>
<dt>Signalements de calcification / CTO : VPP</dt><dd>0,30 / 0,20</dd>
<dt>Signalement de thrombus : sensibilité / VPP</dt><dd>0,26 / 0,24</dd>
<dt>Stent possible (validation post-ICP) : sensibilité / VPP</dt><dd>0,45 / 0,49</dd>
</dl><p class="muted small">Parmi les segments affichés 100 % (occlus) en validation, 50 % étaient rapportés à 100 %,
9 % à 90–98 % et 34 % sous 70 %. Les segments distaux et les branches concordent moins avec le rapport. Les seuils ont
été fixés sur la validation de l'ICM et n'ont pas été évalués dans un autre centre.</p></div>"""

LIMITS = """<div><h3>Limits</h3><ul class="small">
<li>The marks sit at the middle of each segment. The model finds the segment, not the lesion inside it: on an external
set (ARCADE) its attention peak fell inside the expert lesion box 53% of the time.</li>
<li>The posterior LV branch has no training target and is not shown.</li>
<li>Without a run of one coronary side, that side is reported as not imaged: the model cannot read a vessel that is
not on screen.</li>
<li>The CTO / acute tag of an occlusion is weak.</li>
<li>The principal investigator released model v19 on a post-hoc endpoint (occlusion detection); its pre-registered
release rule was not met.</li>
</ul></div>"""


LIMITS_FR = """<div><h3>Limites</h3><ul class="small">
<li>Les marques sont placées au milieu de chaque segment. Le modèle repère le segment, pas la lésion à l'intérieur : sur
un ensemble externe (ARCADE), son pic d'attention tombait dans la boîte de lésion de l'expert 53 % du temps.</li>
<li>La branche ventriculaire gauche postérieure n'a pas de cible d'entraînement et n'est pas affichée.</li>
<li>Sans injection d'un côté coronaire, ce côté est rapporté comme non imagé : le modèle ne peut pas lire un vaisseau
absent de l'écran.</li>
<li>L'étiquette CTO / aiguë d'une occlusion est peu fiable.</li>
<li>Le chercheur principal a autorisé le modèle v19 sur un critère post hoc (détection des occlusions) ; la règle
d'autorisation préenregistrée n'était pas atteinte.</li>
</ul></div>"""


# v19 only: its release did not meet the pre-registered rule; v26 did
RELEASE_LIMIT = """<li>The principal investigator released model v19 on a post-hoc endpoint (occlusion detection); its pre-registered
release rule was not met.</li>
"""
RELEASE_LIMIT_FR = """<li>Le chercheur principal a autorisé le modèle v19 sur un critère post hoc (détection des occlusions) ; la règle
d'autorisation préenregistrée n'était pas atteinte.</li>
"""
# Figures and limits of the model that produced the result: (performance, limits), English and French
MODEL_TEXTS = {
    "v19": ((PERFORMANCE, LIMITS), (PERFORMANCE_FR, LIMITS_FR)),
    "v26": ((PERFORMANCE_V26, LIMITS.replace(RELEASE_LIMIT, "")),
            (PERFORMANCE_V26_FR, LIMITS_FR.replace(RELEASE_LIMIT_FR, ""))),
}


PER_SEGMENT = """<h3>Per segment: P(significant) and threshold</h3><p class="muted small" style="margin-bottom:8px">Bar on a
square-root scale; the tick is the segment's validation threshold. Significant: ≥70% (left main ≥50%).</p>"""
PER_SEGMENT_FR = """<h3>Par segment : P(significative) et seuil</h3><p class="muted small" style="margin-bottom:8px">Barre à
l'échelle racine carrée ; le trait est le seuil de validation du segment. Significative : ≥70 % (tronc commun ≥50 %).</p>"""


# From fr8 the texts name the flag by its output, not as "significant": (before, after), in either language
FLAG_WORDS = (
    ("<dt>Significant flag:", "<dt>Model flag (output significant):"),
    ("<dt>Signalement significatif :", "<dt>Signalement du modèle (sortie significant) :"),
    ("Significant: ≥70% (left main ≥50%).", "P(significant) is the probability of a reported stenosis ≥70% (left main ≥50%)."),
    ("Significative : ≥70 % (tronc commun ≥50 %).", "P(significative) est la probabilité d'une sténose rapportée ≥70 % (tronc commun ≥50 %)."),
    ("100 % (occlus)", "100 % (occluse)"),  # the stenosis, like the other words of the page
)


def flag_worded(text: str, rules: str) -> str:
    """`text` with the words of FLAG_WORDS under the rules that have them, unchanged under earlier rules."""
    for before, after in FLAG_WORDS if rules in fr.FLAG_WORDS_RULES else ():
        text = text.replace(before, after)
    return text


def _knots(version: str) -> str:
    t = calibration(version)
    return ", ".join(f"{x:g}→{y:g}" for x, y in zip(t["knots"]["estimate_pct"], t["knots"]["display_pct"]))


# The words of a segment in the final reading, by rules: (EN, FR)
WORDS_FROM_FR7 = ("""The word follows the exact shown %: below 30% mild, 30–49% mild to moderate, 50–69% moderate, 70–89% severe,
90–99% critical, 100% occluded; the left main reads severe at 45–89%. The % printed next to it is
rounded to the nearest 10, or to the 5 below when that would reach the next word (47% reads ~45%, but severe ~50% for the left main). A flagged segment shown below
70% (left main 45%) keeps its word. Unflagged segments below 30% are summed up as mild
disease.""",
             """Le mot suit le % affiché exact : sous 30 % légère, 30–49 % légère à modérée, 50–69 % modérée, 70–89 %
sévère, 90–99 % critique, 100 % occluse ; le tronc commun se lit sévère à 45–89 %.
Le % imprimé à côté est arrondi à la dizaine, ou au multiple de 5 inférieur si la dizaine atteint le mot suivant (47 % se lit
~45 %, mais sévère ~50 % pour le tronc commun). Un segment signalé affiché sous 70 % (tronc commun 45 %) garde son mot. Les
segments non signalés sous 30 % sont résumés comme atteinte légère.""")
WORDS_BEFORE_FR7 = ("""Percentages are rounded
to the nearest 10. Severe ≥90% reads critical. A possible lesion reads mild to moderate (&lt;30%) or moderate to
severe (≥30%). Unflagged 30–49% reads moderate, 50–69% intermediate; unflagged segments below 30% are summed up as mild
disease.""", """Les pourcentages
sont arrondis à la dizaine. Une sténose sévère ≥90 % se lit critique. Une lésion possible se lit légère à modérée
(&lt;30 %) ou modérée à sévère (≥30 %). Non signalé, 30–49 % se lit modérée et 50–69 % intermédiaire ; les segments non
signalés sous 30 % sont résumés comme atteinte légère.""")


def legend_words(lang: str | None) -> dict:
    """The words of the colours from rules fr7, (EN, FR). Yellow covers
    three bands, so its label is not the name of one."""
    possible = ("Dashed outline: stenosis flagged but shown below 70% (left main 45%)",
                "Contour en tirets : sténose signalée mais affichée sous 70 % (tronc commun 45 %)")
    return {"yellow": ("Not severe: 1–69% (left main 1–44%)", "Non sévère : 1–69 % (tronc commun 1–44 %)"),
            "red": ("Severe ≥70% (left main ≥45%), critical ≥90% or occluded", "Sévère, critique ou occluse" if lang is None else
                    "Sévère ≥70 % (tronc commun ≥45 %), critique ≥90 % ou occluse"),
            "possible": possible}


# Colour of the marks of an abnormal predicted FFR/iFR on the LAD (schema halo, tag and legend; region chip and rows of the
# segment detail): amber under these rules, like the physiology line, because red means severe or occluded (owner decision,
# 2026-12-24). Results stored with earlier rules stay red.
PHYSIOLOGY_AMBER_RULES = fr.PHYSIOLOGY_RULES
PHYSIOLOGY_AMBER_CSS = """
.phys-halo{stroke:var(--y-edge);stroke-opacity:.35}
.phys-tag rect{stroke:var(--y-edge)}
.phys-tag text{fill:var(--y-ink)}
.sw.phys{background:color-mix(in srgb,var(--y-edge) 35%,transparent);outline-color:var(--y-edge)}
.chip.region{background:var(--y-bg);color:var(--y-ink);box-shadow:inset 0 0 0 1px var(--y-edge)}
.seg.is-region{background:color-mix(in srgb,var(--y-bg) 30%,transparent);box-shadow:inset 3px 0 0 var(--y-edge)}
"""

# From fr7, after the severe display threshold: (EN, FR)
LEFT_MAIN_WORDS = (""" The left main is counted as severe from 45%, by a rule of the reading: at 45–49% P(significant) is not
above that threshold. Its P(significant) and its calibrated chance still refer to a stenosis ≥50%.""",
                   """ Le tronc commun compte comme sévère dès 45 %, par une règle de lecture : à 45–49 %, P(significative) ne
dépasse pas ce seuil. Sa P(significative) et sa probabilité calibrée se rapportent toujours à une sténose ≥50 %.""")

# From fr7 the predicted FFR/iFR is a line of its own: (EN, FR)
PHYSIOLOGY_WORDS = ("""<li>The predicted LAD FFR/iFR has its own line, amber when the model calls either one abnormal (its
probability is above its threshold; the predicted value does not decide). It does not change the LAD line, its colour or the
severity of a segment.</li>
""", """<li>La FFR/iFR prédite de l'IVA a sa propre ligne, ambre quand le modèle juge l'une des deux anormale (sa
probabilité dépasse son seuil ; la valeur prédite ne décide pas). Elle ne change ni la ligne de l'IVA, ni sa couleur, ni la
sévérité d'un segment.</li>
""")


# What the method says of the flag and of a flagged segment shown below the limit: EN, FR, EN, FR
FLAG_RULE_BEFORE_FR8 = ("The significant flag", "Le signalement significatif", "is a possible significant lesion",
                        "est une lésion significative possible")
FLAG_RULE = ("The model flag (output significant)", "Le signalement du modèle (sortie significant)",
             "keeps the word of its %", "garde le mot de son %")


def display_rules(version: str, chance_version: str, rules: str, lang: str | None = None, stored_rules: str | None = None) -> str:
    """`stored_rules`: those of the stored result, when the page is drawn with others."""
    t = calibration(version)
    drawn_en, drawn_fr = fr.rules_names(rules, stored_rules)
    words_en, words_fr = WORDS_FROM_FR7 if rules in fr.SEVERITY_RULES else WORDS_BEFORE_FR7
    left_main = fr.left_main_severe_from(rules)
    cap_en, cap_fr = LEFT_MAIN_WORDS if rules in fr.SEVERITY_RULES else ("", "")
    phys_en, phys_fr = PHYSIOLOGY_WORDS if rules in fr.PHYSIOLOGY_RULES else ("", "")
    flag_en, flag_fr, below_en, below_fr = FLAG_RULE if rules in fr.FLAG_WORDS_RULES else FLAG_RULE_BEFORE_FR8
    figures = CHANCE_FIGURES[version]
    if lang == "fr":
        knots = " ; ".join(f"{dec(lang, format(x, 'g'))}→{dec(lang, format(y, 'g'))}"
                           for x, y in zip(t["knots"]["estimate_pct"], t["knots"]["display_pct"]))
        return f"""<div><h3>Comment le % affiché et les couleurs sont établis</h3><ul class="small">
<li>L'estimation du modèle tend vers la moyenne ; elle est donc remise à l'échelle pour l'affichage
({escape(t['version'])}) : sous {dec(lang, format(t['zero_below_pct'], 'g'))} %, 0 % est affiché ; au-dessus, selon {escape(knots)}.</li>
<li>Un segment affiche ≥70 % (tronc commun ≥50 %) seulement quand P(significative) dépasse son seuil d'affichage sévère,
fixé sur la validation pour qu'au moins la moitié de ces affichages aient une sténose rapportée ≥70 %. D2, OM1, la Cx
distale et le ramus n'affichent jamais ≥70 %. Sinon, le % affiché reste à 69 % au plus (tronc commun 49 %).{cap_fr}</li>
<li>{flag_fr} a son propre seuil (VPP {dec(lang, figures['ppv'])} sur la validation). Un segment signalé mais affiché sous 70 %
(tronc commun {left_main} %) {below_fr}. Sa probabilité ≥70 % est P(significative) calibrée par segment
sur la validation {version} ({escape(chance_version)} ; erreur de calibration de {' à '.join(dec(lang, x) for x in figures['all'])} selon le segment).</li>
<li>P(occlusion) au-dessus de son seuil (vaisseaux principaux) affiche 100 % (occlus), avec l'étiquette CTO quand la CTO
est signalée.</li>
<li>Lecture finale ({escape(drawn_fr)}) : règles fixes sur le % affiché et l'état, sans modèle de langage. {words_fr}</li>
{phys_fr}<li>Affichage seulement : l'estimation du modèle, les probabilités, les seuils et les signalements sont inchangés.</li>
</ul></div>"""
    return f"""<div><h3>How the shown % and the colours are set</h3><ul class="small">
<li>The model estimate runs toward the mean, so it is rescaled for display ({escape(t['version'])}): below
{t['zero_below_pct']:g}% it shows 0%; above, through {escape(_knots(version))}.</li>
<li>A segment shows ≥70% (left main ≥50%) only when P(significant) is above its severe display threshold, set on
validation so that at least half of those displays had a reported stenosis ≥70%. D2, OM1, distal LCx and ramus never
show ≥70%. Otherwise the shown % stays at most 69% (left main 49%).{cap_en}</li>
<li>{flag_en} has its own threshold (PPV {figures['ppv']} on validation). A flagged segment shown below 70% (left main
{left_main}%) {below_en}. Its chance ≥70% is P(significant) calibrated per segment on the {version} validation
set ({escape(chance_version)}; calibration error {' to '.join(figures['all'])} by segment).</li>
<li>P(occluded) above its threshold (main vessels) shows 100% (occluded), tagged CTO when the CTO flag is set.</li>
<li>Final reading ({escape(drawn_en)}): fixed rules on the shown % and state, no language model. {words_en}</li>
{phys_en}<li>Display only: the model estimate, the probabilities, the thresholds and the flags are unchanged.</li>
</ul></div>"""


def reason_text(reason: str, lang: str | None) -> str:
    """A stored `not_assessed_reason` ("no left coronary run") in the language of the report."""
    french = {"no left coronary run": "aucune injection de la coronaire gauche",
              "no right coronary run": "aucune injection de la coronaire droite", "not assessed": "non évalué"}
    return say(lang, reason, french.get(reason, reason))


def point_text(point: str, lang: str | None) -> str:
    """A stored operating point ("balanced", "specificity_99 (thrombus: ...)")."""
    return "équilibré" if lang == "fr" and point == "balanced" else point


def phys_block(p: dict | None, version: str, lang: str | None = None, not_abnormal: tuple[str, str] = ("normal", "normale")) -> str:
    """`version`: model that made the result, whose own test AUROC is quoted. `not_abnormal`: (EN, FR) words of a call
    that is not abnormal; from fr7 those of the physiology line."""
    if not p:
        return ""
    title = say(lang, "LAD FFR / iFR", "FFR / iFR de l'IVA")
    if p.get("assessed") is False:
        return (f'<div><h3>{title}</h3><p class="small muted">{say(lang, "Not assessed:", "Non évaluée :")} '
                f'{escape(reason_text(p.get("not_assessed_reason", ""), lang))}.</p></div>')
    auroc = MODEL_REPORT_FACTS[version]["pressure_auroc"]
    call = lambda k: say(lang, "abnormal", "anormale") if p[f"{k}_abnormal"] else say(lang, *not_abnormal)
    rows = "".join(
        f"<dt>{name} ({say(lang, 'estimate', 'estimation')} {dec(lang, format(p[k], '.2f'))})</dt><dd>{call(k)} · "
        f"P(≤ {dec(lang, cut)}) {dec(lang, shown(p[f'{k}_abnormal_prob'], p[f'{k}_abnormal_threshold'], 2))} / "
        f"{dec(lang, format(p[f'{k}_abnormal_threshold'], '.4f'))}</dd>"
        for k, name, cut in (("ffr", "FFR", "0.80"), ("ifr", "iFR", "0.89")))
    return (f'<div><h3>{title}</h3><dl>{rows}</dl><p class="muted small">{say(lang, "Operating point", "Point de fonctionnement")} '
            f'{escape(point_text(p["operating_point"], lang))}. '
            + (say(lang, "Refers to the proximal and mid LAD, where pressure was measured in training; it does not locate the "
                         "culprit lesion. ",
                   "Se rapporte à l'IVA proximale et moyenne, où la pression a été mesurée dans les données d'entraînement ; "
                   "ne localise pas la lésion coupable. ") if "region" in p else "")
            + say(lang, f"Test AUROC about {auroc}. Does not replace invasive FFR/iFR.",
                  f"AUROC test environ {dec(lang, auroc)}. Ne remplace pas la FFR/iFR invasive.") + "</p></div>")


def flags_block(preds: dict, segs: dict, lang: str | None = None) -> str:
    cuts = preds.get("lesion_thresholds") or {}
    row = lambda name, cut: f"<dt>{name}</dt><dd>P &gt; {dec(lang, cut)}</dd>"
    rows = "".join(row(say(lang, f"{lesion_name(k).capitalize()} flag", f"Signalement : {lesion_name(k, 'fr')}"), f"{cuts[k]:.4f}")
                   for k in LESION_NAMES if k in cuts)
    if "occluded_threshold" in preds:
        rows += row(say(lang, "100% (occluded)", "100 % (occlus)"), f"{preds['occluded_threshold']['threshold']:.2f}")
    if "stent_annotation" in preds:
        rows += row(say(lang, "Possible stent", "Stent possible"), f"{preds['stent_annotation']['threshold']:.4f}")
    study = study_lesion_text(preds.get("study_lesions"), lang)
    own = preds.get("model_dominance")
    dom = preds.get("coronary_dominance")
    extra = []
    if cuts:
        point = escape(point_text(cuts.get("operating_point", ""), lang))
        extra.append(say(lang, f"Lesion flags: operating point {point}, few false alarms, many findings missed.",
                         f"Signalements de lésion : point de fonctionnement {point}, peu de fausses alertes, beaucoup de "
                         "lésions manquées."))
    if study:
        extra.append(say(lang, f"Study-level probability, any segment: {escape(study)}.",
                         f"Probabilité pour l'examen, tous segments : {escape(study)}."))
    if dom:
        tie = dom["method"] != "majority"
        mean = f"{dom['mean_left_probability']:.2f}" if tie else ""
        extra.append(say(lang, f"Dominance: angiogram classifier, {dom['left_votes']} left / {dom['right_votes']} right of "
                               f"{dom['video_count']} runs" + (f", tie broken by mean P(left) {mean}" if tie else "") + ".",
                         f"Dominance : classificateur d'angiographie, {dom['left_votes']} gauche / {dom['right_votes']} droite "
                         f"sur {dom['video_count']} injections"
                         + (f", égalité départagée par P(gauche) moyenne {dec(lang, mean)}" if tie else "") + "."))
    if own:
        extra.append(model_dominance_note(dom, own, lang).strip())
    return (f'<div><h3>{say(lang, "Thresholds", "Seuils")}</h3><dl>{rows}</dl>'
            + "".join(f'<p class="muted small">{x}</p>' for x in extra) + "</div>")


def explain_compact(items: list[dict], segs: dict, round_pct: bool = False, lang: str | None = None) -> str:
    if not items:
        return ""
    cards = []
    for it in items:
        g = it["segment"]
        v = segs.get(g)
        value = (fr.rounded_text(v, g, lang) if round_pct else percent(lang, "100" if is_occluded(v) else str(displayed_pct(v)))) if v else ""
        name = escape(seg_name(g, lang))
        head = f"<h3>{name}" + (f" <span>{value}</span>" if v else "") + "</h3>"
        share = it.get("opposite_side_attention")
        on_other = percent(lang, f"{share * 100:.0f}") if share is not None else ""
        warn = (' <span class="side-share warn">⚠ ' + say(lang, f"{on_other} of the attention is on runs of the other coronary side.",
                                                          f"{on_other} de l'attention porte sur des injections de l'autre côté coronaire.")
                + "</span>" if share is not None and share >= OPPOSITE_SIDE_WARN else "")
        if not it.get("has_crop"):
            why = (say(lang, f"No crop on a {SIDE_LABEL[it['no_side_view']][0]} run.",
                       f"Aucun recadrage sur une injection de la {SIDE_LABEL[it['no_side_view']][1]}.")
                   if it.get("no_side_view") in SIDE_LABEL else
                   say(lang, "No crop: the segment mask was too small in every run.",
                       "Aucun recadrage : le masque du segment était trop petit dans toutes les injections."))
            cards.append(f'<figure class="xcard none">{head}<p class="muted small">{why}{warn}</p></figure>')
            continue
        img = it.get("images")
        alt = say(lang, f"Crop of {name} with the attention overlaid", f"Recadrage ({name}) avec l'attention superposée")
        frame_alt = say(lang, "Full frame with the crop box", "Image complète avec le cadre du recadrage")
        pictures = (f'<div class="ximgs"><img src="data:image/jpeg;base64,{img["crop"]}" alt="{alt}" width="320" height="320">'
                    f'<img src="data:image/jpeg;base64,{img["frame"]}" alt="{frame_alt}"></div>'
                    if img else f'<p class="muted small">{say(lang, "Images not stored with this result.", "Images non conservées avec ce résultat.")}</p>')
        weight = percent(lang, format(it["bag_attention"] * 100, ".0f"))
        cards.append(f'<figure class="xcard">{head}{pictures}<figcaption class="muted small">{escape(run_name(it, lang))}, '
                     f'{say(lang, "frame", "image")} {it["frame"] + 1}/16. {say(lang, "Crop weight", "Poids du recadrage :")} {weight}.{warn}'
                     '</figcaption></figure>')
    intro = say(lang, "Crop with the most weight for each flagged segment; bright = more attention. Attention shows where the "
                      "segment was read, not the lesion.",
                "Recadrage ayant le plus de poids pour chaque segment signalé ; clair = plus d'attention. L'attention montre où "
                "le segment a été lu, pas la lésion.")
    return (f'<section class="card explain"><h2>{both(lang, "Where the model looked", "Où le modèle a regardé")}</h2>'
            f'<p class="muted small">{intro}</p><div class="xgrid">{"".join(cards)}</div></section>')


def render_compact(preds: dict, header: str, recommendation: str, lang: str | None = None) -> str:
    from display_calibration import result_model_version
    version = result_model_version(preds)
    off = {g: reason_text(v.get("not_assessed_reason", "not assessed"), lang) for g, v in preds["segments"].items()
           if v.get("assessed") is False and g != "lvp"}
    hidden = {"lvp"} | set(preds.get("unsupported_segments") or ()) | set(off)
    segs = {g: v for g, v in preds["segments"].items() if g not in hidden}
    states = states_of(preds, segs, version)
    bands = {g: fr.band(v, g) for g, v in segs.items()}
    dom = preds.get("coronary_dominance")
    left = bool(dom and dom["call"] == "left")
    side = (preds.get("side_check") or {}).get("not_assessed_side")
    phys = preds.get("lad_physiology")
    region = (tuple(phys["region"]) if phys and "region" in phys and phys.get("assessed") is not False
              and (phys["ffr_abnormal"] or phys["ifr_abnormal"]) else ())
    cuts = preds.get("lesion_thresholds", {})
    stored_rules = (preds.get("final_reading") or {}).get("rules", fr.RULES)
    rules = fr.drawn_rules(stored_rules)
    if rules != stored_rules:  # the stored reading has the flag words; report_input.py has checked it against its own rules
        preds = {**preds, "final_reading": fr.final_reading(preds, rules)}
    own_line = rules in fr.PHYSIOLOGY_RULES
    flag_words = rules in fr.FLAG_WORDS_RULES
    if own_line:
        statement = preds["final_reading"].get("physiology")
        phys_call = (statement["text"]["en"], statement["text"]["fr"]) if statement and statement["call"] == "abnormal" else None
    else:
        phys_call = fr.physiology_phrase(phys, rules) if rules != "fr1" else None
    round_pct = rules not in ("fr1", "fr2")  # 2.2.6: labels and table to the nearest 10
    physiology = None
    if phys_call and phys.get("region"):
        valued = rules not in ("fr1", "fr2")
        value = lambda k: (f" {dec(lang, format(phys[k], '.2f'))}" if valued and isinstance(phys.get(k), (int, float)) else "")
        hit = " · ".join(n + value(k) for k, n in (("ffr", "FFR"), ("ifr", "iFR")) if phys[f"{k}_abnormal"])
        titles = [f"{phrase[0].upper()}{phrase[1:]}" if i == 0 or lang else phrase for i, phrase in enumerate(phys_call)]
        physiology = {"region": list(phys["region"]),
                      "en": f"{hit}{chr(10) if valued else ' '}{say(lang, 'abnormal (predicted)', 'anormale (prédite)')}",
                      "title": f"{both(lang, *titles)}. "
                               + say(lang, "Predicted, does not replace invasive measurement.",
                                     "Prédite, ne remplace pas la mesure invasive.")}
    legend = (band_legend(lang, **(legend_words(lang) if rules in fr.SEVERITY_RULES else {}))
              + (f'<span><i class="sw notimaged"></i>{both(lang, *NOT_IMAGED_TEXT)}</span>' if off and side in SIDE_LABEL else "")
              + f'<span>{legend_cartoon("cto")}'
              + both(lang, "Occlusion: no flow beyond (grey)", "Occlusion" if lang is None else "Occlusion : sans flux en aval (gris)")
              + f'</span><span>{legend_cartoon("calcif")}Calcification</span><span>{legend_cartoon("thrombus")}Thrombus</span>'
              + (f'<span><i class="sw phys"></i>{both(lang, "Predicted FFR/iFR abnormal", "FFR/iFR prédite anormale")}</span>'
                 if physiology else ""))
    notes = []
    if phys and phys.get("assessed") is not False and not own_line:  # from fr7 the final reading says it
        calls = lambda word: " / ".join(word if phys[f"{k}_abnormal"] else word.replace("abnormal", "normal").replace("anormale", "normale")
                                        for k in ("ffr", "ifr"))
        notes.append(both(lang, f"LAD FFR / iFR (predicted): {calls('abnormal')}", f"FFR / iFR IVA prédites : {calls('anormale')}"))
    stent = ", ".join(seg_name(g, lang) for g, v in segs.items() if v.get("possible_stent"))
    if stent:
        notes.append(say(lang, f"Possible stent: {stent}. The grade may be unreliable after PCI.",
                         f"Stent possible : {stent}. Le degré peut être peu fiable après ICP."))
    drawn = (say(lang, "Left dominant" if left else "Right dominant", "Dominance gauche" if left else "Dominance droite")
             + ("" if dom else say(lang, " (not provided)", " (non fournie)")))
    schema = schema_svg(segs, cuts, left_dominant=left, not_imaged={g: side for g in off} if side else None, states=states,
                        band_of=bands, physiology=physiology, lang=lang, flag_words=flag_words,
                        pct_label=(lambda v, g: fr.rounded_text(v, g, lang)) if round_pct else None)
    n = preds["n_videos"]
    runs = say(lang, f"run{'' if n == 1 else 's'} read", "injection lue" if n == 1 else "injections lues")
    method = f"""<div class="mgrid">{phys_block(phys, version, lang, ("not abnormal", "non anormale")) if own_line else phys_block(phys, version, lang)}{flag_worded(flags_block(preds, segs, lang), rules)}</div>
{flag_worded(display_rules(version, preds.get("severe_chance_calibration") or "", rules, lang, stored_rules), rules)}
<div>{flag_worded(say(lang, PER_SEGMENT, PER_SEGMENT_FR), rules)}
<div class="details">{detail_rows(segs, cuts, region, off, states, lang, flag_words)}</div></div>
<div><h3>{say(lang, "How the reading is made", "Comment la lecture est faite")}</h3>{say(lang, METHOD_STEPS, METHOD_STEPS_FR)}</div>
<div class="mgrid">{flag_worded(say(lang, *("".join(t) for t in MODEL_TEXTS[version])), rules)}</div>
<p class="muted small">{say(lang, f"Sources: DeepCORO-JEPA container README, model card and the {version} release dossier.",
                            f"Sources : README du conteneur DeepCORO-JEPA, fiche du modèle et dossier de diffusion de la {version}.")}</p>"""
    return report_page("DeepCORO-JEPA", header, preds["final_reading"], schema, drawn, legend,
                       compact_table(preds, segs, off, region, round_pct, lang, flag_words), notes, recommendation, method, lang,
                       counted=f"<span><b>{n}</b> {runs}</span>",
                       explain=explain_compact(preds.get("explainability") or [], segs, round_pct, lang),
                       css=PHYSIOLOGY_AMBER_CSS if region and rules in PHYSIOLOGY_AMBER_RULES else "")
