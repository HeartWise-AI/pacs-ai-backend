"""1.1.4: the HTML report is a structured echo report; the SR sent with the request supplies the
measured values; outputs stay identical. Synthetic data only (no PHI)."""

import json
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

logic = pytest.importorskip("logic")
torch = pytest.importorskip("torch")
pydicom = pytest.importorskip("pydicom")
from pydicom.dataset import Dataset  # noqa: E402

from utils import echo_report as er  # noqa: E402
from utils.echo_sr import build_result_from_datasets, tags_from_dataset  # noqa: E402
from utils.html_parser import HTMLParser  # noqa: E402

sys.path.insert(0, str(ROOT / "tests"))
from test_echo_report import measured_result, panecho_result  # noqa: E402


@pytest.fixture(autouse=True)
def _model_dir(monkeypatch):
    monkeypatch.chdir(ROOT)


def _code(value, scheme, meaning):
    item = Dataset()
    item.CodeValue, item.CodingSchemeDesignator, item.CodeMeaning = value, scheme, meaning
    return [item]


def _num(meaning, value, unit, modifiers=()):
    item = Dataset()
    item.ValueType = "NUM"
    item.ConceptNameCodeSequence = _code("X" + meaning[:6], "99TEST", meaning)
    measured = Dataset()
    measured.NumericValue = str(value)
    measured.MeasurementUnitsCodeSequence = _code(unit, "UCUM", unit)
    item.MeasuredValueSequence = [measured]
    item.ContentSequence = list(modifiers)
    return item


def _modifier(name_code, name, value):
    item = Dataset()
    item.ValueType = "CODE"
    item.ConceptNameCodeSequence = _code(name_code, "SRT", name)
    item.ConceptCodeSequence = _code("V", "SRT", value)
    return item


def _container(site, children):
    item = Dataset()
    item.ValueType = "CONTAINER"
    item.ConceptNameCodeSequence = _code("121070", "DCM", "Findings")
    item.ContentSequence = [_modifier("G-C0E3", "Finding Site", site)] + children
    return item


def sr_dataset():
    ds = Dataset()
    ds.Modality = "SR"
    template = Dataset()
    template.TemplateIdentifier = "5200"
    ds.ContentTemplateSequence = [template]
    ds.ConceptNameCodeSequence = _code("125200", "DCM", "Adult Echocardiography Procedure Report")
    ds.ContentSequence = [
        _container("Aortic Valve", [
            _num("Peak Velocity", 4.8, "m/s", [_modifier("G-0373", "Image Mode", "Doppler Continuous Wave")]),
            _num("Mean Gradient", 57, "mm[Hg]", [_modifier("G-0373", "Image Mode", "Doppler Continuous Wave")]),
        ]),
        _container("Left Ventricle", [
            _num("Left Ventricular Ejection Fraction", 35, "%", [_modifier("G-C036", "Measurement Method", "Method of Disks, Biplane")]),
        ]),
        _container("Tricuspid Valve", [_num("Tricuspid Annular Plane Systolic Excursion (TAPSE)", 14, "mm")]),
    ]
    return ds


def test_sr_dataset_becomes_an_echo_sr_result_with_grading():
    ds = sr_dataset()
    tags = tags_from_dataset(ds)
    assert tags["ContentSequence"][0]["ValueType"] == "CONTAINER"
    result = build_result_from_datasets([ds])
    assert result["schema"] == "echo-sr-measurements/1"
    assert result["asGrading"]["grade"] == "severe"
    assert result["summary"]["tapse"]["value"] == 1.4  # mm → cm
    assert build_result_from_datasets([Dataset()]) is None


def test_html_report_is_structured_with_the_conclusion_last():
    report = er.build_report("PanEcho", panecho_result(), measured_result(lvef=35.0, avVmax=4.8, avMg=57.0), "male")
    html = HTMLParser.generate_detection_results({"report": report})
    positions = [html.index(f'id="section-{sid}"') for sid in ("lv", "rv", "atria", "av", "mv", "tv", "aorta")]
    assert positions == sorted(positions)
    assert html.index('id="conclusion"') > positions[-1]
    av = html[html.index('id="section-av"'):html.index('id="section-mv"')]
    assert av.index("Severe AS (measured)") < av.index("AI aortic stenosis screening")
    conclusion = html[html.index('id="conclusion"'):]
    assert "Conclusion / Résultats pertinents" in conclusion
    assert "Left ventricle — Moderately reduced LVEF (measured: LVEF 35 %" in conclusion
    assert "Aortic valve — Severe aortic stenosis (measured: Vmax 4.80 m/s, MG 57 mmHg, AVA 0.56 cm²)" in conclusion
    # The 1.1.3 standalone blocks are gone.
    assert "Aortic stenosis screening (AI)" not in html
    assert "Urgent Abnormalities Detected" not in html and "Summary Statistics" not in html
    # Measured before AI estimates inside a section.
    lv = html[html.index('id="section-lv"'):html.index('id="section-rv"')]
    assert lv.index("Measured (SR)") < lv.index("AI estimate")


def test_html_report_without_measured_values_says_so_and_still_concludes():
    html = HTMLParser.generate_detection_results({"report": er.build_report("PanEcho", panecho_result(), None, None)})
    assert "No echo SR measurements were available" in html
    assert "No significant abnormality detected (AI only)" in html
    assert "Aucune anomalie significative détectée (IA seule)" in html


NUMBERS = {"EF": 61.0, "LVOTDiam": 2.0, "LVEDV": 100.0, "LVESV": 40.0, "LVSV": 65.0, "E|EAvg": 7.0, "RVSP": 25.0, "TAPSE": 2.2, "RVSVel": 12.0,
           "LAVol": 40.0, "GLS": 20.0, "TVPkGrad": 20.0, "AVPkVel(m|s)": 1.3, "LVPWd": 0.9, "IVSd": 0.9}


def _every_head(**changed):
    """The output of every head of the model for an invented normal exam: the model always returns all of them."""
    heads = {}
    for name, spec in json.loads((ROOT / "models" / "output_class_mapping.json").read_text(encoding="utf-8")).items():
        classes = {label: index for label, index in spec.items() if isinstance(index, int) and label != "regression"}
        normal = next((i for label, i in classes.items() if label.startswith(("Normal", "None", "none", "0.0"))), None)
        if "regression" in spec:
            heads[name] = torch.tensor([[NUMBERS.get(name, 3.0)]])
        elif len(classes) == 2:  # P(class of index 1)
            heads[name] = torch.tensor([[0.001 if normal == 0 else 0.999]])
        else:
            heads[name] = torch.tensor([[0.98 if i == normal else 0.01 for i in range(3)]])
    return {**heads, **changed}


def _heads():
    return {
        "AVStenosis": torch.tensor([[0.37, 0.43, 0.20]]),
        "AVPkVel(m|s)": torch.tensor([[2.4]]),
        "EF": torch.tensor([[35.0]]),
        "LVWallThickness-increased-any": torch.tensor([[0.2]]),  # P(Normal) 0.2 → called Increased
        "pericardial-effusion": torch.tensor([[0.9]]),
        "AVRegurg": torch.tensor([[0.1, 0.1, 0.8]]),
    }


def test_json_output_adds_binary_probabilities_and_the_structured_report_only(monkeypatch):
    svc = logic.CustomPredictionService.__new__(logic.CustomPredictionService)
    heads = _heads()
    diagnosis, predictions = svc.postprocess_predictions(heads)
    binary = svc.binary_probabilities(heads)
    assert binary == {"Any level of LV hypertrophy (increased wall thickness)": pytest.approx(0.2),
                      "Pericardial effusion": pytest.approx(0.9)}
    # Diagnosis and predictions are what 1.1.3 returned: binary heads are still labels only.
    assert diagnosis["Any level of LV hypertrophy (increased wall thickness)"] == "Increased"
    assert "Any level of LV hypertrophy (increased wall thickness)" not in predictions
    svc._request_sr_datasets = [sr_dataset()]
    svc._request_sex = "male"
    report = svc.structured_report(diagnosis, predictions, binary)
    lines = er.conclusion_lines(report, "en")
    assert lines[0].startswith("Left ventricle — Moderately reduced LVEF (measured: LVEF 35 %")
    assert any(line.startswith("Aortic valve — Severe aortic stenosis (measured: Vmax 4.80 m/s") for line in lines)
    assert any(line.startswith("Right ventricle — RV systolic dysfunction (TAPSE < 1.7 cm) (measured: TAPSE 1.4 cm)") for line in lines)


def test_structured_report_never_fails_the_prediction(monkeypatch):
    svc = logic.CustomPredictionService.__new__(logic.CustomPredictionService)
    monkeypatch.setattr(logic.echo_report, "build_report", lambda *a, **k: 1 / 0)
    assert svc.structured_report({}, {}, {}) is None


def _answers(monkeypatch, measured):
    """The JSON and HTML answers of one prediction with the findings of ``_heads``, without the network."""
    import asyncio
    import base64
    svc = logic.CustomPredictionService.__new__(logic.CustomPredictionService)
    heads = _every_head(**_heads())
    selection = {"status": "used", "skipReason": None}
    monkeypatch.setattr(svc, "_extract_dicoms", lambda request: [], raising=False)
    monkeypatch.setattr(svc, "_prepare_dicoms_for_inference", lambda dicoms, meta: ([], selection), raising=False)
    monkeypatch.setattr(svc, "_run_inference", lambda dicoms: heads, raising=False)
    monkeypatch.setattr(svc, "_request_measured", lambda: measured, raising=False)

    class Request:
        additionalMetadata = None

    data = asyncio.run(svc._json_output(Request()))
    page = asyncio.run(svc._html_output(Request()))["htmlBase64"]
    from utils.http_utils import JsonPredictionResponse
    return JsonPredictionResponse(**data).model_dump(), base64.b64decode(page).decode("utf-8")


def _raise(*args, **kwargs):
    raise ValueError("broken")


@pytest.mark.parametrize("broken", ["checked_page", "not_assessed"])
def test_html_mode_answers_with_a_page_when_nothing_can_be_drawn(monkeypatch, broken):
    if broken == "not_assessed":
        monkeypatch.setattr(er, "build_report", _raise)
    real = er.checked_page  # it refuses the page of a report; the page that says "not assessed" has none
    monkeypatch.setattr(er, broken, _raise if broken == "not_assessed" else lambda page, *report: _raise() if report else real(page))
    monkeypatch.setattr(logic.CustomPredictionService, "_json_output", _no_json)
    _data, page = _answers(monkeypatch, measured_result())
    assert er.NOT_ASSESSED["en"] in page and "No significant abnormality" not in page


async def _no_json(self, request):
    return {"predictions": {}, "modelRecommendations": {}}


def test_measurements_that_break_the_report_do_not_hide_an_ai_finding(monkeypatch):
    real = er.measured_findings
    monkeypatch.setattr(er, "measured_findings", lambda measured, *a: real(None, *a) if measured is None else _raise())
    data, page = _answers(monkeypatch, measured_result())
    lines = er.conclusion_lines(data["structuredReport"], "fr")
    assert any("Hypertrophie VG (estimation IA" in line for line in lines)
    assert all(__import__("html").escape(line) in page for line in lines)
    assert data["reportNotAssessed"] is None
    assert data["structuredReport"]["incompleteText"] == INCOMPLETE and INCOMPLETE["en"] in page


INCOMPLETE = {"en": "Incomplete report: the measured values of the study were not read",
              "fr": "Rapport incomplet : les valeurs mesurées de l'étude n'ont pas été lues"}
FLAGGED = [("reduced LVEF", "FEVG"), ("LV hypertrophy", "Hypertrophie VG"),
           ("Significant (moderate or severe) aortic stenosis likely", "Sténose aortique significative")]
UNNAMED = [("Left ventricular (LV) ejection fraction: 35.0 % (Moderately Abnormal)",) * 2,
           ("Any level of LV hypertrophy (increased wall thickness): Increased",) * 2,
           ("Aortic valve stenosis: Significant AS likely",) * 2]


def test_measurements_that_cannot_be_read_are_not_a_normal_exam(monkeypatch):
    """The SR of the request is damaged and the AI flags nothing."""
    monkeypatch.setattr(sys.modules[__name__], "_heads", lambda: {"EF": torch.tensor([[61.0]])})
    monkeypatch.setattr(logic, "build_result_from_datasets", _raise)
    svc = logic.CustomPredictionService.__new__(logic.CustomPredictionService)
    svc._request_sr_datasets = ["damaged"]
    data, page = _answers(monkeypatch, svc._request_measured())
    text = {"en": "Not assessed: the measured values of the study were not read",
            "fr": "Non évalué : les valeurs mesurées de l'étude n'ont pas été lues"}
    assert data["structuredReport"]["noAbnormality"] is False and data["structuredReport"]["noAbnormalityText"] == text
    assert text["en"] in page and "No significant abnormality" not in page and "Aucune anomalie" not in page


@pytest.mark.parametrize("broken,complete", [("build_conclusion", True), ("ai_findings", False), ("load_config", False)])
def test_a_report_that_fails_lists_what_the_ai_flagged(monkeypatch, broken, complete):
    monkeypatch.setattr(er, broken, _raise)
    data, page = _answers(monkeypatch, measured_result())
    assert data["structuredReport"] is None and data["reportNotAssessed"]["complete"] is complete
    assert "Not assessed: this report could not interpret any result" in page
    flagged = data["reportNotAssessed"]["aiFlagged"]
    names = UNNAMED if broken == "load_config" else FLAGGED
    assert len(flagged) == len(names)
    for en, fr in names:
        assert any(en in item["en"] for item in flagged) and any(fr in item["fr"] for item in flagged)
        assert en in page and fr in page
    assert ("may be incomplete" in page) is not complete
    assert "No significant" not in page and "Aucune anomalie" not in page


@pytest.mark.parametrize("broken", ["_extract_dicoms", "_run_inference", "postprocess_predictions", "_get_recommendations"])
def test_html_mode_answers_with_a_page_when_the_model_fails(monkeypatch, broken):
    """An error of any step is the page that says "not assessed", which the answer of the HTML mode accepts."""
    import asyncio
    import base64
    svc = logic.CustomPredictionService.__new__(logic.CustomPredictionService)
    steps = {"_extract_dicoms": lambda request: [], "_run_inference": lambda dicoms: _every_head(**_heads()), "_request_measured": lambda: None,
             "_prepare_dicoms_for_inference": lambda dicoms, meta: ([], {"status": "used", "skipReason": None}), broken: _raise}
    for name, step in steps.items():
        monkeypatch.setattr(svc, name, step, raising=False)

    class Request:
        additionalMetadata = None

    from utils.http_utils import HTMLPredictionResponse
    answer = HTMLPredictionResponse(**asyncio.run(svc._html_output(Request())))
    page = base64.b64decode(answer.htmlBase64).decode("utf-8")
    assert er.NOT_ASSESSED["en"] in page and "Non évalué" in page and "No significant" not in page
