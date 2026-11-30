"""0.1.6 structured echo report: SR sent with the request, shared engine and thresholds. Synthetic data only."""
import json

from pydicom.dataset import Dataset

from utils import echo_report
from utils.echo_sr import build_result_from_datasets


def _code(meaning):
    item = Dataset()
    item.CodeValue, item.CodingSchemeDesignator, item.CodeMeaning = "X", "99TEST", meaning
    return [item]


def _sr(tapse_mm):
    num = Dataset()
    num.ValueType = "NUM"
    num.ConceptNameCodeSequence = _code("Tricuspid Annular Plane Systolic Excursion (TAPSE)")
    value = Dataset()
    value.NumericValue = str(tapse_mm)
    unit = Dataset()
    unit.CodeValue, unit.CodingSchemeDesignator, unit.CodeMeaning = "mm", "UCUM", "mm"
    value.MeasurementUnitsCodeSequence = [unit]
    num.MeasuredValueSequence = [value]
    site = Dataset()
    site.ValueType = "CODE"
    site.ConceptNameCodeSequence = _code("Finding Site")
    site.ConceptCodeSequence = _code("Tricuspid Valve")
    container = Dataset()
    container.ValueType = "CONTAINER"
    container.ConceptNameCodeSequence = _code("Findings")
    container.ContentSequence = [site, num]
    ds = Dataset()
    ds.Modality = "SR"
    template = Dataset()
    template.TemplateIdentifier = "5200"
    ds.ContentTemplateSequence = [template]
    ds.ContentSequence = [container]
    return ds


def test_request_sr_gives_measured_values_routed_by_finding_site():
    from logic import CustomPredictionService
    measured = build_result_from_datasets([_sr(14)])
    assert measured["summary"]["tapse"]["value"] == 1.4
    heads = {"rv_systolic_dysfunction": {"type": "classification", "probability": 0.001, "threshold": 0.0043, "called": False}}
    report = CustomPredictionService.structured_report({"allHeads": heads}, measured, "M")
    rv = next(s for s in report["sections"] if s["id"] == "rv")
    assert any("TAPSE" in row["label"] for row in rv["measured"])  # Tricuspid Valve site, routed to the RV
    assert [i["line"]["en"] for i in report["conclusion"]] == [
        "Right ventricle — RV systolic dysfunction (TAPSE < 1.7 cm) (measured: TAPSE 1.4 cm)"
        " (discordant: not flagged by the AI estimate)"]


def test_no_abnormality_and_versioned_thresholds():
    report = echo_report.build_report("EchoAlign (research use only)", {"predictions": {"allHeads": {}}}, None, None)
    assert echo_report.conclusion_lines(report, "fr") == ["Aucune anomalie significative détectée (mesures + IA)"]
    cfg = json.load(open("data/echo_report_thresholds.json", encoding="utf-8"))
    assert cfg["version"] == report["thresholdsVersion"] and "ase2015" in cfg["references"]


def _rv_s_prime(measurements):
    return echo_report.measured_metrics({"measurements": measurements}).get("rvSPrime")


def test_rv_s_prime_uses_the_systolic_tissue_velocity_not_the_first_sr_entry():
    early = {"site": "Right Ventricle", "measurement": "Peak Tissue Velocity", "value": 8.0, "unit": "cm/s",
             "cardiacPhase": "Early Diastole"}
    systolic = dict(early, value=12.0, cardiacPhase="Systole")
    assert _rv_s_prime([early, systolic])["value"] == 12.0
    assert _rv_s_prime([early]) is None


def test_a_skipped_study_is_not_reported_as_normal():
    from logic import skip_result
    skipped = skip_result("TEE_NOT_SUPPORTED", "transesophageal echo (TEE) is not supported")
    report = echo_report.build_report(echo_report.MODEL_ECHOALIGN, {"predictions": skipped}, None, None)
    assert report["noAbnormality"] is False
    assert report["aiSkipped"]["code"] == "TEE_NOT_SUPPORTED"
    lines = echo_report.conclusion_lines(report, "en")
    assert lines == ["Not assessed: the AI model did not run (transesophageal echo is not supported) "
                     "and the study has no measured values"]
    assert "Aucune anomalie" not in echo_report.conclusion_lines(report, "fr")[0]


def test_json_response_keeps_the_structured_report():
    from utils.http_utils import JsonPredictionResponse
    body = JsonPredictionResponse(predictions={}, diagnosis="x", structuredReport={"schema": "s"},
                                  modelRecommendations=None).model_dump()
    assert body["structuredReport"] == {"schema": "s"}


def test_echoalign_bicuspid_still_uses_the_released_call():
    rule = next(r for r in echo_report.load_config()["aiRules"]["EchoAlign"] if r["key"] == "bicuspid_av")
    assert "minProbability" not in rule
    def bav(p, called):
        heads = {"bicuspid_av": {"type": "classification", "probability": p, "threshold": 0.0349, "called": called}}
        report = echo_report.build_report(echo_report.MODEL_ECHOALIGN, {"predictions": {"allHeads": heads}}, None, None)
        return [c for c in report["conclusion"] if c["concept"] == "bicuspid"]
    assert len(bav(0.04, True)) == 1 and "threshold 3 %" in bav(0.04, True)[0]["line"]["en"]
    assert bav(0.03, False) == []
