"""The conclusion names only the sources that contributed to it (1.3.1). Invented values only (no PHI)."""

import html as html_lib
import json
import re
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))
sys.path.insert(0, str(ROOT / "tests"))

from test_echo_report import binary_probabilities, m, measured_result, panecho_result  # noqa: E402
from utils import echo_report as er  # noqa: E402
from utils.echo_sr import build_result_from_datasets  # noqa: E402
from utils.html_parser import HTMLParser  # noqa: E402

BOTH = {"en": "No significant abnormality detected (measured + AI)",
        "fr": "Aucune anomalie significative détectée (mesures + IA)"}
AI_ONLY = {"en": "No significant abnormality detected (AI only)",
           "fr": "Aucune anomalie significative détectée (IA seule)"}
MEASURED_ONLY = {"en": "No significant abnormality detected (measured)",
                 "fr": "Aucune anomalie significative détectée (mesures)"}


def _sr(*rows, summary=None):
    tapse = next((row["value"] for row in rows if "TAPSE" in row["measurement"]), None)
    summary = summary or ({"tapse": {"value": tapse, "unit": "cm"}} if tapse else None)
    return {"schema": "echo-sr-measurements/1", "measurements": list(rows), "summary": summary or {}, "asGrading": None}


TAPSE = m("Tricuspid Valve", "Tricuspid Annular Plane Systolic Excursion (TAPSE)", 2.2, "cm")
LVOT = m("Left Ventricle Outflow Tract", "Cardiovascular Orifice Diameter", 2.1, "cm")  # shown, no cut-off
AGE = m("Unspecified", "Subject Age", 70.0, "a")  # patient data: not shown
NO_VALUE = m("Left Ventricle", "Left Ventricular Ejection Fraction", None, "%")


def _surfaces(report):
    """The conclusion on every surface: JSON text, compact lines, HTML report."""
    html = HTMLParser.generate_detection_results({"report": report})
    conclusion = html[html.index('id="conclusion"'):]
    for lang in ("en", "fr"):
        lines = er.conclusion_lines(report, lang)
        assert all(f"<li>{html_lib.escape(line)}</li>" in conclusion for line in lines)
        if report["noAbnormality"]:
            assert lines == [report["noAbnormalityText"][lang]]
    return html, conclusion


@pytest.mark.parametrize("measured,text,sources,has_measured", [
    (None, AI_ONLY, (False, True), False),
    (_sr(), AI_ONLY, (False, True), False),
    (_sr(AGE), AI_ONLY, (False, True), False),
    (_sr(LVOT), AI_ONLY, (False, True), True),
    (_sr(TAPSE), BOTH, (True, True), True),
    (measured_result(), BOTH, (True, True), True),
], ids=["no SR", "SR without a measurement", "patient data only", "a value without a cut-off",
        "one graded value", "complete SR"])
def test_a_normal_conclusion_names_only_the_sources_that_contributed(measured, text, sources, has_measured):
    report = er.build_report("PanEcho", panecho_result(), measured, "male")
    assert report["conclusion"] == [] and report["noAbnormality"] is True
    assert report["noAbnormalityText"] == text
    assert report["conclusionSources"] == {"measured": sources[0], "ai": sources[1]}
    assert report["hasMeasured"] is has_measured
    html, conclusion = _surfaces(report)
    assert ("Measured values come from" in html) is has_measured
    if text is AI_ONLY:
        assert "mesure" not in conclusion.lower() and "measure" not in conclusion.lower()


def test_measured_values_alone_are_named_alone():
    report = er.build_report(None, None, _sr(TAPSE), "male")
    assert report["noAbnormalityText"] == MEASURED_ONLY
    _surfaces(report)


@pytest.mark.parametrize("measured", [None, _sr(), _sr(LVOT)])
def test_nothing_evaluated_is_not_assessed(measured):
    report = er.build_report("PanEcho", {}, measured, None)
    assert report["noAbnormality"] is False and report["conclusionSources"] == {"measured": False, "ai": False}
    assert er.assessed(report) is False and er.NOT_ASSESSED == er.load_config()["strings"]["notAssessed"]
    assert report["noAbnormalityText"] == {"en": "Not assessed: this report could not interpret any result",
                                           "fr": "Non évalué : ce rapport n'a pu interpréter aucun résultat"}
    _surfaces(report)


def test_an_sr_document_without_a_value_is_ai_only():
    pydicom = pytest.importorskip("pydicom")
    ds = pydicom.dataset.Dataset()
    ds.Modality = "SR"
    template = pydicom.dataset.Dataset()
    template.TemplateIdentifier = "5200"
    ds.ContentTemplateSequence = [template]
    measured = build_result_from_datasets([ds])
    assert measured is not None and measured["measurements"] == []
    assert er.build_report("PanEcho", panecho_result(), measured, None)["noAbnormalityText"] == AI_ONLY


@pytest.mark.parametrize("measured", [None, _sr(), _sr(LVOT)])
def test_an_ai_finding_without_a_graded_measurement_never_mentions_one(measured):
    report = er.build_report("PanEcho", panecho_result(**{"LV wall motion abnormalities": "Present"}), measured, None)
    _, conclusion = _surfaces(report)
    assert er.conclusion_lines(report, "en") == ["Left ventricle — Regional wall motion abnormality (AI estimate, 100 %)"]
    assert er.conclusion_lines(report, "fr") == [
        "Ventricule gauche — Anomalie de la cinétique segmentaire (estimation IA, 100 %)"]
    assert "mesuré" not in conclusion and "measured" not in conclusion
    assert report["noAbnormalityText"] is None  # no "no abnormality" beside a finding
    assert all(section["notes"] == [] for section in report["sections"])


def test_each_line_names_its_own_source_when_they_differ_by_structure():
    result = panecho_result(**{"LV wall motion abnormalities": "Present"})
    low = dict(TAPSE, value=1.4)
    report = er.build_report("PanEcho", result, _sr(low, LVOT), "male")
    _surfaces(report)
    assert [(i["structure"], i["source"]) for i in report["conclusion"]] == [("lv", "ai"), ("rv", "measured")]
    left, right = er.conclusion_lines(report, "fr")
    assert "(estimation IA, 100 %)" in left and "mesuré" not in left
    assert "(mesuré: TAPSE 1,4 cm)" in right
    assert report["conclusionSources"] == {"measured": True, "ai": True}


SKIPPED = {"predictions": {"skipReason": "NO_VIDEO_CLIPS"}}


@pytest.mark.parametrize("measured,en,fr", [
    (None, "Not assessed: the AI model did not run (no usable video clips) and the study has no measured values",
     "Non évalué : le modèle IA n'a pas été exécuté (aucun clip vidéo utilisable) et l'étude n'a pas de valeurs mesurées"),
    (_sr(NO_VALUE),  # the SR reader never writes an entry without a value
     "Not assessed: the AI model did not run (no usable video clips) and the measured values of the study were not read",
     "Non évalué : le modèle IA n'a pas été exécuté (aucun clip vidéo utilisable) et les valeurs mesurées de l'étude n'ont pas été lues"),
    (_sr(LVOT), "Not assessed: the AI model did not run (no usable video clips) and no measured value was graded in this report",
     "Non évalué : le modèle IA n'a pas été exécuté (aucun clip vidéo utilisable) et aucune valeur mesurée n'a été classée dans ce rapport"),
    (_sr(TAPSE), "No significant abnormality in the measured values; the AI model did not run (no usable video clips)",
     "Aucune anomalie significative dans les valeurs mesurées ; le modèle IA n'a pas été exécuté (aucun clip vidéo utilisable)"),
])
def test_a_model_that_did_not_run_says_normal_only_from_graded_values(measured, en, fr):
    report = er.build_report("EchoAlign", SKIPPED, measured, None)
    assert report["noAbnormality"] is False
    assert report["conclusionSources"]["ai"] is False
    assert (er.conclusion_lines(report, "en"), er.conclusion_lines(report, "fr")) == ([en], [fr])


STORED = json.loads((ROOT / "tests" / "fixtures" / "stored_reports_1.3.0.json").read_text(encoding="utf-8"))


@pytest.mark.parametrize("case", STORED, ids=[c["name"] for c in STORED])
def test_a_report_stored_by_1_3_0_is_drawn_as_before(case):
    drawn = HTMLParser.generate_detection_results({"report": case["structuredReport"], "modelLabel": "PanEcho"})
    assert drawn == case["html"]


def test_an_earlier_panecho_report_is_never_built_again_with_the_numbers_of_today():
    """Up to 1.3.1 the percentage of a graded line was another one: old version, new number would be a hybrid."""
    with pytest.raises(ValueError):
        er.build_report("PanEcho", STORED[0]["result"], None, None, earlier_wording=True)


def test_findings_and_values_are_those_of_1_3_0():
    """Only the sentence, its sources, hasMeasured, the thresholds version and, since 1.3.2, the percentage of a graded
    line may differ."""
    wording = {"noAbnormalityText", "conclusionSources", "thresholdsVersion", "hasMeasured", "conclusion"}
    changed = set()
    for case in STORED:
        old = case["structuredReport"]
        # The file has one of the yes/no probabilities; the model stores all of them.
        yes_no = {**binary_probabilities(json.loads(case["result"]["diagnosis"])), **case["result"]["binaryProbabilities"]}
        result = {**case["result"], "binaryProbabilities": yes_no}
        new = json.loads(json.dumps(er.build_report("PanEcho", result, case["measured"], case["sex"])))
        for key in set(new) | set(old):
            assert key in wording or new[key] == old[key], (case["name"], key)
        if new["hasMeasured"] is not old["hasMeasured"]:
            changed.add((case["name"], "hasMeasured"))
        assert len(new["conclusion"]) == len(old["conclusion"])
        for a, b in zip(old["conclusion"], new["conclusion"]):
            if a != b:
                changed.add((case["name"], a["line"]["en"], b["line"]["en"]))
    line = "Left ventricle — Moderate or severe LV dilation (AI estimate, {} %)"
    motion = "Left ventricle — Regional wall motion abnormality (AI estimate{})"  # its probability is added above
    assert changed == {("normal, patient data only", "hasMeasured"),
                       ("graded AI finding, no measurement", line.format(73), line.format(38)),
                       ("AI finding, no measurement", motion.format(""), motion.format(", 100 %"))}


def test_the_version_is_the_same_in_the_manifest_and_the_facts():
    info = json.loads((ROOT / "data/model_info.json").read_text(encoding="utf-8"))
    facts = json.loads((ROOT / "data/model_facts.json").read_text(encoding="utf-8"))
    assert "sameOutputsAs" not in info["provenance"]
    for lang in ("en", "fr"):
        assert facts[lang]["Summary"]["Version"] == info["version"] and info["version"] in facts[lang]["Changelogs"]


def test_the_facts_name_the_thresholds_file_that_is_shipped():
    """A new thresholds file is stored in every result, so it comes with a new model version and its own changelog."""
    shipped = json.loads((ROOT / "data/echo_report_thresholds.json").read_text(encoding="utf-8"))["version"]
    version = json.loads((ROOT / "data/model_info.json").read_text(encoding="utf-8"))["version"]
    facts = json.loads((ROOT / "data/model_facts.json").read_text(encoding="utf-8"))
    for lang in ("en", "fr"):
        changelogs = facts[lang]["Changelogs"]
        assert re.findall(r"20\d\d-\d\d-\d\d\.\d+", changelogs[version]) == [shipped], lang
        # No earlier release named it: a version is one build with one thresholds file.
        assert [v for v, text in changelogs.items() if shipped in text] == [version], lang
    assert f"version **{shipped}**" in (ROOT / "README.md").read_text(encoding="utf-8")
