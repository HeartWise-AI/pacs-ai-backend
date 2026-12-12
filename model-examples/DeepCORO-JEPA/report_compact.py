"""Compact report of container 2.2.4 results (`predictions.final_reading`): the final reading at the top, the schema
coloured by severity (green: no CAD; yellow: 1-69%, possible significant lesion included, dashed; red: severe or
occluded), a short table (segment, %, category) and the attention crops. Probabilities, thresholds, the display rules
and the method sit in one collapsed "Method details" section. Results stored before 2.2.4 are drawn by
report_html.render_report exactly as before. Pure Python (no torch).
"""
from __future__ import annotations

from html import escape

import final_reading as fr
from display_calibration import anchor_pct, calibration
from report_html import (CSS, CSS_POSSIBLE, CSS_V19, LESION_NAMES, NOT_IMAGED, OPPOSITE_SIDE_WARN, SEGMENT_NAMES,
                         SIDE_LABEL, chance_text, detail_rows, displayed_pct, is_occluded, legend_cartoon, run_name,
                         schema_svg, shown, states_of, study_lesion_text)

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

TAG_EN = {"calcif": "Calcified", "thrombus": "Thrombus", "cto": "CTO flag"}

LEGEND = ('<span><i class="sw band-green"></i>No CAD (0%) · Pas de maladie</span>'
          '<span><i class="sw band-yellow"></i>1–69% · Non sévère</span>'
          '<span><i class="sw band-possible"></i>Possible significant lesion: flagged, shown below 70% · Lésion '
          'significative possible</span>'
          '<span><i class="sw band-red"></i>Severe: ≥70% (left main ≥50%) or occluded · Sévère ou occlus</span>')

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


def _knots(version: str) -> str:
    t = calibration(version)
    return ", ".join(f"{x:g}→{y:g}" for x, y in zip(t["knots"]["estimate_pct"], t["knots"]["display_pct"]))


def display_rules(version: str, chance_version: str, rules: str) -> str:
    t = calibration(version)
    return f"""<div><h3>How the shown % and the colours are set</h3><ul class="small">
<li>The model estimate runs toward the mean, so it is rescaled for display ({escape(t['version'])}): below
{t['zero_below_pct']:g}% it shows 0%; above, through {escape(_knots(version))}.</li>
<li>A segment shows ≥70% (left main ≥50%) only when P(significant) is above its severe display threshold, set on
validation so that at least half of those displays had a reported stenosis ≥70%. D2, OM1, distal LCx and ramus never
show ≥70%. Otherwise the shown % stays at most 69% (left main 49%).</li>
<li>The significant flag has its own threshold (PPV 0.26 on validation). A flagged segment shown below 70% (left main
50%) is a possible significant lesion. Its chance ≥70% is P(significant) calibrated per segment on the v19 validation
set ({escape(chance_version)}; calibration error 0.002 to 0.015 by segment).</li>
<li>P(occluded) above its threshold (main vessels) shows 100% (occluded), tagged CTO when the CTO flag is set.</li>
<li>Final reading ({escape(rules)}): fixed rules on the shown % and state, no language model. Percentages are rounded
to the nearest 10. Severe ≥90% reads critical. A possible lesion reads mild to moderate (&lt;30%) or moderate to
severe (≥30%). Unflagged 30–49% reads moderate, 50–69% intermediate; unflagged segments below 30% are summed up as mild
disease.</li>
<li>Display only: the model estimate, the probabilities, the thresholds and the flags are unchanged.</li>
</ul></div>"""


def phys_block(p: dict | None) -> str:
    if not p:
        return ""
    if p.get("assessed") is False:
        return f'<div><h3>LAD FFR / iFR</h3><p class="small muted">Not assessed: {escape(p.get("not_assessed_reason", ""))}.</p></div>'
    rows = "".join(
        f"<dt>{name} (estimate {p[k]:.2f})</dt><dd>{'abnormal' if p[f'{k}_abnormal'] else 'normal'} · P(≤ {cut}) "
        f"{shown(p[f'{k}_abnormal_prob'], p[f'{k}_abnormal_threshold'], 2)} / {p[f'{k}_abnormal_threshold']:.4f}</dd>"
        for k, name, cut in (("ffr", "FFR", "0.80"), ("ifr", "iFR", "0.89")))
    return (f'<div><h3>LAD FFR / iFR</h3><dl>{rows}</dl><p class="muted small">Operating point '
            f'{escape(p["operating_point"])}. '
            + ("Refers to the proximal and mid LAD, where pressure was measured in training; it does not locate the "
               "culprit lesion. " if "region" in p else "")
            + "Test AUROC about 0.71. Does not replace invasive FFR/iFR.</p></div>")


def flags_block(preds: dict, segs: dict) -> str:
    cuts = preds.get("lesion_thresholds") or {}
    rows = "".join(f"<dt>{LESION_NAMES[k].capitalize()} flag</dt><dd>P &gt; {cuts[k]:.4f}</dd>"
                   for k in LESION_NAMES if k in cuts)
    if "occluded_threshold" in preds:
        rows += f"<dt>100% (occluded)</dt><dd>P &gt; {preds['occluded_threshold']['threshold']:.2f}</dd>"
    if "stent_annotation" in preds:
        rows += f"<dt>Possible stent</dt><dd>P &gt; {preds['stent_annotation']['threshold']:.4f}</dd>"
    study = study_lesion_text(preds.get("study_lesions"))
    own = preds.get("model_dominance")
    dom = preds.get("coronary_dominance")
    extra = []
    if cuts:
        extra.append(f"Lesion flags: operating point {escape(cuts.get('operating_point', ''))}, few false alarms, "
                     "many findings missed.")
    if study:
        extra.append(f"Study-level probability, any segment: {escape(study)}.")
    if dom:
        extra.append(f"Dominance: angiogram classifier, {dom['left_votes']} left / {dom['right_votes']} right of "
                     f"{dom['video_count']} runs" + (f", tie broken by mean P(left) {dom['mean_left_probability']:.2f}"
                                                     if dom["method"] != "majority" else "") + ".")
    if own:
        extra.append(f"Model's own dominance estimate (not used for the drawing): "
                     f"{'left' if own['dominance_left_pred'] else 'right'}, P(left) "
                     f"{shown(own['dominance_left_prob'], own['dominance_left_threshold'], 3)} / "
                     f"{own['dominance_left_threshold']:.4f}.")
    return (f'<div><h3>Thresholds</h3><dl>{rows}</dl>'
            + "".join(f'<p class="muted small">{x}</p>' for x in extra) + "</div>")


def table_groups(preds: dict) -> list:
    """[(EN · FR vessel label, [segments])] in the final reading's grouping (PDA and PL with the LCx when left dominant)."""
    left = (preds.get("coronary_dominance") or {}).get("call") == "left"
    out = []
    for key, en, fr_label, main, branches in fr.VESSELS:
        if left and key == "lcx":
            branches = (*branches, *fr.DOMINANT_BRANCHES)
        elif left and key == "rca":
            branches = tuple(g for g in branches if g not in fr.DOMINANT_BRANCHES)
        out.append((f"{en} · {fr_label}", [*main, *branches]))
    return out


def compact_table(preds: dict, segs: dict, off: dict, region: tuple, round_pct: bool = False) -> str:
    cuts = preds.get("lesion_thresholds") or {}
    tables = []
    for label, names in table_groups(preds):
        rows = [f'<tr class="vrow"><td colspan="3">{escape(label)}</td></tr>']
        for g in names:
            if g in off:
                rows.append(f'<tr><td>{SEGMENT_NAMES[g]}</td><td class="num muted">–</td>'
                            f'<td class="cat"><span class="cat-chip grey">{NOT_IMAGED}</span></td></tr>')
                continue
            v = segs.get(g)
            if v is None:
                continue
            band = fr.band(v, g)
            en, fr_cat = fr.category(v, g)
            possible = v.get("display_state") == "possible"
            pct = displayed_pct(v)
            tip = (f"Model estimate {v['stenosis_pct']:.1f}%; P(significant) "
                   f"{shown(v['prob_significant'], v['prob_threshold'], 3)}, threshold {v['prob_threshold']:.4f}"
                   + (f"; {chance_text(v, anchor_pct(g))[0]}" if v.get("p_severe_calibrated") is not None else "")
                   + "".join(f"; P({LESION_NAMES[k]}) {shown(v[k + '_prob'], cuts[k], 2)}" for k in LESION_NAMES
                             if k + "_prob" in v and k in cuts)
                   + (f"; P(occluded) {v['occluded_prob']:.2f}" if "occluded_prob" in v else ""))
            tags = [("CTO" if v.get("occlusion_tag") == "CTO" else "Acute/other") if v.get("occluded") else None,
                    *(TAG_EN[k] for k in LESION_NAMES if v.get(k) and not (k == "cto" and is_occluded(v))),
                    "Possible stent" if v.get("possible_stent") else None, "FFR/iFR region" if g in region else None]
            chips = "".join(f'<span class="chip warn">{escape(t)}</span>' for t in tags if t)
            value = fr.rounded_text(v) if round_pct else "100%" if is_occluded(v) else f"{pct}%"
            rows.append(f'<tr title="{escape(tip)}"><td>{SEGMENT_NAMES[g]}{chips}</td><td class="num">{value}</td>'
                        f'<td class="cat"><span class="cat-chip {band}{" possible" if possible else ""}">'
                        f'{escape(en)} · {escape(fr_cat)}</span></td></tr>')
        tables.append(f'<table class="ctable"><thead><tr><th>Segment</th><th style="text-align:right">%</th>'
                      f'<th>Category · Catégorie</th></tr></thead><tbody>{"".join(rows)}</tbody></table>')
    return f'<div class="tables">{"".join(tables)}</div>'


def final_box(reading: dict) -> str:
    def block(lang: str, title: str) -> str:
        rows = "".join(f'<dt><i class="dot {x["band"] or "none"}"></i>{escape(x["label_" + lang])}</dt>'
                       f'<dd>{escape(x[lang])}.</dd>' for x in reading["lines"])
        return f'<div lang="{lang}"><p class="fr-lang">{title}</p><dl>{rows}</dl></div>'
    return (f'<section class="card final" id="final-reading"><h2>Final reading · Lecture finale</h2>'
            f'<div class="fr-grid">{block("en", "English")}{block("fr", "Français")}</div></section>')


def explain_compact(items: list[dict], segs: dict, round_pct: bool = False) -> str:
    if not items:
        return ""
    cards = []
    for it in items:
        g = it["segment"]
        v = segs.get(g)
        head = f'<h3>{escape(SEGMENT_NAMES.get(g, g))}' + (f' <span>{fr.rounded_text(v) if round_pct else "100%" if is_occluded(v) else str(displayed_pct(v)) + "%"}</span>' if v else "") + "</h3>"
        share = it.get("opposite_side_attention")
        warn = (f' <span class="side-share warn">⚠ {share * 100:.0f}% of the attention is on runs of the other coronary '
                f'side.</span>' if share is not None and share >= OPPOSITE_SIDE_WARN else "")
        if not it.get("has_crop"):
            why = (f"No crop on a {SIDE_LABEL[it['no_side_view']][0]} run." if it.get("no_side_view") in SIDE_LABEL
                   else "No crop: the segment mask was too small in every run.")
            cards.append(f'<figure class="xcard none">{head}<p class="muted small">{why}{warn}</p></figure>')
            continue
        img = it.get("images")
        pictures = (f'<div class="ximgs"><img src="data:image/jpeg;base64,{img["crop"]}" alt="Crop of '
                    f'{escape(SEGMENT_NAMES.get(g, g))} with the attention overlaid" width="320" height="320">'
                    f'<img src="data:image/jpeg;base64,{img["frame"]}" alt="Full frame with the crop box"></div>'
                    if img else '<p class="muted small">Images not stored with this result.</p>')
        cards.append(f'<figure class="xcard">{head}{pictures}<figcaption class="muted small">{escape(run_name(it))}, '
                     f'frame {it["frame"] + 1}/16. Crop weight {it["bag_attention"] * 100:.0f}%.{warn}</figcaption></figure>')
    return (f'<section class="card explain"><h2>Where the model looked · Où le modèle a regardé</h2>'
            f'<p class="muted small">Crop with the most weight for each flagged segment; bright = more attention. '
            f'Attention shows where the segment was read, not the lesion.</p><div class="xgrid">{"".join(cards)}</div></section>')


def render_compact(preds: dict, header: str, recommendation: str) -> str:
    from display_calibration import result_model_version
    version = result_model_version(preds)
    off = {g: v.get("not_assessed_reason", "not assessed") for g, v in preds["segments"].items()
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
    rules = (preds.get("final_reading") or {}).get("rules", fr.RULES)
    phys_call = fr.physiology_phrase(phys, rules) if rules != "fr1" else None
    round_pct = rules not in ("fr1", "fr2")  # 2.2.6: labels and table to the nearest 10
    physiology = None
    if phys_call and phys.get("region"):
        hit = " · ".join(n + (f" {phys[k]:.2f}" if rules not in ("fr1", "fr2") and isinstance(phys.get(k), (int, float))
                                else "") for k, n in (("ffr", "FFR"), ("ifr", "iFR")) if phys[f"{k}_abnormal"])
        physiology = {"region": list(phys["region"]), "en": f"{hit} abnormal (predicted)" if rules in ("fr1", "fr2") else f"{hit}\nabnormal (predicted)",
                      "title": f"{phys_call[0][0].upper()}{phys_call[0][1:]} · {phys_call[1]}. Predicted, does not "
                               "replace invasive measurement."}
    legend = (LEGEND + (f'<span><i class="sw notimaged"></i>{NOT_IMAGED}</span>' if off and side in SIDE_LABEL else "")
              + f'<span>{legend_cartoon("cto")}Occlusion: no flow beyond (grey) · Occlusion</span>'
              f'<span>{legend_cartoon("calcif")}Calcification</span><span>{legend_cartoon("thrombus")}Thrombus</span>'
              + ('<span><i class="sw phys"></i>Predicted FFR/iFR abnormal · FFR/iFR prédite anormale</span>'
                 if physiology else ""))
    notes = []
    if phys and phys.get("assessed") is not False:
        call = lambda k, en: (en if phys[f"{k}_abnormal"] else "normal")
        notes.append(f"LAD FFR / iFR (predicted): {call('ffr', 'abnormal')} / {call('ifr', 'abnormal')}"
                     + (" · FFR / iFR IVA prédites : " + " / ".join("anormale" if phys[f"{k}_abnormal"] else "normale"
                                                                     for k in ("ffr", "ifr"))))
    stent = [SEGMENT_NAMES[g] for g, v in segs.items() if v.get("possible_stent")]
    if stent:
        notes.append(f"Possible stent: {', '.join(stent)}. The grade may be unreliable after PCI.")
    drawn = ("Left dominant" if left else "Right dominant") + ("" if dom else " (not provided)")
    return f"""<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>DeepCORO-JEPA Coronary Report</title>
<style>{CSS}{CSS_V19}{CSS_POSSIBLE}{CSS_COMPACT}</style></head><body>
<div class="wrap">
<header>
  <div><div class="eyebrow">AI coronary angiography reading</div>
  <h1>DeepCORO-JEPA {escape(header)}</h1></div>
  <div class="meta"><span><b>{preds['n_videos']}</b> run{'' if preds['n_videos'] == 1 else 's'} read</span><span class="research">Research use only</span></div>
</header>
{final_box(preds["final_reading"])}
<section class="card schema-card">
  <div class="schema-title"><h2>Schéma coronaire</h2><span class="muted small">{drawn}. Hover a label for details.</span></div>
  <div class="scroll" role="region" aria-label="Coronary diagram · Schéma coronaire" tabindex="0">{schema_svg(segs, cuts, left_dominant=left, not_imaged={g: side for g in off} if side else None, states=states, band_of=bands, physiology=physiology,
                              pct_label=fr.rounded_text if round_pct else None)}</div>
  <div class="legend">{legend}</div>
</section>
<section class="card"><h2>Segments</h2>{compact_table(preds, segs, off, region, round_pct)}
{"".join(f'<p class="note-line">{escape(n)}</p>' for n in notes)}</section>
{explain_compact(preds.get("explainability") or [], segs, round_pct)}
<p class="disclaimer">{escape(recommendation)}</p>
<details class="method" id="method"><summary>Method details · Détails de la méthode</summary><div class="method-body">
<div class="mgrid">{phys_block(phys)}{flags_block(preds, segs)}</div>
{display_rules(version, preds.get("severe_chance_calibration") or "", rules)}
<div><h3>Per segment: P(significant) and threshold</h3><p class="muted small" style="margin-bottom:8px">Bar on a
square-root scale; the tick is the segment's validation threshold. Significant: ≥70% (left main ≥50%).</p>
<div class="details">{detail_rows(segs, cuts, region, off, states)}</div></div>
<div><h3>How the reading is made</h3>{METHOD_STEPS}</div>
<div class="mgrid">{PERFORMANCE}{LIMITS}</div>
<p class="muted small">Sources: DeepCORO-JEPA container README, model card and the v19 release dossier.</p>
</div></details>
</div></body></html>"""
