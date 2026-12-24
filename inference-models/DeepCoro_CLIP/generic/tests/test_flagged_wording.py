"""DeepCoro_CLIP generic 1.2.2 (words only, final reading rules fr8, those of DeepCORO-JEPA 2.2.12): the word follows the shown %,
and a segment the model flags but shows below 70% or without a % reads "flagged by the model, to verify", never "possible
significant lesion" (owner's rule, 2026-12-24). Results stored by 1.2.1 or earlier are drawn as they were. Invented values."""
from __future__ import annotations

import copy
import json
import re
from html import unescape
from pathlib import Path

import pytest

import report_html
from logic import CustomPredictionService
from report_input import NO_VIDEO_RESULT, UNREAD_RESULT
from test_render_report import CLASS_MAPPING, DISEASED, client, html_of, post, raw_outputs, reading, stored, table_row  # noqa: F401

FIXTURES = Path(__file__).parent / "fixtures"
FLAG, FLAG_FR = "(flagged by the model, to verify)", "(signalée par le modèle, à vérifier)"
OLD = re.compile(r"possible significant|significative possible|possible lesion|lésion possible|moderate to severe|modérée à sévère|"
                 r"\bintermediate\b|intermédiaire", re.I)


def page(result: dict, lang: str | None) -> str:
    """The page without its style sheet, one space between words."""
    return " ".join(unescape(CustomPredictionService.report_html(result, lang).split("</style>")[1]).replace("\u00a0", " ").split())


# estimate, probability as a multiple of the threshold, words in English and in French
SCALE = [
    (5.0, 2.0, f"mild ~10% {FLAG}", f"légère ~10 % {FLAG_FR}"),
    (29.9, 2.0, f"mild ~25% {FLAG}", f"légère ~25 % {FLAG_FR}"),
    (30.0, 2.0, f"mild to moderate ~30% {FLAG}", f"légère à modérée ~30 % {FLAG_FR}"),
    (49.9, 2.0, f"mild to moderate ~45% {FLAG}", f"légère à modérée ~45 % {FLAG_FR}"),
    (50.0, 2.0, f"moderate ~50% {FLAG}", f"modérée ~50 % {FLAG_FR}"),
    (69.9, 2.0, f"moderate ~65% {FLAG}", f"modérée ~65 % {FLAG_FR}"),
    (70.0, 2.0, "severe ~70%", "sévère ~70 %"), (89.9, 2.0, "severe ~85%", "sévère ~85 %"),
    (90.0, 2.0, "critical ~90%", "critique ~90 %"), (99.0, 2.0, "critical ~95%", "critique ~95 %"),
    (30.0, 0.4, "mild to moderate ~30%", "légère à modérée ~30 %"), (50.0, 0.4, "moderate ~50%", "modérée ~50 %"),
    (88.0, 0.4, "moderate ~65%", "modérée ~65 %"),
]


@pytest.mark.parametrize("estimate, factor, words, french", SCALE)
def test_the_word_follows_the_shown_percentage(estimate, factor, words, french):
    result = stored(mid_lad_stenosis=estimate, mid_lad_stenosis_binary=factor)
    assert reading(CustomPredictionService.report_html(result, "en"))[1] == f"mid LAD {words}."
    assert reading(CustomPredictionService.report_html(result, "fr"))[1] == f"IVA moyenne {french}."
    word = words.split(" ~")[0]
    assert f">{word[0].upper()}{word[1:]}</span></td>" in table_row(CustomPredictionService.report_html(result, "en"), "Mid LAD")


@pytest.mark.parametrize("lang", [None, "en", "fr"])
@pytest.mark.parametrize("outputs", [
    DISEASED, {}, dict(mid_lad_stenosis=66.0, mid_lad_stenosis_binary=2.0), dict(D1_stenosis=85.0, D1_stenosis_binary=2.0),
    dict(left_main_stenosis=47.0, left_main_stenosis_binary=2.0), dict(prox_rca_stenosis=38.0)])
def test_the_old_words_are_nowhere(outputs, lang):
    assert OLD.findall(page(stored(**outputs), lang)) == []


@pytest.mark.parametrize("lang, legend", [
    ("en", "Flagged by the model, to verify: shown below 70% or without a %"),
    ("fr", "Signalée par le modèle, à vérifier : affichée sous 70 % ou sans %"),
    (None, "Flagged by the model, to verify: shown below 70% or without a % · Signalée par le modèle, à vérifier")])
def test_the_legend(lang, legend):
    assert f'<i class="sw band-possible"></i>{legend}</span>' in page(stored(), lang)


@pytest.mark.parametrize("lang", [None, "en", "fr"])
def test_the_hover_texts_and_the_detail_row(lang):
    html = page(stored(mid_lad_stenosis=48.3, mid_lad_stenosis_binary=2.0), lang)
    if lang == "fr":
        words, name, value = f"légère à modérée {FLAG_FR}", "IVA moyenne", f"affiché 48 %, légère à modérée {FLAG_FR}"
        below, tag = "(signalée, affichée sous 70 %)", "Signalée"
    else:
        words, name, value = f"mild to moderate {FLAG}", "Mid LAD", f"shown 48%, mild to moderate {FLAG}"
        below, tag = "(flagged, shown below 70%)", "Flagged"
    upper = words[0].upper() + words[1:]
    label = next(t for t in re.findall(r"<title>(.*?)</title>", html) if t.startswith(name) and "%" in t)
    assert value in label and below in label
    row = re.search(rf'<tr title="([^"]*)"><td>{name}(.*?)</tr>', html)
    assert row.group(1).startswith(upper) and f'<span class="chip warn">{tag}</span>' in row.group(2)
    assert 'cat-chip yellow possible"' in row.group(2)
    note = re.search(r'<span class="possible-note">(.*?)</span>', html).group(1)
    assert note == (f"Mild to moderate {FLAG} · Légère à modérée {FLAG_FR}" if lang is None else upper)


@pytest.mark.parametrize("segment, name, en, french", [
    ("left_main", "Left main", "left main flagged by the model, to verify.", "tronc commun signalé par le modèle, à vérifier."),
    ("om1", "First obtuse marginal", "OM1 flagged by the model, to verify.", "OM1 signalée par le modèle, à vérifier.")])
@pytest.mark.parametrize("estimate", [0.4, 47.0, 85.0])
def test_a_flagged_segment_without_a_percentage_reads_the_flag_alone(segment, name, en, french, estimate):
    """The model gives no usable % there, so there is no word for the stenosis, whatever the estimate."""
    result = stored(**{f"{segment}_stenosis": estimate, f"{segment}_stenosis_binary": 2.0})
    html, page_fr = (CustomPredictionService.report_html(result, lang) for lang in ("en", "fr"))
    assert en in reading(html) and french in reading(page_fr)
    row = table_row(html, name)
    assert '<td class="num">–</td>' in row and '<span class="cat-chip yellow possible">Flagged</span>' in row
    assert 'title="Flagged by the model, to verify; no % shown' in row
    assert '<span class="possible-note">Flagged by the model, to verify</span>' in html
    assert '<span class="possible-note">Signalée par le modèle, à vérifier</span>' in page_fr
    assert "None" not in page(result, None)


def test_french_agrees_with_the_segment_in_the_reading_and_with_the_stenosis_elsewhere():
    html = page(stored(**DISEASED), "fr")
    rest = html.split('id="final-reading"')[1].split("</section>", 1)[1]
    assert "tronc commun signalé par le modèle" in html and "signalé par le modèle" not in rest
    assert "Sévère : signalée et ≥70 % ; critique ≥90 %" in rest


def test_the_method_gives_the_rules_and_the_scale():
    html = page(stored(), "en")
    assert "Final reading (fr8)" in html and "30–49% mild to moderate" in html and "90–99% critical" in html
    assert "Lecture finale (fr8)" in page(stored(), "fr") and "30–49 % légère à modérée" in page(stored(), "fr")


def test_the_stored_state_is_unchanged():
    v = report_html.segments_of(stored(**DISEASED)["predictions"], CLASS_MAPPING)
    assert [v[g]["display_state"] for g in ("prox_lad", "mid_lad", "left_main", "mid_rca")] == ["severe", "possible", "possible", "not_flagged"]


# -- results stored by earlier versions ---------------------------------------------------------------------------

OLD_RESULT = json.loads((FIXTURES / "stored_1.2.1_response.json").read_text(encoding="utf-8"))


@pytest.mark.parametrize("lang", [None, "en", "fr"])
def test_a_result_stored_by_1_2_1_is_drawn_byte_for_byte(client, lang):  # noqa: F811
    """Result and pages written by the code of 1.2.1."""
    expected = (FIXTURES / f"stored_1.2.1_report{'_' + lang if lang else ''}.html").read_text(encoding="utf-8")
    assert "ossible significant lesion" in expected or "ésion significative possible" in expected
    assert html_of(post(client, OLD_RESULT, f"?language={lang}" if lang else "")) + "\n" == expected


def test_the_same_numbers_from_this_version_have_the_new_words():
    html = page({**OLD_RESULT, "final_reading": {"rules": "fr8"}}, "en")
    assert OLD.findall(html) == [] and f"mid LAD mild to moderate ~45% {FLAG}; D1 flagged by the model, to verify" in html


def test_predict_names_the_rules_and_changes_nothing_else(client, monkeypatch):  # noqa: F811
    monkeypatch.setattr(CustomPredictionService, "is_initialized", True)
    monkeypatch.setattr(CustomPredictionService, "load_model", lambda self, config: None)
    monkeypatch.setattr(CustomPredictionService, "_select_diagnostic_runs", lambda self, dicoms: ["run"])
    monkeypatch.setattr(CustomPredictionService, "_run_inference", lambda self, dicoms: raw_outputs(**DISEASED))
    body = {"seriesInstanceImages": {}, "seriesInstanceMetadata": {}, "outputMode": "JSON"}
    answer = client.post("/inference/predict", json=body).json()["data"]
    assert answer == stored(**DISEASED) and answer["final_reading"] == {"rules": "fr8"}
    assert set(answer) == {"diagnosis", "predictions", "modelRecommendations", "final_reading"}
    monkeypatch.setattr(CustomPredictionService, "_run_inference", lambda self, dicoms: {})
    assert client.post("/inference/predict", json=body).json()["data"] == NO_VIDEO_RESULT  # no reading, no rules


@pytest.mark.parametrize("value", [None, {}, "fr8", {"rules": "fr3"}, {"rules": "fr9"}, {"rules": "fr8", "en": "<script>"}])
def test_rules_this_model_did_not_write_are_refused(client, value):  # noqa: F811
    response = post(client, {**copy.deepcopy(OLD_RESULT), "final_reading": value})
    assert response.status_code == 422 and "final_reading: " in response.json()["message"]


@pytest.mark.parametrize("answer", [NO_VIDEO_RESULT, UNREAD_RESULT])
def test_an_answer_without_a_reading_names_no_rules(client, answer):  # noqa: F811
    assert post(client, answer).status_code == 200
    assert post(client, {**answer, "final_reading": {"rules": "fr8"}}).status_code == 422
