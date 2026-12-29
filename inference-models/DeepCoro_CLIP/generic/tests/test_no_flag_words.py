"""No text of this container says that a lesion was flagged by the model or is to be verified (owner's decision, 2026-12-28), in English or
French; and 1.2.4 changes words only: the sample results are those the code of 1.2.3 wrote (fixtures/stored_1.2.3_responses.json), but for
the name of the rules. Invented values.

A flagged segment without a % (most segments of this model) has no severity word. It reads "ramus: stenosis flagged" / "ramus : sténose
signalée".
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
FLAG_WORDS = re.compile(r"flagged\W+by\s+the\s+model|signalé(?:e|s|es)?\W+par\s+le\s+modèle|flagged\W+(?:by\s+the\s+model|by\s+AI)?\W*(?:is\s+|are\s+)?to\s+(?:be\s+)?verif|"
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
    "signalé par le modèle, à vérifier", "signalées par le modèle, à vérifier", "Signalée par le modèle, à\u00a0vérifier", "flagged, to verify", "a lesion flagged by the model can", "tronc commun signalé par le modèle"])
def test_the_search_finds_every_form(words):
    assert flag_words(words)


@pytest.mark.parametrize("case", CASES)
def test_no_stored_text_has_the_flag_words(case):
    assert [w for s in strings(CASES[case]) for w in flag_words(s)] == []


@pytest.mark.parametrize("lang", LANGUAGES)
@pytest.mark.parametrize("case", CASES)
def test_no_page_has_them(case, lang):
    assert flag_words(CustomPredictionService.report_html(CASES[case], lang)) == []


@pytest.mark.parametrize("lang", ["en", "fr"])
@pytest.mark.parametrize("case", ["diseased", "all_flagged_40"])
def test_a_flagged_segment_without_a_percentage_reads_stenosis_flagged_everywhere(case, lang):
    text = unescape(CustomPredictionService.report_html(CASES[case], lang)).replace("\u00a0", " ")
    said = "sténose signalée" if lang == "fr" else "stenosis flagged"
    label, colon = said[0].upper() + said[1:], " :" if lang == "fr" else ":"
    names = coronary_report.SEGMENT_NAMES_FR if lang == "fr" else coronary_report.SEGMENT_NAMES
    bare = lesions_without_pct(CASES[case])
    assert bare
    for g in bare:
        name = re.escape(names[g])
        assert re.search(rf"<title>{name}{colon} {said} ?; ", text), g
        assert re.search(rf'<title>{name}{colon} [^<]*</title><rect[^>]*/><text[^>]*class="t1">[^<]+ · {said}</text>', text), g
        assert re.search(rf'<tr title="{label} ?; [^"]*"><td>{name}<.*?possible">{label}</span>', text), g
        assert re.search(rf'<span class="sname">{name}<.*?title="{label} ?; .*?possible-note">{label}</span>', text), g
    assert f"{(fr.NAME_FR if lang == 'fr' else fr.NAME_EN)['left_main']}{colon} {said}." in text


@pytest.mark.parametrize("lang, call, legend", [
    ("en", "(stenosis flagged, shown below 70%)", "Not severe: 5–69%"), ("fr", "(sténose signalée, affichée sous 70 %)", "Non sévère : 5–69 %")])
def test_the_hover_text_says_what_is_flagged_and_the_yellow_band_starts_at_the_first_percentage_shown(lang, call, legend):
    text = unescape(CustomPredictionService.report_html(CASES["diseased"], lang)).replace("\u00a0", " ")
    assert text.count(call) == 1  # the mid LAD, the only flagged segment with a % below 70%
    assert f'<i class="sw band-yellow"></i>{legend}</span>' in text
    segs = report_html.segments_of(stored(prox_lad_stenosis=4.0, mid_lad_stenosis=5.0)["predictions"], CLASS_MAPPING)
    assert (segs["prox_lad"]["display_pct"], segs["mid_lad"]["display_pct"]) == (None, 5)


def test_several_branches_are_plural():
    for lang, line in (("en", "D1, D2: stenoses flagged"), ("fr", "OM1, OM2, ramus : sténoses signalées")):
        assert line in unescape(CustomPredictionService.report_html(CASES["all_flagged_40"], lang)).replace("\u00a0", " ")


@pytest.mark.parametrize("lang", LANGUAGES)
@pytest.mark.parametrize("path", sorted(FIXTURES.glob("stored_1.2.*_response.json")), ids=lambda p: p.name)
def test_no_page_of_an_earlier_result_has_them(path, lang):
    assert flag_words(CustomPredictionService.report_html(json.loads(path.read_text(encoding="utf-8")), lang)) == []


def test_the_page_of_the_documentation_does_not_have_them():
    examples = json.loads((ROOT / "docs/openapi.json").read_text(encoding="utf-8"))["paths"]["/inference/predict"]["post"]["responses"]["200"][
        "content"]["application/json"]["examples"]
    html, result = base64.b64decode(examples["HTML"]["value"]["data"]["htmlBase64"]).decode(), examples["JSON"]["value"]["data"]
    assert html == CustomPredictionService.report_html(result, None)
    assert flag_words(html) == []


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
