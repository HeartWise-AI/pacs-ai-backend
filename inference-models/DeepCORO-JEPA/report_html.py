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

from display_calibration import (CATEGORY_LABELS, LEGACY_MODEL_VERSION, anchor_pct, anchored, calibration, category,
                                 display_pct, display_state, result_display_version, result_model_version, with_display)

SEGMENT_NAMES = {
    "prox_rca": "Proximal RCA", "mid_rca": "Mid RCA", "dist_rca": "Distal RCA", "pda": "PDA",
    "posterolateral": "Posterolateral", "left_main": "Left main", "prox_lad": "Proximal LAD", "mid_lad": "Mid LAD",
    "dist_lad": "Distal LAD", "D1": "First diagonal", "D2": "Second diagonal", "prox_lcx": "Proximal LCx",
    "mid_lcx": "Mid LCx", "dist_lcx": "Distal LCx", "om1": "First obtuse marginal", "om2": "Second obtuse marginal",
    "bx": "Ramus (bisector)", "lvp": "Posterior left ventricular",
}
SHORT = {
    "prox_rca": "Prox RCA", "mid_rca": "Mid RCA", "dist_rca": "Dist RCA", "pda": "PDA", "posterolateral": "PL",
    "left_main": "Left main", "prox_lad": "Prox LAD", "mid_lad": "Mid LAD", "dist_lad": "Dist LAD", "D1": "D1",
    "D2": "D2", "prox_lcx": "Prox LCx", "mid_lcx": "Mid LCx", "dist_lcx": "Dist LCx", "om1": "OM1", "om2": "OM2",
    "bx": "Ramus", "lvp": "PLV",
}
HIDDEN_SEGMENTS = {"lvp"}  # posterior LV branch: in the JSON, never shown (v15: no training target, values not meaningful)
LESION_NAMES = {"calcif": "calcification", "thrombus": "thrombus", "cto": "chronic total occlusion"}
LESION_TAG = {"calcif": "Calcified", "thrombus": "Thrombus", "cto": "CTO"}
VESSELS = [("Right coronary", ["prox_rca", "mid_rca", "dist_rca", "pda", "posterolateral"]),
           ("Left main and LAD", ["left_main", "prox_lad", "mid_lad", "dist_lad", "D1", "D2", "bx"]),
           ("Circumflex", ["prox_lcx", "mid_lcx", "dist_lcx", "om1", "om2"])]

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
NOT_IMAGED = "Not imaged · Non imagé"
# Warning when a segment's reading leans on runs of the other coronary side (the vessel is not on screen there):
# at or above this share of its attention. See OPPOSITE_SIDE_NOTE.
OPPOSITE_SIDE_WARN = 0.5
OPPOSITE_SIDE_NOTE = ("Share of the segment's attention on runs of the other coronary side, where the segment is not "
                      "on screen; flagged at 50% or more (most of the reading then comes from views that cannot show "
                      "the vessel).")
NOT_IMAGED_TAG_AT = {"left": (640, 330), "right": (190, 330)}  # schema text of a side that is not imaged
CTO_AT = 0.5  # the block mark sits at the middle of the occluded segment (the lesion is not localised inside it)
VIEW_W, VIEW_H = 1040, 720


PROBABILITY_DECIMALS = 6  # probabilities in the response; the yes/no calls are taken on these returned values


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


def displayed_pct(v: dict) -> int:
    """The % shown for a segment (0 = normal, 100 for a CTO flag): its `display_pct`. render_report fills it in for
    results stored without it; a segment that still has none is a result from before 1.4.0, i.e. model v13. The
    model estimate `stenosis_pct` stays in the JSON and in the hover text."""
    return int(v["display_pct"]) if "display_pct" in v else display_pct(v, LEGACY_MODEL_VERSION)


def display_category(v: dict) -> str:
    return v.get("display_category") or category(displayed_pct(v), bool(v.get("cto")))


def is_occluded(v: dict) -> bool:
    """Shown 100% occluded: the stored or computed display category (v19: occluded flag; v13/v15: CTO flag)."""
    return v.get("display_category") == "occluded" if "display_category" in v else bool(v.get("cto"))


def is_flagged(v: dict) -> bool:
    return v["significant"] or is_occluded(v)


POSSIBLE = "Possible significant lesion · Lésion significative possible"


def chance_text(v: dict, a: int) -> tuple[str, str]:
    """("chance ≥70%: 12%", "probabilité ≥70 % : 12 %") for a segment with `p_severe_calibrated`; a = 70 (left main 50)."""
    c = v.get("p_severe_calibrated")
    if c is None:
        return "", ""
    n = round(c * 100)
    en, fr = ("<1%", "<1 %") if n == 0 and c > 0 else (f"{n}%", f"{n} %")
    return f"chance ≥{a}%: {en}", f"probabilité ≥{a} % : {fr}"


def states_of(preds: dict, segs: dict, model_version: str) -> dict | None:
    """{segment: "severe" | "possible" | "not_flagged"} for a 2.2.3 result (`severe_chance_calibration`), else None
    (two-state drawing of earlier results). The stored `display_state` when present."""
    if not preds.get("severe_chance_calibration"):
        return None
    return {g: v.get("display_state") or display_state(v, g, model_version) for g, v in segs.items()}


def occluded_text(v: dict) -> str:
    """'100% (occluded) - CTO' for a v19 occluded segment, '100%' for a v13/v15 CTO flag."""
    return f"100% (occluded) - {v.get('occlusion_tag') or 'acute/other'}" if v.get("occluded") else "100%"


def severity(pct: float) -> str:
    return "sev-high" if pct >= 70 else "sev-mid" if pct >= 50 else "sev-low" if pct >= 30 else "sev-none"


def pct_text(v: dict) -> str:
    """Displayed value as text: "normal" for 0, otherwise the %."""
    pct = displayed_pct(v)
    return "normal" if pct == 0 else f"{pct}%"


def lesion_tags(v: dict) -> list[str]:
    return [LESION_TAG[k] for k in LESION_NAMES if v.get(k)] + (["Possible stent"] if v.get("possible_stent") else [])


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


def schema_svg(segs: dict, cuts: dict, left_dominant: bool = False, not_imaged: dict | None = None,
               states: dict | None = None, band_of: dict | None = None, physiology: dict | None = None,
               pct_label=None) -> str:
    """`not_imaged`: {segment: side} of the side check (no run of that coronary side read); drawn greyed out with
    no value. `states` (2.2.3 results, see states_of): severe labels blue, possible labels amber with their chance
    ≥70%, label boxes kept inside the drawing. `band_of` (2.2.4 results, with `states`): {segment: green / yellow /
    red}; the label shows the segment, its % and its lesion tags only (P and chance in the hover text), possible
    labels get a dashed outline. `physiology` (2.2.5, final reading fr2): {"region": [segments], "en": tag text,
    "title": hover text} when the predicted LAD FFR or iFR is abnormal; the region gets a red dashed halo and a tag."""
    not_imaged = not_imaged or {}
    bands, vessels, plates, plaques, clots, pins, labels = [], [], [], [], [], [], []
    boxes, flagged_thrombus = [], []  # label boxes; segments whose clot is placed once every label is known
    geometry, decor = (GEOMETRY_LEFT, DECOR_LEFT) if left_dominant else (GEOMETRY, DECOR)
    source, block = occluded_upstream(segs, left_dominant)
    why = lambda up: "occlusion" if (segs.get(up) or {}).get("occluded") else "CTO flag"
    no_flow = lambda up: f"<title>No antegrade flow shown: distal to the {why(up)} of {escape(SEGMENT_NAMES[up])}</title>"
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
            en, fr = SIDE_LABEL.get(not_imaged[g], ("", ""))
            vessels.append(f'<path class="vessel notimaged" d="{d}" stroke-width="{w}"><title>{escape(SEGMENT_NAMES[g])}: '
                           f'not imaged (no {en} run read) · non imagé (aucune injection {fr})</title></path>')
            continue
        if v is not None and v.get("calcif"):
            # Calcification: a grey band behind the vessel, wider than it, over the whole segment, with pale
            # calcium plates along the vessel wall.
            bands.append(f'<g class="calc"><title>{escape(SEGMENT_NAMES[g])}: calcification flag</title>'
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
        if pct >= 15 and not is_occluded(v):
            lumen = max(w * (1 - pct / 100), 1.2)
            dash = f'stroke-dasharray="{L * .18:.1f} {L * 2:.1f}" stroke-dashoffset="{-L * .41:.1f}"'
            plaques.append(f'<path class="plaque" d="{d}" stroke-width="{w + 3}" {dash}/>'
                           f'<path class="lumen{grey}" d="{d}" stroke-width="{lumen:.1f}" {dash}/>')
        if v.get("thrombus"):
            flagged_thrombus.append((g, c, w, is_occluded(v)))
        mx, my = bez(c, 0.5)
        tags = lesion_tags(v)
        line1 = (f"{SHORT[g]} 100% (occluded)" if v.get("occluded") else
                 f"{SHORT[g]} {pct_label(v) if pct_label else str(pct) + '%'}" if pct else f"{SHORT[g]} normal")
        state = (states or {}).get(g)
        line2 = (f"P {shown(v['prob_significant'], v['prob_threshold'], 3)} > {v['prob_threshold']:.3f}"
                 if v["significant"] and state != "possible" else "")
        chance = chance_text(v, anchor_pct(g)) if state == "possible" else ("", "")
        if v.get("occluded"):
            tags = [v.get("occlusion_tag") or "acute/other"] + [t for t in tags if t != "CTO"]
            line3 = " · ".join(tags)
        else:
            line3 = " · ".join(f"CTO · est. {v['stenosis_pct']:.0f}%" if t == "CTO" and is_occluded(v) else t for t in tags)
        lines = [s for s in ((line1, line3) if band_of is not None else (line1, line2, *chance, line3)) if s]
        bw = max(len(s) * (7.6 if i == 0 else 7.0) for i, s in enumerate(lines)) + 18
        bh = 12 + 17 * len(lines)
        if states is not None:
            flagged = state == "severe"
            cls = ("lbl flag" if flagged else "lbl possible" if state == "possible" else
                   "lbl tagged" if tags else "lbl")
            if band_of is not None:
                cls = f"lbl band-{band_of[g]}" + (" possible" if state == "possible" else "")
            lx = max(min(lx, VIEW_W - 4 - bw), 4)  # longer and taller possible labels stay inside the drawing
            ly = max(min(ly, VIEW_H - 4 - bh), 4)
        else:
            cls = "lbl flag" if flagged else ("lbl tagged" if tags else "lbl")
        cx, cy = min(max(mx, lx), lx + bw), min(max(my, ly), ly + bh)
        boxes.append((lx, ly, lx + bw, ly + bh))
        pins.append(f'<line class="leader" x1="{cx:.0f}" y1="{cy:.0f}" x2="{mx:.0f}" y2="{my:.0f}"/>'
                    f'<circle class="pin" cx="{mx:.0f}" cy="{my:.0f}" r="3.4"/>')
        tip = (f"{SEGMENT_NAMES[g]}: shown {pct_text(v)} ({CATEGORY_LABELS[display_category(v)]}); "
               f"{'occluded (P(occluded) above its display threshold, ' + (v.get('occlusion_tag') or '') + '), ' if v.get('occluded') else 'occluded (CTO flag), ' if is_occluded(v) else ''}"
               f"{'possible stent (grade may be unreliable after PCI), ' if v.get('possible_stent') else ''}model estimate "
               f"{v['stenosis_pct']:.1f}%, P(significant) "
               f"{shown(v['prob_significant'], v['prob_threshold'], 3)} vs threshold {v['prob_threshold']:.4f}"
               + (f" ({'flagged' if flagged else 'not flagged'})" if states is None else
                  f" (flagged but shown below {anchor_pct(g)}%: possible significant lesion; {chance[0]})" if state == "possible"
                  else f" ({'flagged' if v['significant'] else 'not flagged'}; {'severe' if state == 'severe' else 'not severe'})")
               + "".join(f"; P({LESION_NAMES[k]}) {shown(v[k + '_prob'], cuts[k], 2)}" for k in LESION_NAMES
                         if k + "_prob" in v and k in cuts)
               + (f"; no antegrade flow shown (distal to the {why(up)} of {SEGMENT_NAMES[up]})" if up else ""))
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
        clots.append(clot(px, py, angle, r, f"{SEGMENT_NAMES[g]}: thrombus flag"))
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
        en, fr = SIDE_LABEL[side]
        labels.append(f'<text x="{x}" y="{y}" class="notimaged-tag" text-anchor="middle">{escape(en.capitalize())}: '
                      f'not imaged</text><text x="{x}" y="{y + 18}" class="notimaged-tag" text-anchor="middle">'
                      f'{escape(fr.capitalize())} : non imagée</text>')
    return (f'<svg class="schema" viewBox="0 0 {VIEW_W} {VIEW_H}" role="img" '
            f'aria-label="{"Left" if left_dominant else "Right"}-dominant coronary schema with the estimated '
            'stenosis of each segment; calcified segments on a grey band with calcium plates, vessels distal to a '
            'chronic total occlusion in grey, a clot symbol on segments flagged for thrombus">'
            '<text x="300" y="80" class="ostium" text-anchor="middle">RCA ostium</text>'
            '<text x="420" y="80" class="ostium" text-anchor="middle">LM ostium</text>'
            f'<g class="calc-bands">{halo}{"".join(bands)}</g>'
            f'<g class="vessels">{"".join(vessels)}</g><g>{"".join(plates)}{"".join(plaques)}{"".join(clots)}</g>'
            f'<g>{"".join(pins)}</g><g>{"".join(labels)}</g></svg>')


def prob_bar(p: float, cut: float, hit: bool, possible: bool = False) -> str:
    # Square-root scale so small thresholds (0.02-0.2) stay readable next to probabilities near 1.
    sx = lambda x: f"{(max(x, 0) ** 0.5) * 100:.1f}%"
    return (f'<span class="bar{" hit" if hit else ""}{" possible" if possible else ""}"><span class="fill" style="width:{sx(p)}"></span>'
            f'<span class="cut" style="left:{sx(cut)}"></span></span>')


def detail_rows(segs: dict, cuts: dict, region: tuple = (), not_assessed: dict | None = None,
                states: dict | None = None) -> str:
    """Per-vessel rows. `region`: segments marked as the FFR/iFR region (only when FFR or iFR is predicted abnormal).
    `not_assessed`: {segment: reason} of the side check, listed without values. `states` (2.2.3 results): severe rows
    marked blue, possible rows amber with the state and its chance ≥70%."""
    out = []
    not_assessed = not_assessed or {}
    for vessel, keys in VESSELS:
        rows = []
        for g in keys:
            if g in not_assessed:
                if g in HIDDEN_SEGMENTS:
                    continue
                rows.append(f'<li class="seg not-assessed"><span class="sname">{SEGMENT_NAMES[g]}</span>'
                            f'<span class="pct notimaged">{NOT_IMAGED}</span>'
                            f'<span class="lesions muted">{escape(not_assessed[g])}</span></li>')
                continue
            v = segs.get(g)
            if v is None or g in HIDDEN_SEGMENTS:
                continue
            pct = displayed_pct(v)
            model = f'<span class="muted small"> est. {v["stenosis_pct"]:.0f}%</span>' if is_occluded(v) and not v.get("occluded") else ""
            shown_pct = f"{pct}%" if pct else '<span class="normal">0%</span>'
            title = escape(f"{CATEGORY_LABELS[display_category(v)]}; model estimate {v['stenosis_pct']:.1f}%"
                           + ("; P(occluded) " + f"{v['occluded_prob']:.2f}" if "occluded_prob" in v else "")
                           + ("; P(stent) " + f"{v['stent_prob']:.2f}" if "stent_prob" in v else ""))
            tags = "".join(f'<span class="chip warn">{t}</span>' for t in lesion_tags(v)
                           if not (t == LESION_TAG["cto"] and v.get("occluded")))  # the occluded tag already says CTO
            if v.get("occluded"):
                tags += f'<span class="chip occ">Occluded · {escape(v.get("occlusion_tag") or "acute/other")}</span>'
            if g in region:
                tags += '<span class="chip region">FFR/iFR region</span>'
            stent_note = (' · <span class="stent-note">possible stent: grade may be unreliable after PCI</span>'
                          if v.get("possible_stent") else "")
            sub = " · ".join(f"{'CTO' if k == 'cto' else LESION_NAMES[k].capitalize()} {shown(v[k + '_prob'], cuts[k], 2)}"
                             for k in LESION_NAMES if k + "_prob" in v and k in cuts)
            state = (states or {}).get(g)
            if states is None:
                mark = " is-flag" if is_flagged(v) else ""
            else:
                mark = " is-flag" if state == "severe" else " is-possible" if state == "possible" else ""
            if state == "possible":
                en, fr = chance_text(v, anchor_pct(g))
                sub = (f'<span class="possible-note">{escape(POSSIBLE)}'
                       + (f" · {escape(en)} · {escape(fr)}" if en else "") + "</span>" + (" · " + sub if sub else ""))
            rows.append(
                f'<li class="seg{mark}{" is-region" if g in region else ""}">'
                f'<span class="sname">{SEGMENT_NAMES[g]}{tags}</span>'
                f'<span class="pct {severity(pct)}" title="{title}">{shown_pct}{model}</span>'
                f'<span class="pcol">{prob_bar(v["prob_significant"], v["prob_threshold"], v["significant"], state == "possible")}'
                f'<span class="pnum">P {shown(v["prob_significant"], v["prob_threshold"], 3)}'
                f'<span class="muted"> / {v["prob_threshold"]:.4f}</span></span></span>'
                f'<span class="lesions muted">{sub}{stent_note}</span></li>')
        out.append(f'<section class="vessel-group"><h3>{vessel}</h3><ul>{"".join(rows)}</ul></section>')
    return "".join(out)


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
}


def pressure_auroc_text(model_version: str) -> str:
    auroc = MODEL_REPORT_FACTS.get(model_version, {}).get("pressure_auroc")
    return f"Test AUROC about {auroc}; " if auroc else ""


# The CTO threshold the printed CTO figures were measured at, per model version, and what is known at other thresholds
# a result may carry (2.1.0 served v15 with a fixed CTO threshold of 0.70, evaluated on the validation split only).
CTO_MEASURED_THRESHOLD = {"v15": 0.2134, "v19": 0.1343}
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


POSSIBLE_NOTE = (" Possible significant lesion: the significant flag (P(significant) above its segment threshold, PPV "
                 "about 0.26 on validation) on a segment shown below 70% (left main 50%); its % is not raised. Chance "
                 "≥70% is the probability that the reported stenosis is ≥70% (left main ≥50%) at this P(significant), "
                 "calibrated per segment on the v19 validation set (centred isotonic regression, @@VERSION@@; "
                 "patient-split cross-fitted calibration error 0.002 to 0.015 by segment, 0.006 to 0.060 among the "
                 "segments shown possible). D2, OM1, distal LCx and "
                 "ramus are never shown ≥70%: a flag there is always a possible lesion with its chance.")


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
                      + (POSSIBLE_NOTE.replace("@@VERSION@@", chance_version) if chance_version else ""))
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


def run_name(it: dict) -> str:
    """"Series 12 · Right Coronary" when the result names the run (2.2.2 on), else the position of the video read."""
    if it.get("series_number"):
        return " · ".join(x for x in (f"Series {it['series_number']}", it.get("view_label")) if x)
    return f"Video {it['video'] + 1}"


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


def study_lesion_text(study: dict | None) -> str:
    """Study-level lesion probabilities (v15 on): a probability for the whole study, without a yes/no call."""
    if not study:
        return ""
    return " · ".join(f"{'CTO' if k == 'cto' else LESION_NAMES[k]} {study[f'study_{k}_prob']:.2f}"
                      for k in LESION_NAMES if f"study_{k}_prob" in study)


def model_dominance_note(dom: dict | None, model_dom: dict | None) -> str:
    """The model's own dominance estimate as a secondary line next to the classifier's call (v19 reports and the
    compact report). Says plainly whether it agrees; no threshold: its 'balanced' cut (about 0.02) is set for
    sensitivity and calls most uncertain studies left, so printing it next to the headline reads as a contradiction."""
    if not model_dom:
        return ""
    call = "left" if model_dom["dominance_left_pred"] else "right"
    p = model_dom["dominance_left_prob"]
    if dom and dom.get("call") == call:
        return f" DeepCORO-JEPA's own estimate agrees (P(left) {p:.2f})."
    if dom:
        return (f" Secondary estimate from DeepCORO-JEPA disagrees ({call}, P(left) {p:.2f}; trained on model-derived "
                "labels); the angiogram classifier decides the drawing.")
    return f" DeepCORO-JEPA's own estimate: {call} dominant (P(left) {p:.2f}; trained on model-derived labels)."


def dominance_text(dom: dict | None, model_dom: dict | None = None, v19: bool = False) -> tuple[str, str]:
    """(value, detail) for the summary strip. `dom` is the caller-supplied dominance; it alone decides the drawing."""
    note = model_dominance_note(dom, model_dom) if v19 else model_dominance_text(model_dom)
    if not dom:
        return "Not provided", "Schema drawn right dominant (the usual anatomy)." + note
    votes = f"{dom['left_votes'] if dom['call'] == 'left' else dom['right_votes']} of {dom['video_count']} diagnostic videos"
    how = (f"majority, {votes}" if dom["method"] == "majority"
           else f"tie ({dom['left_votes']}/{dom['right_votes']}) broken by mean P(left) {dom['mean_left_probability']:.2f}")
    return f"{dom['call'].capitalize()} dominant", f"Angiogram classifier, {how}." + note


def render_report(preds: dict, model_version: str, recommendation: str) -> str:
    if preds.get("final_reading"):  # 2.2.4: compact report (report_compact.py); earlier results are drawn below
        from report_compact import render_compact
        return render_compact(preds, model_version, recommendation)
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
