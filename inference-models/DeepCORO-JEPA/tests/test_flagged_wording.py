"""DeepCORO-JEPA 2.2.12 (words only, final reading rules fr8): a lesion the model flags but shows below 70% (left main 45%)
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
from coronary_report import SEGMENT_NAMES, SEGMENT_NAMES_FR
from logic import FINAL_READING_RULES
from report_input import predictions_of
from test_final_reading import SERVICE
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
    label = clean(re.search(rf"<title>({re.escape(name)}(?: :|:) (?:shown|affiché)[^<]*)</title>", html).group(1))
    row = clean(re.search(rf'<tr title="([^"]*)"><td>{re.escape(name)}<', html).group(1))
    detail = re.search(rf'<span class="sname">{re.escape(name)}(?:<span.*?)?</span><span class="pct [^"]*" title="([^"]*)".*?'
                       r'<span class="possible-note">([^<]*)</span>', html, re.S)
    if lang == "fr":
        assert label.startswith(f"{name} : affiché {pct} %, {words} ; estimation du modèle")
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
    preds = study({g: (pct, "possible"), "prox_rca": (21, "not_flagged"), "mid_lad": (75, "severe")})
    assert line in preds["final_reading"]["fr"]
    html = clean(page(preds, "fr").split('id="final-reading"')[1].split("</section>", 1)[1])
    method = html.index("Comment le % affiché")
    text = html[:method] + html[html.index("Par segment : P(significative)"):]
    assert re.findall(r"\b(?:léger|modéré|signalé|affiché sous)\b", text) == []
    name = re.escape(SEGMENT_NAMES_FR[g])
    row = re.search(rf"<td>{name}<span[^>]*>Signalée</span></td>.*?</tr>", html).group(0)
    assert f">{'Légère' if pct < 30 else 'Légère à modérée'}</span>" in row
    assert "(non signalée ; non sévère)" in text and "(signalée ; sévère)" in text


@pytest.mark.parametrize("lang", [None, "en", "fr"])
def test_a_flagged_lesion_without_a_percentage_never_reads_the_old_phrase(lang):
    """Not stored by this model (the check refuses it); a model of the shared drawing can have one."""
    preds = study({"mid_lcx": (47, "possible")})
    v = preds["segments"]["mid_lcx"]
    v["display_pct"] = None
    v.pop("display_severity"), v.pop("display_category")
    preds["final_reading"] = fr.final_reading(preds, rules="fr8")
    assert "LCx: mid LCx flagged by the model, to verify." in preds["final_reading"]["en"]
    assert "Cx : Cx moyenne signalée par le modèle, à vérifier." in preds["final_reading"]["fr"]
    html = clean(page(preds, lang))
    for old in ("ossible significant", "significative possible", "ossible lesion", "ésion possible", "· possible"):
        assert old not in html, old
    assert "None" not in html
    if lang != "en":
        assert "ignalée par le modèle, à vérifier" in html
    diagnosis = SERVICE.diagnosis_text(preds)
    assert "Mid LCx (no % shown, chance" in diagnosis and "ossible significant" not in diagnosis
    old = fr.final_reading(preds, rules="fr3")
    assert "mid LCx possible significant lesion" in old["en"] and "lésion significative possible" in old["fr"]


def test_the_model_facts_use_the_words_of_the_report():
    root = Path(__file__).resolve().parents[1]
    facts = json.loads((root / "data/model_facts.json").read_text(encoding="utf-8"))["en"]
    facts.pop("Changelogs")  # history
    text = json.dumps(facts, ensure_ascii=False)
    assert "ossible significant lesion" not in text and "significative possible" not in text
    assert "Flagged by the model, to verify · Signalée par le modèle, à vérifier" in text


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
            "P(significant) is the probability of a reported stenosis ≥70% (left main ≥50%)")),
    ("fr", ("Le signalement du modèle (sortie significant) a son propre seuil",
            "Un segment signalé mais affiché sous 70 % (tronc commun 45 %) garde le mot de son % avec la mention « signalée par le modèle, à vérifier »",
            "Signalement du modèle (sortie significant) : sensibilité / spécificité", "Signalement du modèle (sortie significant) : VPP / VPN",
            "P(significative) est la probabilité d'une sténose rapportée ≥70 % (tronc commun ≥50 %)"))])
def test_the_method_details(lang, texts):
    body = clean(page(flagged("mid_lcx", 47), lang))
    for text in texts:
        assert text in body, text


@pytest.mark.parametrize("lang", [None, "en", "fr"])
@pytest.mark.parametrize("segments", [
    {"left_main": (25, "possible")}, {"mid_lcx": (47, "possible")}, {"mid_rca": (24, "not_flagged")},
    {"left_main": (47, "not_flagged"), "mid_lad": (92, "severe"), "D2": (0, "possible"), "om1": (66, "possible"), "dist_rca": (100, "severe")}])
def test_the_word_is_left_only_where_it_names_an_output_or_says_there_is_nothing(segments, lang):
    """Text, hover text, labels and attributes of the page, the diagnosis and every stored text."""
    preds = study(segments)
    texts = [clean(page(preds, lang)), SERVICE.diagnosis_text(preds), json.dumps(preds["final_reading"], ensure_ascii=False),
             json.dumps(SERVICE.recommendations(preds), ensure_ascii=False)]
    for text in texts:
        for allowed in ALLOWED:
            text = text.replace(allowed, "")
        assert not re.search(r".{0,60}signific.{0,40}", text, re.I), re.search(r".{0,60}signific.{0,40}", text, re.I).group(0)


def test_only_the_name_of_the_rules_changes_in_the_stored_predictions():
    """The stored 2.2.11 fixture has a flagged segment in every band."""
    old = json.loads((FIXTURES / "stored_v19_2.2.11_response.json").read_text(encoding="utf-8"))["predictions"]
    new = json.loads(json.dumps(old))
    SERVICE.add_final_reading(new, enabled=True)
    assert (old["final_reading"].pop("rules"), new["final_reading"].pop("rules")) == ("fr7", "fr8")
    assert new == old
    assert {v["display_severity"] for v in old["segments"].values() if v.get("display_state") == "possible"} == {
        "mild", "mild_to_moderate", "moderate"}


@pytest.mark.parametrize("lang", [None, "en", "fr"])
def test_a_result_stored_by_2_2_11_renders_byte_for_byte(lang):
    """The result (invented values) and its pages were written by the 2.2.11 code."""
    stored = json.loads((FIXTURES / "stored_v19_2.2.11_response.json").read_text(encoding="utf-8"))
    preds = predictions_of(stored)
    expected = (FIXTURES / f"stored_v19_2.2.11_report{'_' + lang if lang else ''}.html").read_text(encoding="utf-8")
    assert SERVICE.report_html(preds, lang) + "\n" == expected
    assert SERVICE.diagnosis_text(preds) == stored["diagnosis"] and "Possible significant lesion" in stored["diagnosis"]
