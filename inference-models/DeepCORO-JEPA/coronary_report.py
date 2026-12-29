"""Drawing shared by the coronary reports: the segments of the coronary tree, the schema (Schéma coronaire), the final
reading box, the segment table, the per-segment bars and their CSS. Pure Python (no torch).

This file and final_reading.py are the same, byte for byte, in every container that draws a coronary report
(DeepCORO-JEPA and DeepCoro_CLIP/generic; a model image is built from its own directory only). Edit the DeepCORO-JEPA
copy, then copy it: scripts/tests/test_coronary_report_copies.py fails when the copies differ. Nothing here belongs to
one model: thresholds, display rules, performance figures and limits stay in the model's own report module.

A segment is a dict with `display_pct` (0 to 100, or None when the model gives no usable % for it), `display_category`,
`stenosis_pct`, `prob_significant`, `prob_threshold`, `significant`, the lesion flags (`calcif`, `thrombus`, `cto`, each
with `_prob`, and `_threshold` when the threshold is the segment's own) and `display_state` (severe / possible /
not_flagged).

`lang`: "en" or "fr" for a report in one language; None for the reports that print English and French together.
"""
from __future__ import annotations

import math
from html import escape

import final_reading as fr

LANGUAGES = ("en", "fr")


def say(lang: str | None, en: str, french: str) -> str:
    """Text that is English when no language is asked for."""
    return french if lang == "fr" else en


def both(lang: str | None, en: str, french: str) -> str:
    """Text that is printed in both languages when no language is asked for."""
    return f"{en} · {french}" if lang is None else say(lang, en, french)


def dec(lang: str | None, number: str) -> str:
    """A formatted number with the decimal comma in French."""
    return number.replace(".", ",") if lang == "fr" else number


def percent(lang: str | None, number: str) -> str:
    return f"{dec(lang, number)}\u00a0%" if lang == "fr" else f"{number}%"


SEGMENT_NAMES = {
    "prox_rca": "Proximal RCA", "mid_rca": "Mid RCA", "dist_rca": "Distal RCA", "pda": "PDA",
    "posterolateral": "Posterolateral", "left_main": "Left main", "prox_lad": "Proximal LAD", "mid_lad": "Mid LAD",
    "dist_lad": "Distal LAD", "D1": "First diagonal", "D2": "Second diagonal", "prox_lcx": "Proximal LCx",
    "mid_lcx": "Mid LCx", "dist_lcx": "Distal LCx", "om1": "First obtuse marginal", "om2": "Second obtuse marginal",
    "bx": "Ramus (bisector)", "lvp": "Posterior left ventricular",
}
SEGMENT_NAMES_FR = {
    "prox_rca": "CD proximale", "mid_rca": "CD moyenne", "dist_rca": "CD distale", "pda": "IVP",
    "posterolateral": "RVG (postérolatérale)", "left_main": "Tronc commun", "prox_lad": "IVA proximale",
    "mid_lad": "IVA moyenne", "dist_lad": "IVA distale", "D1": "Première diagonale", "D2": "Deuxième diagonale",
    "prox_lcx": "Cx proximale", "mid_lcx": "Cx moyenne", "dist_lcx": "Cx distale", "om1": "Première marginale",
    "om2": "Deuxième marginale", "bx": "Ramus (bissectrice)", "lvp": "Ventriculaire gauche postérieure",
}
SHORT = {
    "prox_rca": "Prox RCA", "mid_rca": "Mid RCA", "dist_rca": "Dist RCA", "pda": "PDA", "posterolateral": "PL",
    "left_main": "Left main", "prox_lad": "Prox LAD", "mid_lad": "Mid LAD", "dist_lad": "Dist LAD", "D1": "D1",
    "D2": "D2", "prox_lcx": "Prox LCx", "mid_lcx": "Mid LCx", "dist_lcx": "Dist LCx", "om1": "OM1", "om2": "OM2",
    "bx": "Ramus", "lvp": "PLV",
}
SHORT_FR = {
    "prox_rca": "CD prox", "mid_rca": "CD moy", "dist_rca": "CD dist", "pda": "IVP", "posterolateral": "RVG",
    "left_main": "Tronc commun", "prox_lad": "IVA prox", "mid_lad": "IVA moy", "dist_lad": "IVA dist", "D1": "D1",
    "D2": "D2", "prox_lcx": "Cx prox", "mid_lcx": "Cx moy", "dist_lcx": "Cx dist", "om1": "OM1", "om2": "OM2",
    "bx": "Ramus", "lvp": "VGP",
}
HIDDEN_SEGMENTS = {"lvp"}  # posterior LV branch: in the JSON, never shown (v15: no training target, values not meaningful)
LESION_NAMES = {"calcif": "calcification", "thrombus": "thrombus", "cto": "chronic total occlusion"}
LESION_NAMES_FR = {"calcif": "calcification", "thrombus": "thrombus", "cto": "occlusion chronique"}
LESION_TAG = {"calcif": "Calcified", "thrombus": "Thrombus", "cto": "CTO"}
LESION_TAG_FR = {"calcif": "Calcifié", "thrombus": "Thrombus", "cto": "CTO"}
VESSELS = [("Right coronary", "Coronaire droite", ["prox_rca", "mid_rca", "dist_rca", "pda", "posterolateral"]),
           ("Left main and LAD", "Tronc commun et IVA",
            ["left_main", "prox_lad", "mid_lad", "dist_lad", "D1", "D2", "bx"]),
           ("Circumflex", "Circonflexe", ["prox_lcx", "mid_lcx", "dist_lcx", "om1", "om2"])]
CATEGORY_LABELS = {"normal": "Normal", "mild": "Mild (<30%)", "moderate": "30-49%", "intermediate": "50-69%",
                   "severe": "≥70%", "occluded": "Occluded"}
CATEGORY_LABELS_FR = {"normal": "Normal", "mild": "Légère (<30 %)", "moderate": "30-49 %", "intermediate": "50-69 %",
                      "severe": "≥70 %", "occluded": "Occlus"}
# colour of the % in the segment detail, by `display_severity` (final reading rules fr7)
SEVERITY_COLOUR = {"normal": "sev-none", "mild": "sev-none", "mild_to_moderate": "sev-low", "moderate": "sev-mid",
                   "severe": "sev-high", "critical": "sev-high", "occluded": "sev-high"}

# Schema geometry (viewBox 0 0 1040 720): cubic Bezier per segment, vessel width, label box top-left.
GEOMETRY = {
    "prox_rca": (((300, 92), (220, 94), (160, 162), (130, 252)), 17, (22, 120)),
    "mid_rca": (((130, 252), (110, 322), (105, 392), (115, 452)), 15, (138, 418)),
    "dist_rca": (((115, 452), (125, 512), (160, 542), (232, 547)), 13, (14, 560)),
    "pda": (((232, 547), (332, 612), (472, 642), (622, 647)), 9, (330, 668)),
    "posterolateral": (((232, 547), (292, 562), (342, 567), (392, 567)), 9, (196, 600)),
    "lvp": (((392, 567), (432, 567), (472, 562), (512, 552)), 7, (530, 560)),
    "left_main": (((420, 92), (450, 94), (475, 97), (500, 102)), 17, (360, 30)),
    "prox_lad": (((500, 102), (580, 112), (640, 132), (700, 172)), 15, (560, 40)),
    "mid_lad": (((700, 172), (770, 222), (820, 292), (850, 382)), 12, (880, 392)),
    "dist_lad": (((850, 382), (880, 472), (880, 562), (850, 642)), 9, (900, 540)),
    "D1": (((652, 138), (720, 160), (790, 190), (850, 237)), 9, (748, 92)),
    "D2": (((790, 262), (840, 282), (890, 312), (925, 355)), 8, (900, 222)),
    "bx": (((506, 108), (570, 162), (630, 222), (680, 282)), 9, (700, 290)),
    "prox_lcx": (((500, 102), (495, 172), (490, 222), (478, 272)), 14, (360, 170)),
    "mid_lcx": (((478, 272), (468, 342), (455, 402), (440, 442)), 12, (336, 340)),
    "dist_lcx": (((440, 442), (425, 477), (405, 502), (380, 517)), 9, (262, 470)),
    "om1": (((486, 200), (540, 240), (580, 290), (600, 352)), 8, (612, 345)),
    "om2": (((466, 352), (505, 387), (530, 422), (545, 472)), 7, (568, 470)),
}
# Left dominance: a small RCA that stops short of the crux; the PDA, posterolateral and posterior LV branches
# come off a long distal circumflex.
GEOMETRY_LEFT = {**GEOMETRY,
    "prox_rca": (((300, 92), (220, 94), (160, 162), (130, 252)), 11, (22, 120)),
    "mid_rca": (((130, 252), (110, 322), (105, 392), (115, 452)), 9, (138, 418)),
    "dist_rca": (((115, 452), (118, 485), (128, 505), (150, 520)), 6, (14, 540)),
    "dist_lcx": (((440, 442), (420, 500), (380, 535), (320, 552)), 11, (292, 474)),
    "pda": (((320, 552), (400, 605), (500, 635), (630, 645)), 9, (452, 668)),
    "posterolateral": (((372, 538), (360, 572), (342, 598), (318, 620)), 7, (210, 640)),
    "lvp": (((320, 552), (285, 560), (255, 570), (225, 584)), 6, (126, 592)),
}
# Unlabelled side branches (acute marginal, posterolateral twigs) so the tree reads like the hand-drawn schema.
# Each with the segment it arises from.
DECOR = [(((128, 300), (180, 330), (230, 370), (262, 402)), 6, "mid_rca"),
         (((300, 566), (330, 585), (350, 600), (372, 612)), 4, "posterolateral"),
         (((440, 566), (468, 585), (488, 600), (505, 612)), 4, "lvp")]
DECOR_LEFT = [(((128, 300), (180, 330), (230, 370), (262, 402)), 4, "mid_rca"),
              (((410, 590), (430, 612), (440, 628), (446, 640)), 4, "pda")]
# Topology of the drawn tree: the segment each segment arises from (the point is read from the geometry).
PARENT = {"mid_rca": "prox_rca", "dist_rca": "mid_rca", "pda": "dist_rca", "posterolateral": "dist_rca",
          "lvp": "posterolateral", "prox_lad": "left_main", "prox_lcx": "left_main", "bx": "left_main",
          "mid_lad": "prox_lad", "dist_lad": "mid_lad", "D1": "prox_lad", "D2": "mid_lad",
          "mid_lcx": "prox_lcx", "dist_lcx": "mid_lcx", "om1": "prox_lcx", "om2": "mid_lcx"}
PARENT_LEFT = {**PARENT, "pda": "dist_lcx", "posterolateral": "dist_lcx", "lvp": "dist_lcx"}
# Not imaged (side check): no run of the segment's coronary side among the runs read. EN · FR on purpose (the
# viewer is used in both languages and the report has one language).
SIDE_LABEL = {"left": ("left coronary", "coronaire gauche"), "right": ("right coronary", "coronaire droite")}
NOT_IMAGED_TEXT = ("Not imaged", "Non imagé")
NOT_IMAGED = both(None, *NOT_IMAGED_TEXT)
NOT_IMAGED_TAG_AT = {"left": (640, 330), "right": (190, 330)}  # schema text of a side that is not imaged
CTO_AT = 0.5  # the block mark sits at the middle of the occluded segment (the lesion is not localised inside it)
VIEW_W, VIEW_H = 1040, 720


PROBABILITY_DECIMALS = 6  # probabilities in the response; the yes/no calls are taken on these returned values


def seg_name(g: str, lang: str | None = None) -> str:
    return (SEGMENT_NAMES_FR if lang == "fr" else SEGMENT_NAMES).get(g, g)


def lesion_name(k: str, lang: str | None = None) -> str:
    return (LESION_NAMES_FR if lang == "fr" else LESION_NAMES)[k]


def lesion_cut(v: dict, cuts: dict, k: str) -> float | None:
    """Threshold of a lesion flag: the segment's own when it has one, else the model's threshold for the finding."""
    return v.get(f"{k}_threshold", cuts.get(k))


def lesion_value(v: dict, cuts: dict, k: str, lang: str | None = None) -> str:
    """Probability of a lesion finding; with its threshold when that is the segment's own (the threshold of a model that
    has one per finding is printed once, with the method)."""
    own = v.get(f"{k}_threshold")
    p = shown(v[f"{k}_prob"], lesion_cut(v, cuts, k), 2 if own is None else 4)
    return dec(lang, p if own is None else f"{p} / {own:.4f}")


def severe_from(g: str | None) -> int:
    """The % that P(significant) and its calibrated chance refer to: 70, left main 50. Also the % from which a segment is
    severe, except the left main of a result with a `display_severity` (see `state_from`)."""
    return 50 if g == "left_main" else 70


def state_from(v: dict, g: str) -> int:
    """The % from which this segment is severe rather than possible: `severe_from`, or 45 for the left main from rules fr7."""
    return fr.LEFT_MAIN_SEVERE_FROM if g == "left_main" and "display_severity" in v else severe_from(g)


def category(pct: float, occluded: bool = False) -> str:
    """Angiographic category of a displayed %: normal, mild (< 30), moderate (30-49), intermediate (50-69),
    severe (>= 70) or occluded (shown 100% occluded)."""
    if occluded:
        return "occluded"
    return ("normal" if pct <= 0 else "mild" if pct < 30 else "moderate" if pct < 50
            else "intermediate" if pct < 70 else "severe")


def shown(p: float, cut: float, decimals: int) -> str:
    """A returned probability as text for the diagnosis and the report: `decimals` decimals, or more when fewer
    would print it on the other side of its threshold (printed with 4 decimals) than the call that was made."""
    for d in range(decimals, PROBABILITY_DECIMALS):
        if (float(f"{p:.{d}f}") > round(cut, 4)) == (p > cut):
            return f"{p:.{d}f}"
    return f"{p:.{PROBABILITY_DECIMALS}f}"


def bez(c, t):
    (x0, y0), (x1, y1), (x2, y2), (x3, y3) = c
    m = 1 - t
    return (m**3 * x0 + 3 * m * m * t * x1 + 3 * m * t * t * x2 + t**3 * x3,
            m**3 * y0 + 3 * m * m * t * y1 + 3 * m * t * t * y2 + t**3 * y3)


def bez_len(c, n=60):
    pts = [bez(c, i / n) for i in range(n + 1)]
    return sum(((x1 - x0) ** 2 + (y1 - y0) ** 2) ** 0.5 for (x0, y0), (x1, y1) in zip(pts, pts[1:]))


def path_d(c):
    (x0, y0), (x1, y1), (x2, y2), (x3, y3) = c
    return f"M{x0},{y0} C{x1},{y1} {x2},{y2} {x3},{y3}"


def split(c, t=0.5):
    """de Casteljau: the two halves of a cubic at t."""
    p0, p1, p2, p3 = c
    lerp = lambda a, b: (a[0] + (b[0] - a[0]) * t, a[1] + (b[1] - a[1]) * t)
    a, b, cc = lerp(p0, p1), lerp(p1, p2), lerp(p2, p3)
    d, e = lerp(a, b), lerp(b, cc)
    m = lerp(d, e)
    return (p0, a, d, m), (m, e, cc, p3)


def tangent(c, t):
    (x0, y0), (x1, y1) = bez(c, max(t - .01, 0)), bez(c, min(t + .01, 1))
    n = ((x1 - x0) ** 2 + (y1 - y0) ** 2) ** 0.5 or 1
    return (x1 - x0) / n, (y1 - y0) / n


def displayed_pct(v: dict) -> int | None:
    """The % shown for a segment (0 = normal, 100 = occluded), None when the model gives no usable % for it. The model
    estimate `stenosis_pct` stays in the JSON and in the hover text."""
    return None if v["display_pct"] is None else int(v["display_pct"])


def display_category(v: dict) -> str:
    return v.get("display_category") or category(displayed_pct(v) or 0, bool(v.get("cto")))


def is_occluded(v: dict) -> bool:
    """Shown 100% occluded: the stored or computed display category (v19: occluded flag; v13/v15: CTO flag)."""
    return v.get("display_category") == "occluded" if "display_category" in v else bool(v.get("cto"))


def names_occlusion(v: dict) -> bool:
    """Occluded by the occlusion output (`occluded`), or because the estimate itself is 100% (`occluded_by_estimate`, of a model
    without that output: DeepCORO-CLIP generic); the texts then do not give a CTO flag as the reason."""
    return bool(v.get("occluded") or v.get("occluded_by_estimate"))


def is_flagged(v: dict) -> bool:
    return v["significant"] or is_occluded(v)


POSSIBLE_EN, POSSIBLE_FR = "Possible significant lesion", "Lésion significative possible"
POSSIBLE = f"{POSSIBLE_EN} · {POSSIBLE_FR}"


def chance_text(v: dict, a: int) -> tuple[str, str]:
    """("chance ≥70%: 12%", "probabilité ≥70 % : 12 %") for a segment with `p_severe_calibrated`; a = 70 (left main 50)."""
    c = v.get("p_severe_calibrated")
    if c is None:
        return "", ""
    n = round(c * 100)
    en, fr = ("<1%", "<1 %") if n == 0 and c > 0 else (f"{n}%", f"{n} %")
    return f"chance ≥{a}%: {en}", f"probabilité ≥{a} % : {fr}"


def category_label(v: dict, g: str, lang: str | None = None, flag_words: bool = False) -> str:
    """The hover word of the shown %: the word of the final reading when the result has a `display_severity`, else its
    `display_category`. `flag_words`: see `segment_tip`."""
    if "display_severity" in v:
        return fr.category(v, g, flag_words)[lang == "fr"]
    return (CATEGORY_LABELS_FR if lang == "fr" else CATEGORY_LABELS)[display_category(v)]


def possible_label(v: dict, g: str, lang: str | None = None) -> str:
    """The words of a possible lesion as a label: "Mild to moderate"; "Stenosis flagged" when it has no %."""
    text = fr.possible_words(v, g)[lang == "fr"]
    return text[0].upper() + text[1:]


def severity(pct: float, word: str | None = None) -> str:
    """Text colour of a %. `word`: the `display_severity`, so that a severe left main has the colour of severe."""
    if word:
        return SEVERITY_COLOUR[word]
    return "sev-high" if pct >= 70 else "sev-mid" if pct >= 50 else "sev-low" if pct >= 30 else "sev-none"


def printed_estimate(estimate: float) -> float:
    """The model estimate as every text prints it, with one decimal. What follows from it (word, colour, state, 5% limit) is taken
    from this number, so that no text contradicts another."""
    return round(estimate, 1)


def estimate_text(v: dict, lang: str | None = None, whole: bool = False) -> str:
    """The model estimate of a segment, "84.7%" or "84,7 %". `whole`: "85%", kept for the pages of results before rules fr8."""
    return percent(lang, format(v["stenosis_pct"], ".0f") if whole else format(printed_estimate(v["stenosis_pct"]), ".1f"))


def pct_text(v: dict, lang: str | None = None) -> str:
    """Displayed value as text: "normal" for 0, otherwise the %."""
    pct = displayed_pct(v)
    if pct is None:
        estimate = estimate_text(v, lang)
        return say(lang, f"no % shown (model estimate {estimate})", f"aucun % affiché (estimation du modèle {estimate})")
    return "normal" if fr.reads_normal(v) else percent(lang, str(pct))


def occlusion_tag(v: dict, lang: str | None = None) -> str:
    """What the model says of an occlusion: "CTO" or "acute/other"."""
    tag = v.get("occlusion_tag") or "acute/other"
    return "aiguë/autre" if lang == "fr" and tag == "acute/other" else tag


def lesion_tags(v: dict, lang: str | None = None) -> list[str]:
    tag = LESION_TAG_FR if lang == "fr" else LESION_TAG
    return [tag[k] for k in LESION_NAMES if v.get(k)] + (
        [say(lang, "Possible stent", "Stent possible")] if v.get("possible_stent") else [])


def attach_t(c, point, n=200) -> float:
    """Position (0 to 1) along cubic `c` of its point nearest to `point`: where a branch starting there arises."""
    px, py = point
    return min(range(n + 1), key=lambda i: (bez(c, i / n)[0] - px) ** 2 + (bez(c, i / n)[1] - py) ** 2) / n


def occluded_upstream(segs: dict, left_dominant: bool = False):
    """(source, block): `source(g)` is the CTO-flagged segment upstream of segment `g` (None when flow reaches it),
    `block(parent, point)` the same for a vessel arising from `parent` at `point`. Walks the drawn tree: every
    segment distal to an occlusion, and each branch arising at or beyond the block mark of the occluded segment
    (the mark sits at CTO_AT of its length), is without antegrade flow; branches arising before the mark keep it."""
    geometry, parent = (GEOMETRY_LEFT, PARENT_LEFT) if left_dominant else (GEOMETRY, PARENT)
    cto = {g for g in geometry if g not in HIDDEN_SEGMENTS and segs.get(g) is not None and is_occluded(segs[g])}
    known = {}

    def block(p, point):
        if p is None:
            return None
        up = source(p)
        if up is None and p in cto and attach_t(geometry[p][0], point) >= CTO_AT:
            up = p
        return up

    def source(g):
        if g not in known:
            known[g] = block(parent.get(g), geometry[g][0][0])
        return known[g]

    return source, block


def clot(x: float, y: float, angle: float, r: float, title: str = "", cls: str = "thrombus") -> str:
    """Thrombus cartoon: a lobulated clot lying along the vessel at (x, y), `r` its half height. The lobes are drawn
    twice, outlined then filled, so the outline runs around the whole clot and it reads on a red or a grey vessel."""
    lobes = [(-1.55, 0.12, 0.72), (-0.62, -0.26, 0.96), (0.36, 0.2, 1.0), (1.22, -0.16, 0.8), (1.86, 0.18, 0.52)]
    circles = lambda cls: "".join(f'<circle class="{cls}" cx="{cx * r:.1f}" cy="{cy * r:.1f}" r="{k * r:.1f}"/>'
                                  for cx, cy, k in lobes)
    return (f'<g class="{cls}" transform="translate({x:.1f} {y:.1f}) rotate({angle:.0f})">'
            + (f"<title>{escape(title)}</title>" if title else "") + circles("thr-edge") + circles("thr-lobe")
            + f'<circle class="thr-shine" cx="{-0.7 * r:.1f}" cy="{-0.55 * r:.1f}" r="{0.22 * r:.1f}"/>'
              f'<circle class="thr-shine" cx="{0.5 * r:.1f}" cy="{-0.2 * r:.1f}" r="{0.17 * r:.1f}"/></g>')


def calcium_plates(c, w: float) -> str:
    """Calcification cartoon on the vessel wall: pale plates of uneven length lying on both edges of the segment."""
    out = []
    for t, side, length in ((0.08, -1, 7), (0.21, 1, 15), (0.4, 1, 9), (0.53, -1, 17), (0.77, 1, 8), (0.9, -1, 13)):
        x, y = bez(c, t)
        tx, ty = tangent(c, t)
        x, y = x - ty * side * (w / 2 + 1.5), y + tx * side * (w / 2 + 1.5)
        out.append(f'<rect class="calc-plate" x="{-length / 2}" y="-2.7" width="{length}" height="5.4" rx="2.4" '
                   f'transform="translate({x:.1f} {y:.1f}) rotate({math.degrees(math.atan2(ty, tx)):.0f})"/>')
    return "".join(out)


def legend_cartoon(kind: str) -> str:
    """The schema's cartoon of a finding at legend size (same classes, so it follows the palette)."""
    # "key" first in each class list: the schema's own marks keep their exact class attribute
    vessel = lambda x0, x1, cls="vessel", cap="round": (f'<path class="key {cls}" d="M{x0},9 L{x1},9" stroke-width="7" '
                                                        f'style="stroke-linecap:{cap}"/>')
    if kind == "cto":
        body = (vessel(4, 17) + vessel(21, 38, "vessel noflow")
                + '<line class="key cto-mark" x1="19" y1="2" x2="19" y2="16" stroke-width="3.2"/>')
    elif kind == "calcif":
        body = ('<path class="calc-edge" d="M1,9 L41,9" stroke-width="17"/><path class="calc-band" d="M2,9 L40,9" stroke-width="15"/>'
                + vessel(0, 42, cap="butt")
                + '<rect class="calc-plate" x="5" y="2.6" width="11" height="3.8" rx="1.7"/>'
                  '<rect class="calc-plate" x="29" y="2.6" width="6" height="3.8" rx="1.7"/>'
                  '<rect class="calc-plate" x="16" y="11.6" width="12" height="3.8" rx="1.7"/>')
    else:
        body = vessel(4, 38) + clot(20.5, 9, 0, 5.2, cls="key thrombus")
    return f'<svg class="sw-cartoon" viewBox="0 0 42 18" width="42" height="18" aria-hidden="true">{body}</svg>'


def distal_to(segs: dict, up: str, lang: str | None = None) -> str:
    """"distal to the occlusion of Mid RCA": why a vessel is drawn without flow; `up` is the segment it is blocked in."""
    occluded = names_occlusion(segs.get(up) or {})
    return say(lang, f"distal to the {'occlusion' if occluded else 'CTO flag'} of {escape(SEGMENT_NAMES[up])}",
               "en aval de " + ("l'occlusion" if occluded else "la CTO signalée") + f" ({escape(SEGMENT_NAMES_FR[up])})")


def segment_tip(g: str, v: dict, cuts: dict, states: dict | None, no_flow: str | None, lang: str | None = None,
                flag_words: bool = False) -> str:
    """Hover text of a segment label: what is shown, the model estimate and the probabilities with their thresholds.
    `flag_words` (final reading rules fr8 and fr9): the words of a possible lesion are those of its %, or "stenosis flagged" without a %,
    and the French words of what is shown agree with the stenosis."""
    state, chance = (states or {}).get(g), chance_text(v, severe_from(g))
    named = flag_words and state == "possible"
    bare = named and v["display_pct"] is None  # "Ramus: stenosis flagged; no % shown (model estimate 3.0%), P(significant) ..."
    flag_en, flag_fr = (f"{x}{sep}" for x, sep in zip(fr.possible_words(v, g), ("; ", " ; "))) if bare else ("", "")
    word = "" if v.get("display_pct", 0) is None else f" ({category_label(v, g, lang, flag_words)})"
    p = shown(v["prob_significant"], v["prob_threshold"], 3)
    lesions = [(k, shown(v[k + "_prob"], lesion_cut(v, cuts, k), 2)) for k in LESION_NAMES
               if k + "_prob" in v and lesion_cut(v, cuts, k) is not None]
    if lang == "fr":
        flag = "signalée" if flag_words else "signalé"  # fr8: the stenosis is flagged, not the segment
        flagged = flag if v["significant"] else f"non {flag}"
        call = (f" ({'signalé' if is_flagged(v) else 'non signalé'})" if states is None else
                (f" ({chance[1]})" if chance[1] else "") if bare else
                (f" (sténose signalée, affichée sous {state_from(v, g)} %" if named else
                 f" (signalé, affiché sous {state_from(v, g)} % : lésion significative possible")
                + (f" ; {chance[1]}" if chance[1] else "") + ")" if state == "possible" else
                f" ({flagged} ; {'sévère' if state == 'severe' else 'non sévère'})")
        value = (f"affiché {pct_text(v, lang)}" if not flag_words or v.get("display_pct") is None else
                 "aucune sténose affichée" if fr.reads_normal(v) else f"sténose affichée {pct_text(v, lang)}")
        shown_as = (f"{flag_fr}{pct_text(v, lang)}, " if v.get("display_pct") is None else
                    f"{value}{word} ; "
                    + (("occluse" if flag_words else "occlus") + " (P(occlusion) au-dessus de son seuil d'affichage, " + occlusion_tag(v, lang) + "), " if v.get("occluded")
                       else "occluse (estimation du modèle de 100 %), " if v.get("occluded_by_estimate")
                       else "occlus (CTO signalée), " if is_occluded(v) else "")
                    + ("stent possible (degré peu fiable après ICP), " if v.get("possible_stent") else "")
                    + f"estimation du modèle {estimate_text(v, lang)}, ")
        return (f"{SEGMENT_NAMES_FR[g]} : {shown_as}P(significative) {dec(lang, p)}, seuil "
                f"{dec(lang, format(v['prob_threshold'], '.4f'))}{call}"
                + "".join(f" ; P({LESION_NAMES_FR[k]}) {dec(lang, x)}" for k, x in lesions)
                + (f" ; sans flux antérograde sur le schéma ({no_flow})" if no_flow else ""))
    call = (f" ({'flagged' if is_flagged(v) else 'not flagged'})" if states is None else
            (f" ({chance[0]})" if chance[0] else "") if bare else
            (f" (stenosis flagged, shown below {state_from(v, g)}%" if named else
             f" (flagged but shown below {state_from(v, g)}%: possible significant lesion") + (f"; {chance[0]}" if chance[0] else "") + ")"
            if state == "possible" else
            f" ({'flagged' if v['significant'] else 'not flagged'}; {'severe' if state == 'severe' else 'not severe'})")
    shown_as = (f"{flag_en}{pct_text(v)}, " if v.get("display_pct") is None else
                f"shown {pct_text(v)}{word}; "
                + ("occluded (P(occluded) above its display threshold, " + (v.get("occlusion_tag") or "") + "), " if v.get("occluded")
                   else "occluded (model estimate of 100%), " if v.get("occluded_by_estimate")
                   else "occluded (CTO flag), " if is_occluded(v) else "")
                + ("possible stent (grade may be unreliable after PCI), " if v.get("possible_stent") else "")
                + f"model estimate {estimate_text(v)}, ")
    return (f"{SEGMENT_NAMES[g]}: {shown_as}P(significant) {p} vs threshold {v['prob_threshold']:.4f}{call}"
            + "".join(f"; P({LESION_NAMES[k]}) {x}" for k, x in lesions)
            + (f"; no antegrade flow shown ({no_flow})" if no_flow else ""))


def schema_svg(segs: dict, cuts: dict, left_dominant: bool = False, not_imaged: dict | None = None,
               states: dict | None = None, band_of: dict | None = None, physiology: dict | None = None,
               pct_label=None, lang: str | None = None, flag_words: bool = False) -> str:
    """`not_imaged`: {segment: side} of the side check (no run of that coronary side read); drawn greyed out with
    no value. `states` (2.2.3 results, see states_of): severe labels blue, possible labels amber with their chance
    ≥70%, label boxes kept inside the drawing. `band_of` (2.2.4 results, with `states`): {segment: green / yellow /
    red}; the label shows the segment, its % and its lesion tags only (P and chance in the hover text), possible
    labels get a dashed outline. `physiology` (2.2.5, final reading fr2): {"region": [segments], "en": tag text,
    "title": hover text} when the predicted LAD FFR or iFR is abnormal; the region gets a red dashed halo and a tag.
    `flag_words`: see `segment_tip`."""
    not_imaged = not_imaged or {}
    bands, vessels, plates, plaques, clots, pins, labels = [], [], [], [], [], [], []
    boxes, flagged_thrombus = [], []  # label boxes; segments whose clot is placed once every label is known
    geometry, decor = (GEOMETRY_LEFT, DECOR_LEFT) if left_dominant else (GEOMETRY, DECOR)
    source, block = occluded_upstream(segs, left_dominant)
    names, brief = (SEGMENT_NAMES_FR, SHORT_FR) if lang == "fr" else (SEGMENT_NAMES, SHORT)
    no_flow = lambda up: (f"<title>{say(lang, 'No antegrade flow shown: ', 'Sans flux antérograde sur le schéma : ')}"
                          f"{distal_to(segs, up, lang)}</title>")
    for c, w, parent in decor:
        if parent in not_imaged:
            vessels.append(f'<path class="vessel notimaged" d="{path_d(c)}" stroke-width="{w}"/>')
            continue
        up = block(parent, c[0])
        vessels.append(f'<path class="vessel noflow" d="{path_d(c)}" stroke-width="{w}">{no_flow(up)}</path>' if up
                       else f'<path class="vessel" d="{path_d(c)}" stroke-width="{w}"/>')
    for g, (c, w, (lx, ly)) in geometry.items():
        v = None if g in HIDDEN_SEGMENTS else segs.get(g)
        d = path_d(c)
        L = bez_len(c)
        up = source(g)
        grey = " noflow" if up else ""
        if g in not_imaged:
            en, french = SIDE_LABEL.get(not_imaged[g], ("", ""))
            why = both(lang, f"not imaged (no {en} run read)", f"non imagé (aucune injection {french})")
            vessels.append(f'<path class="vessel notimaged" d="{d}" stroke-width="{w}"><title>{escape(names[g])}'
                           f'{say(lang, ":", " :")} {why}</title></path>')
            continue
        if v is not None and v.get("calcif"):
            # Calcification: a grey band behind the vessel, wider than it, over the whole segment, with pale
            # calcium plates along the vessel wall.
            bands.append(f'<g class="calc"><title>{escape(names[g])}{say(lang, ": calcification flag", " : calcification signalée")}</title>'
                         f'<path class="calc-edge" d="{d}" stroke-width="{w + 23}"/>'
                         f'<path class="calc-band" d="{d}" stroke-width="{w + 19}"/></g>')
            plates.append(f'<g class="calc-plates">{calcium_plates(c, w)}</g>')
        if v is not None and is_occluded(v):
            # Occluded: contrast stops at the block; no antegrade flow is drawn beyond it (grey vessel).
            near, far = split(c, CTO_AT)
            mx, my = bez(c, CTO_AT)
            tx, ty = tangent(c, CTO_AT)
            nx, ny, h = -ty, tx, w / 2 + 7
            vessels.append(f'<path class="vessel{grey}" d="{path_d(near)}" stroke-width="{w}">{no_flow(up) if up else ""}</path>'
                           f'<path class="vessel noflow" d="{path_d(far)}" stroke-width="{w}">{no_flow(up or g)}</path>')
            plaques.append(f'<line class="cto-mark" x1="{mx - nx * h:.1f}" y1="{my - ny * h:.1f}" '
                           f'x2="{mx + nx * h:.1f}" y2="{my + ny * h:.1f}" stroke-width="5"/>')
        elif up:
            vessels.append(f'<path class="vessel noflow" d="{d}" stroke-width="{w}">{no_flow(up)}</path>')
        else:
            vessels.append(f'<path class="vessel" d="{d}" stroke-width="{w}"/>')
        if v is None:
            continue
        pct, flagged = displayed_pct(v), is_flagged(v)
        # Plaque: an amber wall around a lumen narrowed in proportion to the estimated stenosis.
        if (pct or 0) >= 15 and not is_occluded(v):
            lumen = max(w * (1 - pct / 100), 1.2)
            dash = f'stroke-dasharray="{L * .18:.1f} {L * 2:.1f}" stroke-dashoffset="{-L * .41:.1f}"'
            plaques.append(f'<path class="plaque" d="{d}" stroke-width="{w + 3}" {dash}/>'
                           f'<path class="lumen{grey}" d="{d}" stroke-width="{lumen:.1f}" {dash}/>')
        if v.get("thrombus"):
            flagged_thrombus.append((g, c, w, is_occluded(v)))
        mx, my = bez(c, 0.5)
        tags = lesion_tags(v, lang)
        state = (states or {}).get(g)
        line1 = (f"{brief[g]} {percent(lang, '100')} ({say(lang, 'occluded', 'occluse' if flag_words else 'occlus')})" if names_occlusion(v) else
                 brief[g] + ((" · " + say(lang, "stenosis flagged", "sténose signalée") if flag_words else " · possible") if state == "possible" else "") if pct is None else
                 f"{brief[g]} {pct_label(v, g) if pct_label else percent(lang, str(pct))}"
                 if not fr.reads_normal(v) else f"{brief[g]} normal")
        line2 = (dec(lang, f"P {shown(v['prob_significant'], v['prob_threshold'], 3)} > {v['prob_threshold']:.3f}")
                 if v["significant"] and state != "possible" else "")
        chance = chance_text(v, severe_from(g)) if state == "possible" else ("", "")
        if v.get("occluded"):
            tags = [occlusion_tag(v, lang)] + [t for t in tags if t != "CTO"]
            line3 = " · ".join(tags)
        else:
            line3 = " · ".join(f"CTO · est. {estimate_text(v, lang, whole=not flag_words)}" if t == "CTO" and is_occluded(v) else t for t in tags)
        lines = [s for s in ((line1, line3) if band_of is not None else (line1, line2, *chance, line3)) if s]
        bw = max(len(s) * (7.6 if i == 0 else 7.0) for i, s in enumerate(lines)) + (26 if pct is None else 18)
        bh = 12 + 17 * len(lines)
        if states is not None:
            flagged = state == "severe"
            cls = ("lbl flag" if flagged else "lbl possible" if state == "possible" else
                   "lbl tagged" if tags else "lbl")
            if band_of is not None:
                cls = f"lbl band-{band_of[g]}" + (" possible" if state == "possible" else "")
            lx = max(min(lx, VIEW_W - 4 - bw), 4)  # longer and taller possible labels stay inside the drawing
            ly = max(min(ly, VIEW_H - 4 - bh), 4)
            if g == "left_main" and (pct is None or flag_words):  # "Tronc commun · signalée": clear of the next label
                lx = min(lx, round(geometry["prox_lad"][2][0] - 8 - bw, 1))
            if g == "dist_rca" and flag_words and not left_dominant and len(lines) > 1:  # above the label of the PL branch
                ly = min(ly, geometry["posterolateral"][2][1] - 2 - bh)
        else:
            cls = "lbl flag" if flagged else ("lbl tagged" if tags else "lbl")
        cx, cy = min(max(mx, lx), lx + bw), min(max(my, ly), ly + bh)
        boxes.append((lx, ly, lx + bw, ly + bh))
        pins.append(f'<line class="leader" x1="{cx:.0f}" y1="{cy:.0f}" x2="{mx:.0f}" y2="{my:.0f}"/>'
                    f'<circle class="pin" cx="{mx:.0f}" cy="{my:.0f}" r="3.4"/>')
        tip = segment_tip(g, v, cuts, states, up and distal_to(segs, up, lang), lang, flag_words)
        text = "".join(f'<text x="{lx + 9}" y="{ly + 21 + 17 * i}" class="{"t1" if i == 0 else "t2"}">{escape(s)}</text>'
                       for i, s in enumerate(lines))
        labels.append(f'<g class="{cls}"><title>{escape(tip)}</title>'
                      f'<rect x="{lx}" y="{ly}" width="{bw:.0f}" height="{bh}" rx="3"/>{text}</g>')
    for g, c, w, cto in flagged_thrombus:
        # Clot in the lumen: just proximal to a CTO block, otherwise beside the plaque; moved along the segment
        # when a label box would hide it there.
        r = max(w * .6, 8)
        places = (0.3, 0.18, 0.4, 0.08) if cto else (0.68, 0.32, 0.84, 0.16, 0.5, 0.94, 0.06)
        hidden = lambda t, pad: any(x0 - pad < bez(c, t)[0] < x1 + pad and y0 - pad < bez(c, t)[1] < y1 + pad
                                    for x0, y0, x1, y1 in boxes)
        t = next((t for pad in (r, 0) for t in places if not hidden(t, pad)), places[0])  # clear, else half visible
        px, py = bez(c, t)
        tx, ty = tangent(c, t)
        angle = math.degrees(math.atan2(ty, tx))
        if abs(angle) > 90:  # same clot, not upside down
            angle -= 180
        clots.append(clot(px, py, angle, r, names[g] + say(lang, ": thrombus flag", " : thrombus signalé")))
    halo = ""
    region = [g for g in (physiology or {}).get("region", ()) if g in geometry and g not in not_imaged]
    if region:
        title = f'<title>{escape(physiology["title"])}</title>'
        halo = "".join(f'<path class="phys-halo" d="{path_d(geometry[g][0])}" stroke-width="{geometry[g][1] + 26}">{title}</path>'
                       for g in region)
        # Tag beside the region, at the first place clear of the label boxes.
        tag = physiology["en"].split("\n")
        tw, th = max(len(x) for x in tag) * 7.4 + 18, 10 + 17 * len(tag)
        spots = []  # beside the region, on the side away from the middle of the drawing first
        for g in reversed(region):
            c = geometry[g][0]
            for t in (0.6, 0.3, 0.9, 0.45, 0.75, 0.15):
                px, py = bez(c, t)
                tx, ty = tangent(c, t)
                nx, ny = -ty, tx
                if nx * (px - VIEW_W / 2) + ny * (py - VIEW_H / 2) < 0:
                    nx, ny = -nx, -ny
                for gap in (30, 55, 85):
                    spots.append((px + nx * gap - (tw if nx < 0 else 0) - tw / 2 * (abs(nx) < .3),
                                  py + ny * gap - (th if ny < 0 else 0)))
        inside = lambda x, y: 4 <= x <= VIEW_W - 4 - tw and 4 <= y <= VIEW_H - 4 - th
        clear = lambda x, y: not any(x < x1 + 4 and x + tw > x0 - 4 and y < y1 + 4 and y + th > y0 - 4
                                     for x0, y0, x1, y1 in boxes)
        x, y = next(((x, y) for x, y in spots if inside(x, y) and clear(x, y)),
                    next(((x, y) for x, y in spots if inside(x, y)), (4, 4)))
        labels.append(f'<g class="phys-tag">{title}<rect x="{x:.0f}" y="{y:.0f}" width="{tw:.0f}" height="{th}" rx="3"/>'
                      + "".join(f'<text x="{x + 9:.0f}" y="{y + 18 + 17 * i:.0f}">{escape(line)}</text>'
                                for i, line in enumerate(tag)) + '</g>')
    for side in sorted(set(not_imaged.values()) & set(NOT_IMAGED_TAG_AT)):
        x, y = NOT_IMAGED_TAG_AT[side]
        en, french = SIDE_LABEL[side]
        lines = [x for x, code in ((f"{en.capitalize()}: not imaged", "en"), (f"{french.capitalize()} : non imagée", "fr"))
                 if lang in (None, code)]
        labels.append("".join(f'<text x="{x}" y="{y + 18 * i}" class="notimaged-tag" text-anchor="middle">'
                              f'{escape(line)}</text>' for i, line in enumerate(lines)))
    side = "Left" if left_dominant else "Right"
    aria = say(lang, f"{side}-dominant coronary schema with the estimated stenosis of each segment; calcified segments on "
                     "a grey band with calcium plates, vessels distal to a chronic total occlusion in grey, a clot symbol "
                     "on segments flagged for thrombus",
               f"Schéma coronaire en dominance {'gauche' if left_dominant else 'droite'} avec la sténose estimée de chaque "
               "segment ; segments calcifiés sur une bande grise avec plaques de calcium, vaisseaux en aval d'une "
               "occlusion en gris, symbole de caillot sur les segments signalés pour un thrombus")
    return (f'<svg class="schema" viewBox="0 0 {VIEW_W} {VIEW_H}" role="img" aria-label="{aria}">'
            f'<text x="300" y="80" class="ostium" text-anchor="middle">{say(lang, "RCA ostium", "Ostium CD")}</text>'
            f'<text x="420" y="80" class="ostium" text-anchor="middle">{say(lang, "LM ostium", "Ostium TC")}</text>'
            f'<g class="calc-bands">{halo}{"".join(bands)}</g>'
            f'<g class="vessels">{"".join(vessels)}</g><g>{"".join(plates)}{"".join(plaques)}{"".join(clots)}</g>'
            f'<g>{"".join(pins)}</g><g>{"".join(labels)}</g></svg>')


def prob_bar(p: float, cut: float, hit: bool, possible: bool = False) -> str:
    # Square-root scale so small thresholds (0.02-0.2) stay readable next to probabilities near 1.
    sx = lambda x: f"{(max(x, 0) ** 0.5) * 100:.1f}%"
    return (f'<span class="bar{" hit" if hit else ""}{" possible" if possible else ""}"><span class="fill" style="width:{sx(p)}"></span>'
            f'<span class="cut" style="left:{sx(cut)}"></span></span>')


def detail_rows(segs: dict, cuts: dict, region: tuple = (), not_assessed: dict | None = None,
                states: dict | None = None, lang: str | None = None, flag_words: bool = False) -> str:
    """Per-vessel rows. `region`: segments marked as the FFR/iFR region (only when FFR or iFR is predicted abnormal).
    `not_assessed`: {segment: reason} of the side check, listed without values. `states` (2.2.3 results): severe rows
    marked blue, possible rows amber with the state and its chance ≥70%. `flag_words`: see `segment_tip`."""
    out = []
    not_assessed = not_assessed or {}
    for vessel_en, vessel_fr, keys in VESSELS:
        rows = []
        for g in keys:
            if g in not_assessed:
                if g in HIDDEN_SEGMENTS:
                    continue
                reason = not_assessed[g] if lang != "fr" else "aucune injection de ce côté parmi les injections lues"
                rows.append(f'<li class="seg not-assessed"><span class="sname">{seg_name(g, lang)}</span>'
                            f'<span class="pct notimaged">{both(lang, *NOT_IMAGED_TEXT)}</span>'
                            f'<span class="lesions muted">{escape(reason)}</span></li>')
                continue
            v = segs.get(g)
            if v is None or g in HIDDEN_SEGMENTS:
                continue
            pct = displayed_pct(v)
            # one decimal from fr8, as in the hover text: 4.7% is below the 5% from which a % is shown, "est. 5%" is not
            model = (f'<span class="muted small"> est. {estimate_text(v, lang, whole=not flag_words)}</span>'
                     if pct is None or is_occluded(v) and not names_occlusion(v) else "")
            shown_pct = ("–" if pct is None else percent(lang, str(pct)) if not fr.reads_normal(v) else
                         f'<span class="normal">{percent(lang, "0")}</span>')
            state = (states or {}).get(g)
            named = flag_words and state == "possible"
            title = escape((f"{possible_label(v, g, lang)}{say(lang, '; ', ' ; ')}" if named else "") + pct_text(v, lang) if pct is None else
                           f"{category_label(v, g, lang, flag_words)}{say(lang, '; model estimate', ' ; estimation du modèle')} "
                           f"{estimate_text(v, lang)}"
                           + (say(lang, "; P(occluded) ", " ; P(occlusion) ") + dec(lang, f"{v['occluded_prob']:.2f}") if "occluded_prob" in v else "")
                           + (say(lang, "; P(stent) ", " ; P(stent) ") + dec(lang, f"{v['stent_prob']:.2f}") if "stent_prob" in v else ""))
            tags = "".join(f'<span class="chip warn">{t}</span>' for t in lesion_tags(v, lang)
                           if not (t == LESION_TAG["cto"] and v.get("occluded")))  # the occluded tag already says CTO
            if names_occlusion(v):  # an occlusion by the estimate has no type
                kind = f" · {escape(occlusion_tag(v, lang))}" if v.get("occluded") else ""
                tags += f'<span class="chip occ">{say(lang, "Occluded", "Occluse" if flag_words else "Occlus")}{kind}</span>'
            if g in region:
                tags += f'<span class="chip region">{say(lang, "FFR/iFR region", "Région FFR/iFR")}</span>'
            stent_note = (' · <span class="stent-note">' + say(lang, "possible stent: grade may be unreliable after PCI",
                                                                "stent possible : degré peu fiable après ICP") + "</span>"
                          if v.get("possible_stent") else "")
            sub = " · ".join(f"{'CTO' if k == 'cto' else lesion_name(k, lang).capitalize()} "
                             f"{lesion_value(v, cuts, k, lang)}"
                             for k in LESION_NAMES if k + "_prob" in v and lesion_cut(v, cuts, k) is not None)
            if states is None:
                mark = " is-flag" if is_flagged(v) else ""
            else:
                mark = " is-flag" if state == "severe" else " is-possible" if state == "possible" else ""
            if state == "possible":
                chance = [escape(x) for x, code in zip(chance_text(v, severe_from(g)), LANGUAGES) if x and lang in (None, code)]
                note = both(lang, *((possible_label(v, g, x) for x in LANGUAGES) if named else (POSSIBLE_EN, POSSIBLE_FR)))
                sub = (f'<span class="possible-note">{" · ".join([escape(note), *chance])}</span>'
                       + (" · " + sub if sub else ""))
            p, cut = shown(v["prob_significant"], v["prob_threshold"], 3), f"{v['prob_threshold']:.4f}"
            rows.append(
                f'<li class="seg{mark}{" is-region" if g in region else ""}">'
                f'<span class="sname">{seg_name(g, lang)}{tags}</span>'
                f'<span class="pct {severity(pct or 0, v.get("display_severity"))}" title="{title}">{shown_pct}{model}</span>'
                f'<span class="pcol">{prob_bar(v["prob_significant"], v["prob_threshold"], v["significant"], state == "possible")}'
                f'<span class="pnum">P {dec(lang, p)}'
                f'<span class="muted"> / {dec(lang, cut)}</span></span></span>'
                f'<span class="lesions muted">{sub}{stent_note}</span></li>')
        out.append(f'<section class="vessel-group"><h3>{say(lang, vessel_en, vessel_fr)}</h3><ul>{"".join(rows)}</ul></section>')
    return "".join(out)


def table_groups(preds: dict, lang: str | None = None) -> list:
    """[(vessel label, [segments])] in the final reading's grouping (PDA and PL with the LCx when left dominant)."""
    left = (preds.get("coronary_dominance") or {}).get("call") == "left"
    out = []
    for key, en, fr_label, main, branches in fr.VESSELS:
        if left and key == "lcx":
            branches = (*branches, *fr.DOMINANT_BRANCHES)
        elif left and key == "rca":
            branches = tuple(g for g in branches if g not in fr.DOMINANT_BRANCHES)
        out.append((both(lang, en, fr_label), [*main, *branches]))
    return out


def row_tip(v: dict, g: str, cuts: dict, lang: str | None = None, flag_words: bool = False) -> str:
    """Hover text of a table row: the model estimate and the probabilities behind it. `flag_words`: see `segment_tip`."""
    chance = chance_text(v, severe_from(g))[1 if lang == "fr" else 0] if v.get("p_severe_calibrated") is not None else ""
    parts = ([pct_text(v, lang)] if v.get("display_pct") is None else
             [f"{say(lang, 'Model estimate', 'Estimation du modèle')} {estimate_text(v, lang)}"])
    if flag_words and v.get("display_state") == "possible" and v.get("display_pct") is None:
        parts = [possible_label(v, g, lang), *(x[0].lower() + x[1:] for x in parts)]
    parts.append(f"{say(lang, 'P(significant)', 'P(significative)')} "
                 f"{dec(lang, shown(v['prob_significant'], v['prob_threshold'], 3))}, {say(lang, 'threshold', 'seuil')} "
                 f"{dec(lang, format(v['prob_threshold'], '.4f'))}")
    parts += [chance] if chance else []
    parts += [f"P({lesion_name(k, lang)}) {dec(lang, shown(v[k + '_prob'], lesion_cut(v, cuts, k), 2))}"
              for k in LESION_NAMES if k + "_prob" in v and lesion_cut(v, cuts, k) is not None]
    if "occluded_prob" in v:
        parts.append(f"{say(lang, 'P(occluded)', 'P(occlusion)')} {dec(lang, format(v['occluded_prob'], '.2f'))}")
    return say(lang, "; ", " ; ").join(parts)


def compact_table(preds: dict, segs: dict, off: dict, region: tuple, round_pct: bool = False,
                  lang: str | None = None, flag_words: bool = False) -> str:
    cuts = preds.get("lesion_thresholds") or {}
    tables = []
    for label, names in table_groups(preds, lang):
        rows = [f'<tr class="vrow"><td colspan="3">{escape(label)}</td></tr>']
        for g in names:
            if g in off:
                rows.append(f'<tr><td>{seg_name(g, lang)}</td><td class="num muted">–</td>'
                            f'<td class="cat"><span class="cat-chip grey">{both(lang, *NOT_IMAGED_TEXT)}</span></td></tr>')
                continue
            v = segs.get(g)
            if v is None:
                continue
            possible = v.get("display_state") == "possible"
            pct = displayed_pct(v)
            tags = [("CTO" if v.get("occlusion_tag") == "CTO" else say(lang, "Acute/other", "Aiguë/autre")) if v.get("occluded") else None,
                    *(TABLE_TAG_FR[k] if lang == "fr" else TABLE_TAG[k] for k in LESION_NAMES
                      if v.get(k) and not (k == "cto" and is_occluded(v) and not v.get("occluded_by_estimate"))),
                    say(lang, "Possible stent", "Stent possible") if v.get("possible_stent") else None,
                    say(lang, "FFR/iFR region", "Région FFR/iFR") if g in region else None]
            chips = "".join(f'<span class="chip warn">{escape(t)}</span>' for t in tags if t)
            value = ("–" if pct is None else fr.rounded_text(v, g, lang) if round_pct else
                     percent(lang, "100" if is_occluded(v) else str(pct)))
            rows.append(f'<tr title="{escape(row_tip(v, g, cuts, lang, flag_words))}"><td>{seg_name(g, lang)}{chips}</td><td class="num">{value}</td>'
                        f'<td class="cat"><span class="cat-chip {fr.band(v, g)}{" possible" if possible else ""}">'
                        f'{escape(both(lang, *fr.category(v, g, flag_words)))}</span></td></tr>')
        tables.append(f'<table class="ctable"><thead><tr><th>Segment</th><th style="text-align:right">%</th>'
                      f'<th>{both(lang, "Category", "Catégorie")}</th></tr></thead><tbody>{"".join(rows)}</tbody></table>')
    return f'<div class="tables">{"".join(tables)}</div>'


def final_box(reading: dict, lang: str | None = None) -> str:
    """`reading["notes"]`, when a model has some: {"en": [text], "fr": [text]} printed under the lines."""
    def block(code: str, title: str) -> str:
        rows = "".join(f'<dt><i class="dot {x["band"] or "none"}"></i>{escape(x["label_" + code])}</dt>'
                       f'<dd>{escape(x[code])}.</dd>' for x in fr.printed_lines(reading))
        heading = f'<p class="fr-lang">{title}</p>' if lang is None else ""
        notes = "".join(f'<p class="note-line">{escape(n)}</p>' for n in (reading.get("notes") or {}).get(code, ()))
        return f'<div lang="{code}">{heading}<dl>{rows}</dl>{notes}</div>'
    blocks = "".join(block(code, title) for code, title in (("en", "English"), ("fr", "Français")) if lang in (None, code))
    return (f'<section class="card final" id="final-reading"><h2>{both(lang, "Final reading", "Lecture finale")}</h2>'
            f'<div class="fr-grid">{blocks}</div></section>')


CSS = """
/* Layout: header + verdict strip, then the coronary schema beside a narrow side column, then per-vessel detail. */
:root{
  --paper:#f7f6f4; --card:#ffffff; --ink:#1d1f24; --muted:#636872; --line:#dcdad6;
  --vessel:#7a1712; --vessel-edge:#3b0907; --plaque:#e8a521; --label:#e4e2df; --label-ink:#1d1f24;
  --flag:#1c3fae; --flag-ink:#ffffff; --thrombus:#5a2a8c; --ok:#1f7a4d; --warn:#b4570a; --bad:#b3261e;
  --sev-low:#8a6d1f; --sev-mid:#b4570a; --sev-high:#b3261e; --bar:#cfd3da;
  --noflow:#747983; --noflow-edge:#3f434b; --calc:#c9ccd2; --calc-edge:#70757f; --calc-plate:#ffffff;
  --thr-edge:#ffffff; --thr-shine:#b79be0;
  --font:system-ui,-apple-system,"Segoe UI",Roboto,"Helvetica Neue",Arial,sans-serif;
  --font-cond:"Arial Narrow","Roboto Condensed","Helvetica Neue",Arial,sans-serif;
}
@media (prefers-color-scheme: dark){:root:not([data-theme="light"]){
  color-scheme:dark; --paper:#15161a; --card:#1e2026; --ink:#ebecef; --muted:#9aa0aa; --line:#33363e;
  --vessel:#a3281f; --vessel-edge:#d0574c; --label:#2e3139; --label-ink:#ebecef; --flag:#3d63d8; --thrombus:#b48ce8;
  --ok:#4cc38a; --warn:#f0a14a; --bad:#ff7b72; --sev-low:#d9b44a; --sev-mid:#f0a14a; --sev-high:#ff7b72; --bar:#3a3e47;
  --noflow:#676d79; --noflow-edge:#a2a7b1; --calc:#8a8f9a; --calc-edge:#d5d8de; --calc-plate:#f4f5f7;
  --thr-edge:#15161a; --thr-shine:#eadcff;}}
:root[data-theme="dark"]{
  color-scheme:dark; --paper:#15161a; --card:#1e2026; --ink:#ebecef; --muted:#9aa0aa; --line:#33363e;
  --vessel:#a3281f; --vessel-edge:#d0574c; --label:#2e3139; --label-ink:#ebecef; --flag:#3d63d8; --thrombus:#b48ce8;
  --ok:#4cc38a; --warn:#f0a14a; --bad:#ff7b72; --sev-low:#d9b44a; --sev-mid:#f0a14a; --sev-high:#ff7b72; --bar:#3a3e47;
  --noflow:#676d79; --noflow-edge:#a2a7b1; --calc:#8a8f9a; --calc-edge:#d5d8de; --calc-plate:#f4f5f7;
  --thr-edge:#15161a; --thr-shine:#eadcff;}
*{box-sizing:border-box}
body{margin:0;background:var(--paper);color:var(--ink);font:14px/1.5 var(--font);
  padding-left:max(16px,env(safe-area-inset-left,0px));padding-right:max(16px,env(safe-area-inset-right,0px))}
.wrap{max-width:1180px;margin:0 auto;padding-block:24px 40px;display:grid;gap:20px}
header{display:flex;flex-wrap:wrap;justify-content:space-between;align-items:flex-end;gap:12px;
  border-bottom:2px solid var(--ink);padding-bottom:10px}
.eyebrow{font:600 11px/1 var(--font);letter-spacing:.14em;text-transform:uppercase;color:var(--muted)}
h1{margin:6px 0 0;font:700 24px/1.15 var(--font);letter-spacing:-.01em;text-wrap:balance}
h2{margin:0 0 12px;font:700 13px/1.2 var(--font);letter-spacing:.12em;text-transform:uppercase}
h3{margin:0 0 6px;font:600 12px/1.2 var(--font);letter-spacing:.1em;text-transform:uppercase;color:var(--muted)}
.meta{display:flex;flex-wrap:wrap;gap:6px 18px;color:var(--muted);font-size:12.5px;font-variant-numeric:tabular-nums}
.meta b{color:var(--ink);font-weight:600}
.research{border:1px solid var(--bad);color:var(--bad);border-radius:3px;padding:2px 7px;font-weight:600;font-size:11.5px;
  letter-spacing:.06em;text-transform:uppercase}
.verdict{display:grid;grid-template-columns:repeat(auto-fit,minmax(200px,1fr));gap:12px}
.vcell{background:var(--card);border:1px solid var(--line);border-radius:4px;padding:12px 14px;display:grid;gap:4px;align-content:start}
.vcell .k{font-size:11.5px;letter-spacing:.08em;text-transform:uppercase;color:var(--muted);font-weight:600}
.vcell .v{font-size:15px;font-weight:600}
.vcell.alert{border-left:4px solid var(--flag)}
.vcell.warnc{border-left:4px solid var(--warn)}
.main{display:grid;grid-template-columns:minmax(0,1fr) 300px;gap:20px;align-items:start}
@media (max-width:900px){.main{grid-template-columns:1fr}}
.card{background:var(--card);border:1px solid var(--line);border-radius:4px;padding:16px}
.schema-card{padding:16px 16px 8px}
.schema-title{display:flex;justify-content:space-between;align-items:baseline;flex-wrap:wrap;gap:8px;
  border-bottom:1px solid var(--ink);padding-bottom:6px;margin-bottom:8px}
.schema-title h2{margin:0;font-variant:small-caps;letter-spacing:.08em;text-transform:none;font-size:16px}
.scroll{overflow-x:auto}
.schema{display:block;width:100%;min-width:640px;height:auto}
.vessel{fill:none;stroke:var(--vessel);stroke-linecap:round;stroke-linejoin:round;
  paint-order:stroke;filter:drop-shadow(0 0 .6px var(--vessel-edge))}
.plaque{fill:none;stroke:var(--plaque);stroke-linecap:butt}
.lumen{fill:none;stroke:var(--vessel);stroke-linecap:butt}
.cto-mark{stroke:var(--ink);stroke-linecap:round}
.vessel.noflow{stroke:var(--noflow);filter:drop-shadow(0 0 .6px var(--noflow-edge))}
.lumen.noflow{stroke:var(--noflow)}
.calc path{fill:none;stroke-linecap:butt}
.calc-edge{stroke:var(--calc-edge)}
.calc-band{stroke:var(--calc)}
.calc-plate{fill:var(--calc-plate);stroke:var(--calc-edge);stroke-width:1}
.thr-edge{fill:var(--thr-edge);stroke:var(--thr-edge);stroke-width:3.4}
.thr-lobe{fill:var(--thrombus)}
.thr-shine{fill:var(--thr-shine)}
.leader{stroke:var(--muted);stroke-width:1;stroke-dasharray:3 3}
.pin{fill:var(--card);stroke:var(--muted);stroke-width:1.2}
.lbl rect{fill:var(--label);stroke:none}
.lbl text{fill:var(--label-ink);font-family:var(--font-cond)}
.lbl .t1{font-size:14px;font-weight:700}
.lbl .t2{font-size:12px}
.lbl.flag rect{fill:var(--flag)}
.lbl.flag text{fill:var(--flag-ink)}
.lbl.tagged rect{stroke:var(--warn);stroke-width:1.5}
.ostium{fill:var(--muted);font-size:11px;letter-spacing:.06em;text-transform:uppercase}
.legend{display:flex;flex-wrap:wrap;gap:6px 16px;font-size:12px;color:var(--muted);padding:6px 2px 4px}
.legend span{display:inline-flex;align-items:center;gap:6px}
.sw{display:inline-block;width:18px;height:12px;border-radius:2px}
.sw.flag{background:var(--flag)} .sw.lbl{background:var(--label)} .sw.plq{background:linear-gradient(var(--plaque) 0 30%,var(--vessel) 30% 70%,var(--plaque) 70%)}
.sw-cartoon{display:inline-block;flex:none;overflow:visible}
.side{display:grid;gap:16px}
.phys-row{display:grid;gap:5px;padding-block:10px;border-top:1px solid var(--line)}
.phys-row:first-of-type{border-top:0;padding-top:0}
.phys-head{display:flex;justify-content:space-between;align-items:center}
.phys-name{font-weight:700}
.phys-value{font-size:22px;font-weight:700;font-variant-numeric:tabular-nums}
.phys-value .muted{font-size:12px;font-weight:400;margin-left:6px}
.call{font-size:11.5px;font-weight:700;letter-spacing:.06em;text-transform:uppercase;padding:2px 8px;border-radius:999px;border:1px solid}
.call.ok{color:var(--ok)} .call.bad{color:var(--bad)}
.muted{color:var(--muted)} .small{font-size:12px;margin:0}
.bar{position:relative;display:block;height:6px;background:var(--bar);border-radius:3px;overflow:visible}
.bar .fill{position:absolute;inset:0 auto 0 0;background:var(--muted);border-radius:3px}
.bar.hit .fill{background:var(--flag)}
.bar .cut{position:absolute;top:-4px;bottom:-4px;width:2px;background:var(--ink);transform:translateX(-1px)}
.thresholds dl{display:grid;grid-template-columns:1fr auto;gap:4px 12px;margin:0;font-variant-numeric:tabular-nums}
.thresholds dt{color:var(--muted)} .thresholds dd{margin:0;font-weight:600}
.details{display:grid;grid-template-columns:repeat(auto-fit,minmax(330px,1fr));gap:16px}
.vessel-group ul{list-style:none;margin:0;padding:0}
.seg{display:grid;grid-template-columns:minmax(0,1fr) 48px 140px;grid-template-areas:"n p b" "l l l";gap:2px 12px;
  align-items:center;padding:8px 6px;border-top:1px solid var(--line)}
.seg.is-flag{background:color-mix(in srgb,var(--flag) 9%,transparent);box-shadow:inset 3px 0 0 var(--flag)}
.sname{grid-area:n;font-weight:600;display:flex;flex-wrap:wrap;gap:6px;align-items:center}
.pct{grid-area:p;text-align:right;font-weight:700;font-variant-numeric:tabular-nums}
.pcol{grid-area:b;display:grid;gap:3px}
.pnum{font-size:11.5px;font-variant-numeric:tabular-nums}
.lesions{grid-area:l;font-size:11.5px;font-variant-numeric:tabular-nums}
.sev-none{color:var(--muted)} .pct .normal{color:var(--ok)} .sev-low{color:var(--sev-low)} .sev-mid{color:var(--sev-mid)} .sev-high{color:var(--sev-high)}
.chip{font-size:10.5px;font-weight:700;letter-spacing:.05em;text-transform:uppercase;padding:1px 6px;border-radius:3px}
.chip.warn{background:var(--warn);color:#fff}
.addendum{display:grid;gap:14px}
.addendum h2{margin:0}
.steps{margin:0;padding-left:1.3em;display:grid;gap:8px;max-width:95ch}
.addendum-grid{display:grid;grid-template-columns:repeat(auto-fit,minmax(280px,1fr));gap:16px 24px}
.addendum-grid p{margin:0}
.addendum dl{display:grid;grid-template-columns:1fr auto;gap:4px 12px;margin:0 0 8px;font-variant-numeric:tabular-nums}
.addendum dt{color:var(--muted)} .addendum dd{margin:0;font-weight:600;text-align:right}
.explain{display:grid;gap:10px}
.explain h2{margin:0}
.xgrid{display:grid;grid-template-columns:repeat(auto-fit,minmax(min(100%,420px),1fr));gap:16px}
.xcard{margin:0;display:grid;gap:8px;align-content:start;border-top:1px solid var(--line);padding-top:10px}
.xcard h3{margin:0;color:var(--ink);font-size:13px;display:flex;gap:10px;align-items:baseline}
.ximgs{display:grid;grid-template-columns:1fr 1fr;gap:8px}
.ximgs img{width:100%;height:auto;border-radius:3px;background:#000}
.disclaimer{font-size:12.5px;color:var(--muted);border-top:1px solid var(--line);padding-top:12px;max-width:80ch}
"""


# v19 results only (occluded tag, FFR/iFR region rows, not-assessed rows, stent note): appended to CSS so that the
# reports of stored v13 / v15 results stay byte for byte as their own containers drew them.
CSS_V19 = """
:root{--region:#fbe4e2;--region-ink:#b3261e}
@media (prefers-color-scheme: dark){:root:not([data-theme="light"]){--region:#3a1d1c;--region-ink:#ff7b72}}
:root[data-theme="dark"]{--region:#3a1d1c;--region-ink:#ff7b72}
.chip.occ{background:var(--bad);color:#fff}
.chip.region{background:var(--region-ink);color:#fff}
.seg.is-region{background:var(--region);box-shadow:inset 3px 0 0 var(--region-ink)}
.seg.not-assessed .sname{color:var(--muted);font-weight:500}
.pct.notimaged{color:var(--muted);font-weight:600;font-size:12px;grid-column:2 / span 2;grid-row:1;text-align:right}
.vessel.notimaged{stroke:var(--line);filter:none}
.notimaged-tag{fill:var(--muted);font-size:13px;font-weight:600;letter-spacing:.04em}
.sw.notimaged{background:var(--line)}
.side-share{font-variant-numeric:tabular-nums}
.side-share.warn{color:var(--warn);font-weight:600}
.xcard.none .ximgs{display:none}
.stent-note{color:var(--warn)}
.region-call{font-weight:600}
.seg{grid-template-columns:minmax(0,1fr) auto minmax(110px,140px)}
.seg .pct{white-space:nowrap}
"""


# 2.2.3 results only (possible significant lesion state): appended so earlier reports stay byte for byte the same.
CSS_POSSIBLE = """
:root{--possible:#b86e00;--possible-bg:#fff4df}
@media (prefers-color-scheme: dark){:root:not([data-theme="light"]){--possible:#f0a14a;--possible-bg:#3a2a12}}
:root[data-theme="dark"]{--possible:#f0a14a;--possible-bg:#3a2a12}
.lbl.possible rect{fill:var(--possible-bg);stroke:var(--possible);stroke-width:2.4}
.lbl.possible text{fill:var(--label-ink)}
.lbl.possible .t1{fill:var(--possible)}
.sw.possible{flex:none;background:var(--possible-bg);box-shadow:inset 0 0 0 2px var(--possible)}
.seg.is-possible{background:color-mix(in srgb,var(--possible) 10%,transparent);box-shadow:inset 3px 0 0 var(--possible)}
.bar.possible .fill{background:var(--possible)}
.possible-note{color:var(--possible);font-weight:600}
.vcell.possiblec{border-left:4px solid var(--possible)}
"""
CSS_COMPACT = """
:root{--g-bg:#d3efe2;--g-ink:#0b5a40;--g-edge:#1a8a62;--y-bg:#ffe08a;--y-ink:#3b2c00;--y-edge:#9a7000;
  --r-bg:#b3261e;--r-ink:#ffffff;--r-edge:#7a1912;--grey-bg:#e7e6e3}
@media (prefers-color-scheme: dark){:root:not([data-theme="light"]){--g-bg:#123d2e;--g-ink:#9fe3c4;--g-edge:#4cc38a;
  --y-bg:#463707;--y-ink:#ffe28a;--y-edge:#e0b000;--r-bg:#c4362c;--r-ink:#ffffff;--r-edge:#ff8a80;--grey-bg:#2e3139}}
:root[data-theme="dark"]{--g-bg:#123d2e;--g-ink:#9fe3c4;--g-edge:#4cc38a;--y-bg:#463707;--y-ink:#ffe28a;--y-edge:#e0b000;
  --r-bg:#c4362c;--r-ink:#ffffff;--r-edge:#ff8a80;--grey-bg:#2e3139}
.wrap>*{min-width:0}
.final{display:grid;gap:14px}
.final h2{margin:0}
.fr-grid{display:grid;grid-template-columns:repeat(auto-fit,minmax(min(100%,380px),1fr));gap:20px 28px}
.fr-grid dl{display:grid;grid-template-columns:max-content 1fr;gap:6px 12px;margin:0;font-size:15px;line-height:1.4}
.fr-grid dt{font-weight:700;display:flex;align-items:baseline;gap:7px;white-space:nowrap}
.fr-grid dd{margin:0}
.dot{display:inline-block;flex:none;width:11px;height:11px;border-radius:50%;border:1.5px solid transparent;transform:translateY(1px)}
.dot.green{background:var(--g-bg);border-color:var(--g-edge)} .dot.yellow{background:var(--y-bg);border-color:var(--y-edge)}
.dot.red{background:var(--r-bg);border-color:var(--r-edge)} .dot.grey{background:var(--grey-bg);border-color:var(--line)}
.dot.none{visibility:hidden}
.fr-lang{font:600 12px/1 var(--font);letter-spacing:.1em;text-transform:uppercase;color:var(--muted);
  margin:0 0 10px;padding-bottom:8px;border-bottom:1px solid var(--line)}
.lbl.band-green rect{fill:var(--g-bg);stroke:var(--g-edge);stroke-width:1.5}
.lbl.band-green text{fill:var(--g-ink)}
.lbl.band-yellow rect{fill:var(--y-bg);stroke:var(--y-edge);stroke-width:1.5}
.lbl.band-yellow text,.lbl.band-yellow .t1{fill:var(--y-ink)}
.lbl.band-yellow.possible rect{fill:var(--y-bg);stroke:var(--y-edge);stroke-width:2.4;stroke-dasharray:6 3}
.lbl.band-red rect{fill:var(--r-bg);stroke:var(--r-edge);stroke-width:1.5}
.lbl.band-red text{fill:var(--r-ink)}
.sw.band-green{background:var(--g-bg);box-shadow:inset 0 0 0 1.5px var(--g-edge)}
.sw.band-yellow{background:var(--y-bg);box-shadow:inset 0 0 0 1.5px var(--y-edge)}
.sw.band-possible{background:var(--y-bg);outline:2px dashed var(--y-edge);outline-offset:-2px}
.sw.band-red{background:var(--r-bg);box-shadow:inset 0 0 0 1.5px var(--r-edge)}
.ctable{width:100%;border-collapse:collapse;font-variant-numeric:tabular-nums}
.ctable th{text-align:left;font:600 11px/1.2 var(--font);letter-spacing:.08em;text-transform:uppercase;color:var(--muted);
  padding:6px 8px;border-bottom:1px solid var(--ink)}
.ctable td{padding:5px 8px;border-bottom:1px solid var(--line);vertical-align:middle}
.ctable tr.vrow td{font-weight:700;padding-top:12px;border-bottom:1px solid var(--line);background:none}
.ctable td.num{text-align:right;font-weight:700;width:5.5em}
.ctable td.cat{width:1%;white-space:nowrap}
.ctable .muted{font-weight:400}
.cat-chip{display:inline-block;padding:1px 8px;border-radius:3px;font-size:12.5px;font-weight:600;border:1.5px solid transparent}
.cat-chip.green{background:var(--g-bg);color:var(--g-ink);border-color:var(--g-edge)}
.cat-chip.yellow{background:var(--y-bg);color:var(--y-ink);border-color:var(--y-edge)}
.cat-chip.yellow.possible{border-style:dashed}
.cat-chip.red{background:var(--r-bg);color:var(--r-ink);border-color:var(--r-edge)}
.cat-chip.grey{background:var(--grey-bg);color:var(--muted);border-color:var(--line)}
.ctable .chip{margin-left:6px}
.tables{display:grid;grid-template-columns:repeat(auto-fit,minmax(min(100%,460px),1fr));gap:0 28px;align-items:start}
@media (max-width:560px){.ctable td.cat{white-space:normal;width:auto}.ctable td,.ctable th{padding:5px 4px}}
.note-line{margin:10px 0 0;font-size:13px}
details.method{background:var(--card);border:1px solid var(--line);border-radius:4px;padding:0 16px}
details.method>summary{cursor:pointer;padding:14px 0;font:700 13px/1.2 var(--font);letter-spacing:.12em;text-transform:uppercase}
details.method[open]>summary{border-bottom:1px solid var(--line);margin-bottom:14px}
.method-body{display:grid;gap:18px;padding-bottom:16px}
.method-body .details{grid-template-columns:repeat(auto-fit,minmax(min(100%,330px),1fr))}
.scroll:focus-visible,summary:focus-visible{outline:2px solid var(--ink);outline-offset:3px}
@media (max-width:440px){
  .wrap{gap:14px;padding-block:16px 24px}
  .card,details.method{padding-inline:12px}
  .fr-grid dl{grid-template-columns:1fr;gap:2px}
  .fr-grid dt:not(:first-child){margin-top:8px}
  .fr-grid dd{padding-left:18px}
  .method-body .seg{grid-template-columns:minmax(0,1fr) auto;grid-template-areas:"n p" "b b" "l l";row-gap:6px}
  .method-body .pct.notimaged{grid-column:2}
  .mgrid dl{grid-template-columns:1fr;gap:2px}
  .mgrid dd{text-align:left;margin-bottom:6px}
}
.method-body .card{border:0;padding:0}
.method-body p{margin:0;max-width:100ch}
.method-body ul{margin:0;padding-left:1.2em;display:grid;gap:4px;max-width:100ch}
.mgrid{display:grid;grid-template-columns:repeat(auto-fit,minmax(min(100%,300px),1fr));gap:16px 24px}
.mgrid dl{display:grid;grid-template-columns:1fr auto;gap:4px 12px;margin:0 0 6px;font-variant-numeric:tabular-nums}
.mgrid dt{color:var(--muted)} .mgrid dd{margin:0;font-weight:600;text-align:right}
.method-body .seg.is-flag{background:color-mix(in srgb,var(--r-bg) 10%,transparent);box-shadow:inset 3px 0 0 var(--r-bg)}
.method-body .seg.is-possible{background:color-mix(in srgb,var(--y-bg) 30%,transparent);box-shadow:inset 3px 0 0 var(--y-edge)}
.method-body .bar.hit .fill{background:var(--r-bg)} .method-body .bar.possible .fill{background:var(--y-edge)}
.method-body .possible-note{color:var(--ink);font-weight:600}
.phys-halo{fill:none;stroke:var(--r-bg);stroke-opacity:.22;stroke-linecap:round}
.phys-tag rect{fill:var(--card);stroke:var(--r-bg);stroke-width:2;stroke-dasharray:6 3}
.phys-tag text{fill:var(--r-bg);font:700 13px/1 var(--font)}
.sw.phys{background:color-mix(in srgb,var(--r-bg) 22%,transparent);outline:2px dashed var(--r-bg);outline-offset:-2px}
"""

TABLE_TAG = {"calcif": "Calcified", "thrombus": "Thrombus", "cto": "CTO flag"}
TABLE_TAG_FR = {"calcif": "Calcifié", "thrombus": "Thrombus", "cto": "CTO signalée"}


def band_legend(lang: str | None = None, grey: tuple[str, str] | None = None,
                red: tuple[str, str] | None = None, yellow: tuple[str, str] | None = None,
                possible: tuple[str, str] | None = None) -> str:
    """The legend of the severity colours. `grey`: (EN, FR) of a model that has no green, only segments without a % and
    not flagged; `red`, `yellow`, `possible`: (EN, FR) of a report for which they mean something else."""
    swatch = lambda cls, text: f'<span><i class="sw band-{cls}"></i>{text}</span>'
    return ((f'<span><i class="sw lbl"></i>{both(lang, *grey)}</span>' if grey else
             swatch("green", both(lang, "No CAD (0%)", "Pas de maladie" if lang is None else "Pas de maladie (0 %)")))
            + swatch("yellow", both(lang, *(yellow or ("1–69%", "Non sévère" if lang is None else "1–69 %, non sévère"))))
            + swatch("possible", both(lang, *(possible or ("Possible significant lesion: flagged, shown below 70%",
                                      "Lésion significative possible" + (" : signalée, affichée sous 70 %" if lang else "")))))
            + swatch("red", both(lang, *(red or ("Severe: ≥70% (left main ≥50%) or occluded",
                                           "Sévère ou occlus" if lang is None else
                                           "Sévère : ≥70 % (tronc commun ≥50 %) ou occlus")))))


def report_page(model: str, header: str, reading: dict, schema: str, drawn: str, legend: str, table: str, notes: list,
                recommendation: str, method: str, lang: str | None = None, counted: str = "", explain: str = "",
                css: str = "") -> str:
    """The page of every compact coronary report: final reading, schema, segment table, `explain` (where the model looked,
    when it says so), disclaimer, and the method collapsed. `notes` and `recommendation` are text, the rest is HTML; `css` is added
    to the style sheet."""
    schema_title = say(lang, "Schéma coronaire" if lang is None else "Coronary diagram", "Schéma coronaire")
    return f"""<!doctype html>
<html lang="{lang or "en"}"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>{say(lang, f"{model} Coronary Report", f"Rapport coronarien {model}")}</title>
<style>{CSS}{CSS_V19}{CSS_POSSIBLE}{CSS_COMPACT}{css}</style></head><body>
<div class="wrap">
<header>
  <div><div class="eyebrow">{say(lang, "AI coronary angiography reading", "Lecture de la coronarographie par IA")}</div>
  <h1>{model} {escape(header)}</h1></div>
  <div class="meta">{counted}<span class="research">{say(lang, "Research use only", "Recherche uniquement")}</span></div>
</header>
{final_box(reading, lang)}
<section class="card schema-card">
  <div class="schema-title"><h2>{schema_title}</h2><span class="muted small">{drawn}. {say(lang, "Hover a label for details.", "Survoler une étiquette pour les détails.")}</span></div>
  <div class="scroll" role="region" aria-label="{both(lang, "Coronary diagram", "Schéma coronaire")}" tabindex="0">{schema}</div>
  <div class="legend">{legend}</div>
</section>
<section class="card"><h2>Segments</h2>{table}
{"".join(f'<p class="note-line">{escape(n)}</p>' for n in notes)}</section>
{explain}
<p class="disclaimer">{escape(recommendation)}</p>
<details class="method" id="method"><summary>{both(lang, "Method details", "Détails de la méthode")}</summary><div class="method-body">
{method}
</div></details>
</div></body></html>"""
