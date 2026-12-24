"""The conclusion names only the sources that contributed to it (0.1.11), and /inference/render-report draws the
results stored by earlier versions as before. Invented values only (no PHI)."""
import asyncio
import base64
import copy
import hashlib
import json
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
STORED = json.loads((ROOT / "tests/fixtures/stored_reports_0.1.10.json").read_text(encoding="utf-8"))
AI_ONLY = {"en": "No significant abnormality detected (AI only)", "fr": "Aucune anomalie significative détectée (IA seule)"}
BOTH = {"en": "No significant abnormality detected (measured + AI)",
        "fr": "Aucune anomalie significative détectée (mesures + IA)"}


def _case(name):
    return copy.deepcopy(next(case for case in STORED if case["name"] == name)["payload"])


def _drawn(payload):
    import main
    return main._render_stored_result(payload)


@pytest.mark.parametrize("case", STORED, ids=[c["name"] for c in STORED])
def test_a_result_stored_by_an_earlier_version_is_drawn_byte_for_byte_as_before(case):
    assert _drawn(copy.deepcopy(case["payload"])) == case["html"]


def _predict(monkeypatch, predictions, measured=None, sex=None):
    """The JSON and HTML answers of one prediction, without the network."""
    from logic import CustomPredictionService
    service = CustomPredictionService.__new__(CustomPredictionService)
    monkeypatch.setattr(service, "_guarded_inference", lambda request: copy.deepcopy(predictions), raising=False)
    monkeypatch.setattr(service, "_request_measured", lambda: measured, raising=False)
    service._request_sex = sex
    data = asyncio.run(service._handle_json_output(None))
    page = asyncio.run(service._handle_html_output(None))["htmlBase64"]
    return json.loads(json.dumps(data)), base64.b64decode(page).decode("utf-8")


@pytest.mark.parametrize("name,text", [
    ("normal, no measurement", AI_ONLY),
    ("normal, SR without a value", AI_ONLY),
    ("normal, a measured value without a cut-off", AI_ONLY),
    ("normal, measured values that have a cut-off", BOTH),
])
def test_a_new_result_says_the_same_in_json_html_and_the_redrawn_report(monkeypatch, name, text):
    from utils import echo_report
    payload = _case(name)
    data, page = _predict(monkeypatch, payload["result"]["predictions"], payload.get("measured"), payload.get("sex"))
    report = data["structuredReport"]
    assert report["noAbnormalityText"] == text
    for lang in ("en", "fr"):
        assert echo_report.conclusion_lines(report, lang) == [text[lang]]
        assert f"<li>{text[lang]}</li>" in page
    assert _drawn({**payload, "result": data}) == page


def test_an_ai_finding_without_a_measurement_mentions_none(monkeypatch):
    data, page = _predict(monkeypatch, _case("AI finding, no measurement")["result"]["predictions"])
    assert [i["line"]["fr"] for i in data["structuredReport"]["conclusion"]] == [
        "Ventricule droit — Dysfonction systolique VD (estimation IA, 90 %, seuil 10 %)"]
    conclusion = page[page.index('id="conclusion"'):]
    assert "mesur" not in conclusion.lower() and "measure" not in conclusion.lower()


def test_a_new_result_drawn_without_its_measurements_does_not_claim_them(monkeypatch):
    """api-pacs sends the stored result only, without the SR values the prediction had."""
    payload = _case("normal, measured values that have a cut-off")
    data, _ = _predict(monkeypatch, payload["result"]["predictions"], payload["measured"], "M")
    page = _drawn({"result": data})
    assert AI_ONLY["fr"] in page and BOTH["fr"] not in page


def test_the_shared_report_files_are_those_of_panecho():
    other = ROOT.parent / "PanEcho"
    if not other.is_dir():
        pytest.skip("the PanEcho sources are not in this image")
    for name in ("utils/echo_report.py", "utils/html_parser.py", "data/echo_report_thresholds.json"):
        digests = {hashlib.sha256((root / name).read_bytes()).hexdigest() for root in (ROOT, other)}
        assert len(digests) == 1, name


def test_the_text_changes_so_no_earlier_release_vouches_for_this_one():
    info = json.loads((ROOT / "data/model_info.json").read_text(encoding="utf-8"))
    assert "sameOutputsAs" not in info["provenance"]
