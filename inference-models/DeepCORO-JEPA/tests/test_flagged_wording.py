"""DeepCORO-JEPA 2.2.12 and 2.2.13 (words only, final reading rules fr8): a lesion the model flags but shows below 70% (left main 45%)
reads the word of its % with "flagged by the model, to verify" everywhere, never "possible significant lesion" (owner's rule,
2026-12-24). The stored state, severity, numbers and the text of the final reading are those of fr7 (2.2.11).
"""
from __future__ import annotations

import json
import re
from html import unescape
from pathlib import Path

import pytest

import final_reading as fr
from coronary_report import SEGMENT_NAMES, SEGMENT_NAMES_FR, schema_svg
import logic
from logic import FINAL_READING_RULES, CustomPredictionService
from report_input import predictions_of
from test_final_reading import DOM, SERVICE
from test_possible_state import _preds
from test_reading_bands import study

FIXTURES = Path(__file__).parent / "fixtures"
# segment, shown %, words in English and French
FLAGGED = [
    ("left_main", 25, "mild (flagged by the model, to verify)", "légère (signalée par le modèle, à vérifier)"),
    ("left_main", 44, "mild to moderate (flagged by the model, to verify)", "légère à modérée (signalée par le modèle, à vérifier)"),
    ("bx", 47, "mild to moderate (flagged by the model, to verify)", "légère à modérée (signalée par le modèle, à vérifier)"),
    ("mid_lcx", 0, "mild (flagged by the model, to verify)", "légère (signalée par le modèle, à vérifier)"),
    ("mid_lcx", 47, "mild to moderate (flagged by the model, to verify)", "légère à modérée (signalée par le modèle, à vérifier)"),
    ("mid_lcx", 66, "moderate (flagged by the model, to verify)", "modérée (signalée par le modèle, à vérifier)"),
]
LEGEND = {"en": "Flagged by the model, to verify: shown below 70% (left main 45%)",
          "fr": "Signalée par le modèle, à vérifier : affichée sous 70 % (tronc commun 45 %)",
          None: "Flagged by the model, to verify: shown below 70% (left main 45%) · Signalée par le modèle, à vérifier"}
# Where the word may stay: the name of a model output, and a vessel without any lesion to report.
ALLOWED = ("P(significant)", "P(significative)", "output significant", "sortie significant", "no significant disease",
           "no significant stenosis", "pas de maladie significative", "sans sténose significative")


def clean(text: str) -> str:
    return " ".join(unescape(text).replace("\u00a0", " ").split())


def upper(text: str) -> str:
    return text[0].upper() + text[1:]


def page(preds: dict, lang: str | None) -> str:
    """The page without its style sheet."""
    return SERVICE.report_html(preds, lang).split("</style>")[1]


def flagged(g: str, pct: int) -> dict:
    return study({g: (pct, "possible")})


def test_new_results_follow_rules_fr8():
    assert FINAL_READING_RULES == flagged("mid_lcx", 47)["final_reading"]["rules"] == "fr8"


@pytest.mark.parametrize("lang", [None, "en", "fr"])
def test_the_legend(lang):
    html = page(flagged("mid_lcx", 47), lang)
    assert clean(re.search(r'<i class="sw band-possible"></i>([^<]*)</span>', html).group(1)) == LEGEND[lang]


@pytest.mark.parametrize("lang", [None, "en", "fr"])
@pytest.mark.parametrize("g, pct, en, french", FLAGGED)
def test_the_hover_texts_and_the_detail_row(g, pct, en, french, lang):
    html = page(flagged(g, pct), lang)
    words, name = (french, SEGMENT_NAMES_FR[g]) if lang == "fr" else (en, SEGMENT_NAMES[g])
    limit = 45 if g == "left_main" else 70
    label = clean(re.search(rf"<title>({re.escape(name)}(?: :|:) (?:shown|sténose affichée)[^<]*)</title>", html).group(1))
    row = clean(re.search(rf'<tr title="([^"]*)"><td>{re.escape(name)}<', html).group(1))
    detail = re.search(rf'<span class="sname">{re.escape(name)}(?:<span.*?)?</span><span class="pct [^"]*" title="([^"]*)".*?'
                       r'<span class="possible-note">([^<]*)</span>', html, re.S)
    if lang == "fr":
        assert label.startswith(f"{name} : sténose affichée {pct} %, {words} ; estimation du modèle")
        assert f" (signalée, affichée sous {limit} % ; probabilité ≥" in label
    else:
        assert label.startswith(f"{name}: shown {pct}%, {words}; model estimate")
        assert f" (flagged, shown below {limit}%; chance ≥" in label
    assert row.startswith(f"{upper(words)} ; estimation" if lang == "fr" else f"{upper(words)}; model estimate")
    assert clean(detail.group(1)).startswith(upper(words))
    note = clean(detail.group(2))
    assert note.startswith(f"{upper(en)} · {upper(french)} · chance" if lang is None else f"{upper(words)} · ")


@pytest.mark.parametrize("g, pct, line", [
    ("left_main", 25, "tronc commun léger ~25 % (signalé par le modèle, à vérifier)"),
    ("bx", 47, "ramus léger à modéré ~45 % (signalé par le modèle, à vérifier)"),
    ("mid_lcx", 47, "Cx moyenne légère à modérée ~45 % (signalée par le modèle, à vérifier)")])
def test_french_gender(g, pct, line):
    """In the final reading the words agree with the segment, the subject of the sentence. Everywhere else they qualify the
    stenosis and are feminine, for every segment."""
    preds = study({g: (pct, "possible"), "prox_rca": (21, "not_flagged"), "mid_lad": (75, "severe"), "pda": (0, "not_flagged"),
                   "dist_rca": (100, "severe")})
    assert line in preds["final_reading"]["fr"]
    text = html = clean(page(preds, "fr").split('id="final-reading"')[1].split("</section>", 1)[1])
    # the sentences of the method whose subject is masculine: "le % affiché", "un segment signalé mais affiché"
    for masculine in ("Comment le % affiché et les couleurs", "le % affiché", "Un segment signalé mais affiché sous 70 %", "0 % est affiché",
                      "Un segment signalé affiché sous 70 %"):
        assert masculine in text, masculine
        text = text.replace(masculine, "")
    assert re.findall(r"\b(?:léger|modéré|signalé|affiché|occlus)\b", text, re.I) == []
    assert "IVP : aucune sténose affichée (Normal) ; estimation du modèle" in text
    assert "CD distale : sténose affichée 100 % (Occluse) ; occluse (P(occlusion) au-dessus de son seuil d'affichage" in text
    assert "CD dist 100 % (occluse)" in text and '<span class="cat-chip red">Occluse</span>' in text
    assert '<span class="chip occ">Occluse · aiguë/autre</span>' in text
    assert "100 % (occluse), vaisseaux principaux" in text and "affiche 100 % (occluse), avec l'étiquette CTO" in text
    name = re.escape(SEGMENT_NAMES_FR[g])
    row = re.search(rf"<td>{name}<span[^>]*>Signalée</span></td>.*?</tr>", html).group(0)
    assert f">{'Légère' if pct < 30 else 'Légère à modérée'}</span>" in row
    assert "(non signalée ; non sévère)" in text and "(signalée ; sévère)" in text


def label_boxes(svg: str) -> list[list[float]]:
    return [[float(x) for x in m] for m in re.findall(r'</title><rect x="([\d.-]+)" y="([\d.-]+)" width="(\d+)" height="(\d+)"', svg)]


def overlapping(boxes: list) -> list:
    return [(a, b) for i, a in enumerate(boxes) for b in boxes[i + 1:]
            if a[0] < b[0] + b[2] and b[0] < a[0] + a[2] and a[1] < b[1] + b[3] and b[1] < a[1] + a[3]]


@pytest.mark.parametrize("lang", [None, "en", "fr"])
@pytest.mark.parametrize("g, en, french", [
    ("left_main", "Left main: left main flagged by the model, to verify.", "Tronc commun : tronc commun signalé par le modèle, à vérifier."),
    ("bx", "LCx: ramus flagged by the model, to verify.", "Cx : ramus signalé par le modèle, à vérifier."),
    ("mid_lcx", "LCx: mid LCx flagged by the model, to verify.", "Cx : Cx moyenne signalée par le modèle, à vérifier.")])
def test_a_flagged_lesion_without_a_percentage_never_reads_the_old_phrase(g, en, french, lang):
    """Not stored by this model (the check refuses it); a model of the shared drawing can have one."""
    preds = study({g: (25, "possible")})
    v = preds["segments"][g]
    v["display_pct"] = None
    v.pop("display_severity"), v.pop("display_category")
    preds["final_reading"] = fr.final_reading(preds, rules="fr8")
    assert en in preds["final_reading"]["en"] and french in preds["final_reading"]["fr"]
    raw = page(preds, lang)
    assert len(label_boxes(raw)) == 17 and overlapping(label_boxes(raw)) == []
    html, name = clean(raw), (SEGMENT_NAMES_FR if lang == "fr" else SEGMENT_NAMES)[g]
    cell = re.search(rf'<span class="sname">{re.escape(name)}</span><span class="pct [^"]*" title="([^"]*)"', html).group(1)
    assert cell.startswith("Signalée par le modèle, à vérifier ; aucun % affiché (estimation du modèle " if lang == "fr" else
                           "Flagged by the model, to verify; no % shown (model estimate ")
    for old in ("ossible significant", "significative possible", "ossible lesion", "ésion possible", "· possible"):
        assert old not in html, old
    assert "None" not in html
    if lang != "en":
        assert "ignalée par le modèle, à vérifier" in html
    diagnosis = SERVICE.diagnosis_text(preds)
    assert f"{SEGMENT_NAMES[g]} (no % shown, chance" in diagnosis and "ossible significant" not in diagnosis
    old = fr.final_reading(preds, rules="fr3")
    assert f"{fr.NAME_EN[g]} possible significant lesion" in old["en"] and "lésion significative possible" in old["fr"]


@pytest.mark.parametrize("lang", [None, "en", "fr"])
@pytest.mark.parametrize("rules", ["fr3", "fr7", "fr8"])
def test_the_left_main_label_without_a_percentage_is_clear_of_the_next_one_under_every_rule(rules, lang):
    v = {"display_pct": None, "stenosis_pct": 5.0, "display_state": "possible", "prob_significant": 0.5, "prob_threshold": 0.1, "significant": True}
    segs = {"left_main": v, "prox_lad": {**v, "display_pct": 80, "display_state": "severe"}}
    svg = schema_svg(segs, {}, states={g: x["display_state"] for g, x in segs.items()}, band_of=dict.fromkeys(segs, "yellow"), lang=lang,
                     flag_words=rules in fr.FLAG_WORDS_RULES)
    assert len(label_boxes(svg)) == 2 and overlapping(label_boxes(svg)) == []


@pytest.mark.parametrize("lang", [None, "en", "fr"])
def test_an_occluded_left_main_label_is_clear_of_the_next_one(lang):
    boxes = label_boxes(page(study({"left_main": (100, "severe")}), lang))
    assert len(boxes) == 17 and overlapping(boxes) == []


@pytest.mark.parametrize("dominance", ["right", "left"])
@pytest.mark.parametrize("lang", [None, "en", "fr"])
def test_the_label_of_an_occluded_segment_is_clear_of_the_others(lang, dominance):
    """Each segment occluded in turn; then the distal RCA with every other one."""
    segments = [g for g in SEGMENT_NAMES if g != "lvp"]
    cases = [{g: (100, "severe")} for g in segments] + [{"dist_rca": (100, "severe"), g: (100, "severe")} for g in segments if g != "dist_rca"]
    for tag in ("acute/other", "CTO"):
        for case in cases:
            preds = study(case)
            for g in case:
                preds["segments"][g].update({"occlusion_tag": tag, "cto": tag == "CTO"})
            preds["coronary_dominance"].update({"call": dominance} if dominance == "right" else {
                "call": "left", "left_votes": 4, "right_votes": 1, "mean_left_probability": 0.8})
            CustomPredictionService.add_final_reading(preds, enabled=True)
            html = page(preds, lang)
            assert ("eft dominan" in html or "ominance gauche" in html) == (dominance == "left")
            boxes = label_boxes(html)
            assert len(boxes) == 17 and overlapping(boxes) == [], (case, tag)


def test_the_model_facts_describe_the_drawing_and_use_the_words_of_the_report():
    root = Path(__file__).resolve().parents[1]
    facts = json.loads((root / "data/model_facts.json").read_text(encoding="utf-8"))["en"]
    facts.pop("Changelogs")  # history
    displayed = facts["Warnings_and_limitations"]["Displayed_stenosis"]
    # the drawing served now (Display.final_reading on), then the one kept for a result without a final reading
    current, fallback = displayed.split("The drawing as of 2.2.13: ")[1].split(" Without a final reading ")
    assert "From 2.2.3 " not in current and "blue" not in current
    for words in ("red: severe, shown >= 70% (left main >= 45%), critical >= 90% or occluded",
                  "yellow with a dashed outline: flagged by the model but shown below 70% (left main 45%)",
                  "'Mild to moderate (flagged by the model, to verify)' / 'Légère à modérée (signalée par le modèle, à vérifier)'"):
        assert words in current, words
    assert "'Severe' (blue) when shown >= 70% (left main >= 50%)" in fallback and "left main 45%" not in fallback
    html = page(flagged("mid_lcx", 47), "en")
    assert "band-red" in html and "Mild to moderate (flagged by the model, to verify)" in html


def test_a_result_without_a_final_reading_is_drawn_as_the_model_facts_say():
    """Display.final_reading off, or a stored 2.2.3 result: blue and amber, left main 50%, the words of 2.2.3."""
    stored = json.loads((FIXTURES / "stored_v19_2.2.3_response.json").read_text(encoding="utf-8"))
    html = clean(page(predictions_of(stored), None))
    assert "Possible significant lesion" in html and "left main 50%" in html
    assert "flagged by the model, to verify" not in html and "45%)" not in html


@pytest.mark.parametrize("g, pct, en, french", FLAGGED)
def test_the_diagnosis(g, pct, en, french):
    text = SERVICE.diagnosis_text(flagged(g, pct))
    word = en.split(" (")[0]
    assert (f" No severe segment. Flagged by the model, to verify (shown below 70%, left main 45%): {SEGMENT_NAMES[g]} "
            f"({word}, {pct}%, chance ≥") in text
    assert "ossible significant" not in text


@pytest.mark.parametrize("lang, texts", [
    ("en", ("The model flag (output significant) has its own threshold",
            "A flagged segment shown below 70% (left main 45%) keeps the word of its % and reads “flagged by the model, to verify”",
            "Model flag (output significant): sensitivity / specificity", "Model flag (output significant): PPV / NPV",
            "keeps its word, followed by “flagged by the model, to verify”.",
            "P(significant) is the probability of a reported stenosis ≥70% (left main ≥50%)")),
    ("fr", ("Le signalement du modèle (sortie significant) a son propre seuil",
            "Un segment signalé mais affiché sous 70 % (tronc commun 45 %) garde le mot de son % avec la mention « signalée par le modèle, à vérifier »",
            "Signalement du modèle (sortie significant) : sensibilité / spécificité", "Signalement du modèle (sortie significant) : VPP / VPN",
            "garde son mot, suivi de « signalée par le modèle, à vérifier ».",
            "P(significative) est la probabilité d'une sténose rapportée ≥70 % (tronc commun ≥50 %)"))])
def test_the_method_details(lang, texts):
    body = clean(page(flagged("mid_lcx", 47), lang))
    for text in texts:
        assert text in body, text
    assert "is marked as flagged, to verify" not in body and "la mention signalée, à vérifier" not in body


@pytest.mark.parametrize("lang", [None, "en", "fr"])
@pytest.mark.parametrize("segments", [
    {"left_main": (25, "possible")}, {"mid_lcx": (47, "possible")}, {"mid_rca": (24, "not_flagged")},
    {"left_main": (47, "not_flagged"), "mid_lad": (92, "severe"), "D2": (0, "possible"), "om1": (66, "possible"), "dist_rca": (100, "severe")}])
def test_the_word_is_left_only_where_it_names_an_output_or_says_there_is_nothing(segments, lang):
    """Text, hover text, labels and attributes of the page, the diagnosis and every stored text."""
    assert_the_word_names_an_output(study(segments), lang)


@pytest.mark.parametrize("lang", [None, "en", "fr"])
@pytest.mark.parametrize("side", ["Left", None])
def test_the_same_on_a_page_with_every_block(lang, side):
    """Lesion flags, stent, abnormal FFR/iFR, crops, study probabilities, both dominances and, with `side`, a side not imaged."""
    preds = _preds(prob={"prox_lad": 0.9, "mid_lad": 0.14, "D2": 0.2, "prox_rca": 0.9}, ffr_logit=2.0, ifr_logit=2.0)
    preds["segments"]["prox_lad"].update({"calcif": True, "thrombus": True, "cto": True, "possible_stent": True})
    preds["study_lesions"] = {"study_calcif_prob": 0.7, "study_thrombus_prob": 0.4, "study_cto_prob": 0.2}
    preds["model_dominance"] = {"dominance_left_prob": 0.6, "dominance_left_threshold": 0.0204, "dominance_left_pred": True,
                                "operating_point": "balanced", "label_source": "model-derived labels"}
    preds["explainability"] = [{"segment": "prox_lad", "has_crop": True, "video": 0, "frame": 3, "bag_attention": 0.6,
                                "opposite_side_attention": 0.8, "series_number": "4", "view_label": "Left Coronary"},
                               {"segment": "mid_lad", "has_crop": False, "no_side_view": "left"}]
    preds["coronary_dominance"] = dict(DOM)
    views = {f"sop{i}": f"{side} Coronary" for i in range(3)} if side else None
    SERVICE.apply_side_check(preds, views, list(views or ["sop0"]), None)
    SERVICE.add_final_reading(preds, enabled=True)
    html = clean(page(preds, lang))
    for block in ("phys-halo", "stent-note", 'class="xcard"', "calc-band", "class=\"thrombus\"", *(("notimaged-tag",) if side else ())):
        assert block in html, block
    assert preds["final_reading"]["physiology"]["call"] == "abnormal"
    assert_the_word_names_an_output(preds, lang)


def assert_the_word_names_an_output(preds: dict, lang: str | None) -> None:
    texts = [clean(page(preds, lang)), SERVICE.diagnosis_text(preds), json.dumps(preds["final_reading"], ensure_ascii=False),
             json.dumps(SERVICE.recommendations(preds), ensure_ascii=False)]
    for text in texts:
        for allowed in ALLOWED:
            text = text.replace(allowed, "")
        assert not re.search(r".{0,60}signific.{0,40}", text, re.I), re.search(r".{0,60}signific.{0,40}", text, re.I).group(0)


def test_add_final_reading_changes_only_the_name_of_the_rules_in_the_stored_2_2_11_predictions():
    """The step that writes the reading, on stored display fields; the whole chain is in the next test. The stored 2.2.11 fixture
    has a flagged segment in every band."""
    old = json.loads((FIXTURES / "stored_v19_2.2.11_response.json").read_text(encoding="utf-8"))["predictions"]
    new = json.loads(json.dumps(old))
    SERVICE.add_final_reading(new, enabled=True)
    assert (old["final_reading"].pop("rules"), new["final_reading"].pop("rules")) == ("fr7", "fr8")
    assert new == old
    assert {v["display_severity"] for v in old["segments"].values() if v.get("display_state") == "possible"} == {
        "mild", "mild_to_moderate", "moderate"}


@pytest.mark.parametrize("side", ["Left", "Right", None])
def test_the_predictions_from_the_raw_outputs_differ_from_fr7_by_the_name_of_the_rules(side, monkeypatch):
    """postprocess, side check and final reading, from raw outputs of the network, with the rules of 2.2.11 and with these."""
    def chain(rules):
        monkeypatch.setattr(logic, "FINAL_READING_RULES", rules)
        preds = _preds(prob={"prox_lad": 0.9, "D2": 0.161133, "mid_rca": 0.9}, severity={"D2": 15.1, "mid_rca": 60.0},
                       ffr_logit=2.0, ifr_logit=2.0)
        views = {f"sop{i}": f"{side} Coronary" for i in range(3)} if side else None
        SERVICE.apply_side_check(preds, views, list(views or ["sop0"]), None)
        preds["coronary_dominance"] = dict(DOM)
        SERVICE.add_final_reading(preds, enabled=True)
        return json.loads(json.dumps(SERVICE.public(preds)))
    old, new = chain("fr7"), chain("fr8")
    assert (old["final_reading"].pop("rules"), new["final_reading"].pop("rules")) == ("fr7", "fr8")
    assert json.dumps(new) == json.dumps(old)
    assert any(v.get("display_state") == "possible" for v in new["segments"].values()) or side == "Right"


@pytest.mark.parametrize("lang", [None, "en", "fr"])
def test_a_result_stored_by_2_2_11_renders_byte_for_byte(lang):
    """The result (invented values) and its pages were written by the 2.2.11 code."""
    stored = json.loads((FIXTURES / "stored_v19_2.2.11_response.json").read_text(encoding="utf-8"))
    preds = predictions_of(stored)
    expected = (FIXTURES / f"stored_v19_2.2.11_report{'_' + lang if lang else ''}.html").read_text(encoding="utf-8")
    assert SERVICE.report_html(preds, lang) + "\n" == expected
    assert SERVICE.diagnosis_text(preds) == stored["diagnosis"] and "Possible significant lesion" in stored["diagnosis"]
