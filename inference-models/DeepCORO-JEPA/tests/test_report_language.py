"""`language` of /inference/render-report: one language when asked for, the English and French report otherwise."""
from __future__ import annotations

import base64
import json
import re
from html import unescape
from pathlib import Path

import pytest

from report_input import predictions_of
from test_final_reading import SERVICE, _result
from test_render_report import client  # noqa: F401 (fixture)

ENGLISH = re.compile(r"\b(the|with|not|segment's|threshold|flagged|estimate|occluded|abnormal|Severe|Mild|runs?|shown)\b")
FRENCH = re.compile(r"\b(seuil|signalé|estimation|sévère|prédite?|coronaire droite|IVA|tronc commun|injections?|Lecture)\b", re.I)


def _full_result() -> dict:
    """Every block of the report: occlusion, possible lesion, lesion tags, stent, FFR/iFR, crops, dominance."""
    preds = _result(prob={"mid_lad": 0.9, "prox_rca": 0.6}, severity={"mid_lad": 85.0, "prox_rca": 35.0})
    preds["lad_physiology"].update({"ffr_abnormal": True, "ifr_abnormal": True, "region": ["prox_lad", "mid_lad"],
                                    "region_label": "proximal and mid LAD"})
    preds.pop("final_reading")
    for g in ("mid_lad", "prox_rca"):
        preds["segments"][g].update({"calcif": True, "thrombus": True, "possible_stent": True})
    preds["explainability"] = [{"segment": "mid_lad", "has_crop": False},
                               {"segment": "prox_rca", "has_crop": True, "frame": 3, "bag_attention": 0.4, "video": 0,
                                "series_number": 7, "view_label": "Right Coronary", "opposite_side_attention": 0.6}]
    type(SERVICE).add_final_reading(preds, enabled=True)
    return preds


def _text(html: str) -> str:
    """What a reader can see or hover, without the style sheet."""
    html = re.sub(r"<style>.*?</style>", "", html, flags=re.S)
    attributes = " ".join(re.findall(r'(?:title|alt|aria-label)="([^"]*)"', html))
    return unescape(re.sub(r"<[^>]+>", " ", html) + " " + attributes)


def _post(client, result, query=""):  # noqa: F811
    response = client.post(f"/inference/render-report{query}", json={"result": {"predictions": result}})
    assert response.status_code == 200, response.text
    return base64.b64decode(response.json()["data"]["htmlBase64"]).decode("utf-8")


def test_the_french_report_has_no_english_and_the_english_one_no_french():
    preds = _full_result()
    french, english = _text(SERVICE.report_html(preds, "fr")), _text(SERVICE.report_html(preds, "en"))
    assert ENGLISH.findall(french) == []
    assert FRENCH.findall(english) == []
    for phrase in ("Lecture finale", "IVA moyenne", "Région FFR/iFR", "Stent possible", "Série 7 · Coronaire droite",
                   "60\u00a0% de l'attention porte", "Seuils", "Recherche uniquement"):
        assert phrase in french, phrase
    assert "Final reading" in english and "Series 7 · Right Coronary" in english


def test_the_page_says_its_language():
    preds = _full_result()
    assert '<html lang="fr">' in SERVICE.report_html(preds, "fr") and '<html lang="en">' in SERVICE.report_html(preds, "en")


@pytest.mark.parametrize("query", ["", "?language=", "?language=es", "?language=%3Cscript%3E", "?other=fr"])
def test_without_a_known_language_the_report_is_the_one_in_both_languages(client, query):  # noqa: F811
    preds = json.loads(json.dumps(_result()))
    assert _post(client, preds, query) == SERVICE.report_html(preds)
    assert "Final reading · Lecture finale" in SERVICE.report_html(preds)


@pytest.mark.parametrize("query, lang", [("?language=fr", "fr"), ("?language=fr-CA", "fr"), ("?language=EN_us", "en")])
def test_the_endpoint_draws_the_language_asked_for(client, query, lang):  # noqa: F811
    preds = json.loads(json.dumps(_result()))
    assert _post(client, preds, query) == SERVICE.report_html(preds, lang) != SERVICE.report_html(preds)


def test_the_no_video_page_follows_the_language():
    assert "Aucune vidéo" in SERVICE.report_html(None, "fr") and "No video" in SERVICE.report_html(None)


FIXTURES = Path(__file__).parent / "fixtures"
STORED = {name: predictions_of(json.loads((FIXTURES / f"stored_{name}_response.json").read_text(encoding="utf-8")))
          for name in ("v13_1.4.1", "v15_2.1.0", "v19_2.2.3", "v19_2.2.7")}


def test_without_a_language_the_page_is_the_one_2_2_7_drew(client):  # noqa: F811
    """Both files were written by the 2.2.7 code, before the report had a language."""
    page = (FIXTURES / "stored_v19_2.2.7_report.html").read_text(encoding="utf-8").rstrip("\n")
    assert SERVICE.report_html(STORED["v19_2.2.7"]) == page == _post(client, STORED["v19_2.2.7"], "?language=es")
    assert SERVICE.report_html(STORED["v19_2.2.7"], "fr") != page


@pytest.mark.parametrize("name", ["v13_1.4.1", "v15_2.1.0", "v19_2.2.3"])
@pytest.mark.parametrize("lang", ["en", "fr"])
def test_a_result_older_than_2_2_4_keeps_its_page_in_every_language(name, lang):
    page = (FIXTURES / f"stored_{name}_report.html").read_text(encoding="utf-8").rstrip("\n")
    assert SERVICE.report_html(STORED[name], lang) == page
    assert "Modèle de recherche, ne pas utiliser" not in page


def test_the_french_page_says_cto_and_never_otc():
    preds = _full_result()
    preds["segments"]["mid_lad"]["cto"] = True
    french = _text(SERVICE.report_html(preds, "fr"))
    assert "CTO" in french and "OTC" not in french and "de thrombus et de CTO manquent" in french
    assert "d'OTC" in SERVICE.recommendations(preds)["fr"]  # the stored text is not changed
