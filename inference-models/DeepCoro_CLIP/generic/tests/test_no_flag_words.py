"""No text of this container says beside a lesion with a % that it was flagged by the model and is to be verified (owner's decision,
2026-12-28), in English or French; and 1.2.4 changes words only: the sample results are those the code of 1.2.3 wrote
(fixtures/stored_1.2.3_responses.json), but for the name of the rules. Invented values.

A flagged segment without a % (most segments of this model) has no severity word. It still reads "flagged by the model, to verify": without
the flag nothing would be left to say, and "no stenosis flagged" would be false.
"""
from __future__ import annotations

import base64
import json
import re
from html import unescape
from pathlib import Path

import pytest

import coronary_report
import final_reading as fr
import report_html
from logic import CustomPredictionService
from report_input import checked_predictions
from test_render_report import CLASS_MAPPING, DISEASED, stored

ROOT = Path(__file__).resolve().parents[1]
FIXTURES = Path(__file__).parent / "fixtures"
STORED_1_2_3 = FIXTURES / "stored_1.2.3_responses.json"
FLAG_WORDS = re.compile(r"flagged\W+(?:by\s+the\s+model|by\s+AI)?\W*(?:is\s+|are\s+)?to\s+(?:be\s+)?verif|"
                        r"signalé(?:e|s|es)?\W+(?:par\s+le\s+modèle)?\W*à\s+vérifier", re.I)
LANGUAGES = (None, "en", "fr")
PERCENT = report_html.PERCENT_SEGMENTS


def flag_words(text: str) -> list[str]:
    """Every occurrence, also across a tag, an entity, a line break or a non-breaking space."""
    text = unescape(re.sub(r"<style>.*?</style>", " ", text, flags=re.S))
    return [m.group(0) for t in (text, re.sub(r"<[^>]*>", " ", text)) for m in FLAG_WORDS.finditer(t)]


def strings(x) -> list[str]:
    if isinstance(x, dict):
        return [s for v in x.values() for s in strings(v)]
    return [s for v in x for s in strings(v)] if isinstance(x, list) else [x] if isinstance(x, str) else []


def answers() -> dict:
    every = lambda names, estimate, factor=2.0: stored(**{f"{g}_stenosis": estimate for g in names}, **{f"{g}_stenosis_binary": factor for g in names})
    names = report_html.segment_names(CLASS_MAPPING)
    return {"quiet": stored(), "diseased": stored(**DISEASED), "all_flagged_40": every(names, 40.0),
            **{f"percent_segments_{x:g}": every(PERCENT, x) for x in (5.0, 23.0, 40.0, 66.0, 69.96, 92.0, 100.0)},
            "with_findings": stored(mid_lad_stenosis=48.0, mid_lad_stenosis_binary=2.0, mid_lad_calcif_binary=2.0, mid_lad_thrombus=3.0,
                                    mid_rca_stenosis=31.0, mid_rca_stenosis_binary=2.0, mid_rca_cto=3.0)}


CASES = answers()


def lesions_without_pct(result: dict) -> list[str]:
    segs = report_html.segments_of(checked_predictions(result, CLASS_MAPPING)[1], CLASS_MAPPING)
    return [g for g, v in segs.items() if g != "lvp" and v["display_state"] == "possible" and v["display_pct"] is None]


@pytest.mark.parametrize("words", [
    "mild to moderate ~40% (flagged by the model, to verify)", "1 flagged by the model (to verify)", "(signalée par le modèle, à vérifier)",
    "signalé par le modèle, à vérifier", "signalées par le modèle, à vérifier", "Signalée par le modèle, à\u00a0vérifier", "flagged, to verify"])
def test_the_search_finds_every_form(words):
    assert flag_words(words)


@pytest.mark.parametrize("case", CASES)
def test_no_stored_text_has_the_flag_words(case):
    assert [w for s in strings(CASES[case]) for w in flag_words(s)] == []


def without_bare_segments(html: str, bare: list[str]) -> str:
    """The page without what it says of the segments `bare` (flagged, no %): their schema label, table row, detail row and item of
    the final reading. Everything else stays: the other segments, the legend, the notes and the method."""
    text = unescape(html).replace("\u00a0", " ")
    names = "|".join(re.escape(table[g]) for table in (coronary_report.SEGMENT_NAMES, coronary_report.SEGMENT_NAMES_FR) for g in bare)
    short = "|".join(re.escape(table[g]) for table in (fr.NAME_EN, fr.NAME_FR) for g in bare)
    for own in (rf"<title>(?:{names}) ?: [^<]*</title>", rf'<tr title="[^"]*"><td>(?:{names})<.*?</tr>',
                rf'<li class="seg[^"]*"><span class="sname">(?:{names})<.*?</li>'):
        text, n = re.subn(own, "", text, flags=re.S)
        assert n == len(bare), own
    return re.sub(rf"(?<![A-Za-zé0-9], )\b(?:(?:{short}), )*(?:{short}) (?:flagged by the model, to verify|signalée?s? par le modèle, à vérifier)", "", text)


@pytest.mark.parametrize("lang", LANGUAGES)
@pytest.mark.parametrize("case", CASES)
def test_no_page_has_them_but_for_a_segment_without_a_percentage(case, lang):
    html, bare = CustomPredictionService.report_html(CASES[case], lang), lesions_without_pct(CASES[case])
    assert bool(bare) == (case in ("diseased", "all_flagged_40"))
    assert flag_words(without_bare_segments(html, bare) if bare else html) == []


@pytest.mark.parametrize("before, after", [
    ('<i class="sw band-possible"></i>', "Flagged by the model, to verify: "), ("shown 48% (Mild to moderate", ", flagged by the model, to verify"),
    ("mid LAD mild to moderate ~45%", " (flagged by the model, to verify)"), ("Final reading (fr9)", " flagged, to verify"),
    ('<tr title="Model estimate 48.0%', "; flagged by the model, to verify")])
def test_the_words_put_back_anywhere_else_are_found(before, after):
    html = CustomPredictionService.report_html(CASES["diseased"], "en")
    assert before in html
    bare = lesions_without_pct(CASES["diseased"])
    assert flag_words(without_bare_segments(html.replace(before, before + after, 1), bare))


@pytest.mark.parametrize("lang", LANGUAGES)
@pytest.mark.parametrize("path", sorted(FIXTURES.glob("stored_1.2.*_response.json")), ids=lambda p: p.name)
def test_no_page_of_an_earlier_result_has_them(path, lang):
    assert flag_words(CustomPredictionService.report_html(json.loads(path.read_text(encoding="utf-8")), lang)) == []


def test_the_page_of_the_documentation_does_not_have_them_beside_a_percentage():
    examples = json.loads((ROOT / "docs/openapi.json").read_text(encoding="utf-8"))["paths"]["/inference/predict"]["post"]["responses"]["200"][
        "content"]["application/json"]["examples"]
    html, result = base64.b64decode(examples["HTML"]["value"]["data"]["htmlBase64"]).decode(), examples["JSON"]["value"]["data"]
    assert html == CustomPredictionService.report_html(result, None)
    assert flag_words(without_bare_segments(html, lesions_without_pct(result))) == []


def test_what_the_container_serves_about_itself_does_not_have_them():
    for path in ("data/model_facts.json", "data/model_info.json"):
        assert [w for s in strings(json.loads((ROOT / path).read_text(encoding="utf-8"))) for w in flag_words(s)] == []


@pytest.mark.parametrize("case", CASES)
def test_the_result_is_the_one_1_2_3_wrote_but_for_the_name_of_the_rules(case):
    old, new = json.loads(STORED_1_2_3.read_text(encoding="utf-8"))[case], json.loads(json.dumps(CASES[case]))
    assert (old.pop("final_reading"), new.pop("final_reading")) == ({"rules": "fr8"}, {"rules": "fr9"})
    assert json.dumps(new) == json.dumps(old)


@pytest.mark.parametrize("lang", LANGUAGES)
@pytest.mark.parametrize("case", CASES)
def test_a_result_stored_by_1_2_3_is_drawn_like_a_new_one(case, lang):
    old = json.loads(STORED_1_2_3.read_text(encoding="utf-8"))[case]
    new = CustomPredictionService.report_html(CASES[case], lang).replace("Final reading (fr9)", "Final reading (fr9; stored as fr8)").replace(
        "Lecture finale (fr9)", "Lecture finale (fr9 ; enregistrée en fr8)")
    assert CustomPredictionService.report_html(old, lang) == new
