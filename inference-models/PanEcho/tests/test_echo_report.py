"""1.1.4 structured echo report: SR routing by Finding Site, guideline grading, AI findings and the
conclusion (positive only, by structure, measured over AI). Synthetic data only (no PHI)."""

import copy
import json
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

from invented_heads import every_head  # noqa: E402
from utils import echo_report as er  # noqa: E402

CFG = er.load_config(str(ROOT / "data" / "echo_report_thresholds.json"))


def m(site, measurement, value, unit, **extra):
    return {"site": site, "measurement": measurement, "value": value, "unit": unit, **extra}


def measured_result(**overrides):
    """An echo-sr-measurements/1 result: normal values unless overridden."""
    values = {
        "lvef": 62.0, "lvidd": 4.8, "ivsd": 0.9, "lvpwd": 0.9, "eOverEPrime": 8.0, "tapse": 2.2,
        "rvSPrime": 12.0, "laVolume": 50.0, "bsa": 20000.0, "trPeakGradient": 25.0, "avVmax": 1.3,
        "avMg": 4.0, "ascending": 3.3,
    }
    values.update(overrides)
    measurements = [
        m("Patient", "Body Surface Area", values["bsa"], "cm2"),
        m("Left Ventricle", "Left Ventricle Internal End Diastolic Dimension", values["lvidd"], "cm"),
        m("Left Ventricle", "Interventricular Septum Diastolic Thickness", values["ivsd"], "cm"),
        m("Left Ventricle", "Left Ventricle Posterior Wall Diastolic Thickness", values["lvpwd"], "cm"),
        m("Left Ventricle", "Left Ventricular Ejection Fraction", values["lvef"], "%", method="Method of Disks, Biplane"),
        m("Mitral Valve", "Mitral Valve E-Wave Peak Velocity", 0.8, "m/s"),
        m("Mitral Valve", "Mitral Valve E to A Ratio", 1.1, ""),
        m("Mitral Valve", "E Velocity to Average Annulus E Velocity", values["eOverEPrime"], ""),
        m("Medial Mitral Annulus", "Peak Tissue Velocity", 9.0, "cm/s"),
        m("Mitral Valve", "Mean Gradient", 2.0, "mmHg"),
        m("Left Ventricle Outflow Tract", "Cardiovascular Orifice Diameter", 2.1, "cm"),
        m("Tricuspid Valve", "Tricuspid Annular Plane Systolic Excursion (TAPSE)", values["tapse"], "cm"),
        m("Right Ventricle", "Peak Tissue Velocity", values["rvSPrime"], "cm/s"),
        m("Left Atrium", "Left Atrium Systolic Volume", values["laVolume"], "ml", method="Method of Disks, Biplane"),
        m("Tricuspid Valve", "Peak Gradient", values["trPeakGradient"], "mmHg", flowDirection="Regurgitant Flow"),
        m("Aortic Valve", "Peak Velocity", values["avVmax"], "m/s", mode="Doppler Continuous Wave"),
        m("Pulmonic Valve", "Peak Gradient", 4.0, "mmHg"),
        m("Aorta", "Ascending Aortic Diameter", values["ascending"], "cm"),
        m("Unspecified", "Subject Age", 70.0, "a"),
    ]
    summary = {
        "lvef": {"value": values["lvef"], "unit": "%", "method": "Method of Disks, Biplane"},
        "eOverEPrime": {"value": values["eOverEPrime"], "unit": ""},
        "tapse": {"value": values["tapse"], "unit": "cm"},
        "trPeakGradient": {"value": values["trPeakGradient"], "unit": "mmHg"},
        "avVmax": {"value": values["avVmax"], "unit": "m/s"},
        "avMeanGradient": {"value": values["avMg"], "unit": "mmHg"},
    }
    grade = "severe" if values["avVmax"] >= 4 or values["avMg"] >= 40 else "none"
    grading = {"grade": grade, "label": "Severe AS (measured)" if grade == "severe" else "No AS by Doppler (measured)",
               "labelFr": "Sténose aortique sévère (mesurée)" if grade == "severe" else "Pas de sténose aortique au Doppler (mesuré)",
               "basis": [f"AV Vmax {values['avVmax']:.2f} m/s"]}
    if grade == "severe":
        summary["ava"] = {"value": 0.56, "unit": "cm2"}
    return {"schema": "echo-sr-measurements/1", "measurements": measurements, "summary": summary, "asGrading": grading}


def binary_probabilities(diagnosis):
    """P(class of index 1) of every yes/no output, as each label has it: every release since 1.1.4 stores all of them."""
    return {rule["key"]: 0.999 if diagnosis[rule["key"]] == rule["labels"][1] else 0.1
            for rule in CFG["aiRules"]["PanEcho"] if rule["kind"] == "binary"}


def panecho_result(**diag_overrides):
    diagnosis = {
        "Pericardial effusion": "none_trace",
        "Left ventricular (LV) ejection fraction": "61.0 % (Normal)",
        "LV size": "Normal",
        "Any level of LV hypertrophy (increased wall thickness)": "Normal",
        "Moderate or greater LV hypertrophy (increased wall thickness)": "Normal or mildly increased",
        "LV systolic function": "Normal|Hyperdynamic",
        "LV wall motion abnormalities": "None",
        "LV diastolic function": "Normal",
        "E/e' ratio": "7.8 ratio (Normal)",
        "RV size": "Normal",
        "RV systolic function": "Normal",
        "Tricuspid annular plane systolic excursion": "2.3 cm (Normal)",
        "Left atrial (LA) size": "Normal",
        "Right atrial (RA) size": "Normal",
        "Bicuspid aortic valve": "Normal",
        "Aortic valve stenosis": "No significant AS suspected (MHI-calibrated screening, not a diagnosis): P(severe AS) 0.01, P(any AS) 0.04",
        "Aortic valve regurgitation": "None|Trace",
        "Elevated LV outflow tract pressure": "0.0",
        "Mitral valve stenosis": "None",
        "Mitral valve regurgitation": "None|Trace",
        "Tricuspid valve regurgitation": "None|Trace",
        "Tricuspid valve peak gradient": "21.9 mmHg (Normal)",
        "Elevated RA pressure": "0.0",
        "Transverse aortic root diameter": "3.5 cm (Normal)",
    }
    diagnosis.update(diag_overrides)
    predictions = {
        "Left ventricular (LV) ejection fraction": 61.0,
        "LV size": [0.01, 0.0, 0.99],
        "LV systolic function": [0.01, 0.0, 0.99],
        "LV diastolic function": [0.3, 0.0, 0.7],
        "E/e' ratio": 7.8,
        "RV size": [0.0, 0.0, 1.0],
        "Tricuspid annular plane systolic excursion": 2.3,
        "Left atrial (LA) size": [0.1, 0.0, 0.9],
        "Aortic valve stenosis": [0.03, 0.96, 0.01],
        "Aortic valve peak velocity": 1.4,
        "Aortic valve peak velocity (uncorrected)": 1.6,
        "Aortic valve regurgitation": [0.1, 0.0, 0.9],
        "Mitral valve regurgitation": [0.1, 0.0, 0.9],
        "Tricuspid valve regurgitation": [0.1, 0.0, 0.9],
        "Tricuspid valve peak gradient": 21.9,
        "Transverse aortic root diameter": 3.5,
    }
    return {"diagnosis": json.dumps(diagnosis), "predictions": predictions,
            "binaryProbabilities": binary_probabilities(diagnosis),
            "asScreening": {"pAny": 0.04, "pSevere": 0.01, "calibrated": {"label": "No significant AS suspected"}}}


# ----------------------------------------------------------------- SR routing by Finding Site

@pytest.mark.parametrize("site,measurement,section", [
    ("Left Ventricle", "Left Ventricular Ejection Fraction", "lv"),
    ("Left Ventricle Outflow Tract", "Peak Velocity", "lv"),
    ("Mitral Valve", "Mitral Valve E-Wave Peak Velocity", "lv"),
    ("Mitral Valve", "Mitral Valve E to A Ratio", "lv"),
    ("Mitral Valve", "E Velocity to Average Annulus E Velocity", "lv"),
    ("Medial Mitral Annulus", "Peak Tissue Velocity", "lv"),
    ("left ventricle mid inferior segment", "Longitudinal Strain", "lv"),
    ("Mitral Valve", "Mean Gradient", "mv"),
    ("Tricuspid Valve", "Tricuspid Annular Plane Systolic Excursion (TAPSE)", "rv"),
    ("Tricuspid Valve", "Peak Gradient", "tv"),
    ("Right Ventricle", "Peak Tissue Velocity", "rv"),
    ("Basal segment of the Freewall of the Right Ventricle", "Longitudinal Strain", "rv"),
    ("Left Atrium", "Left Atrium Systolic Volume", "atria"),
    ("Vena Cava", "Inferior Vena Cava Diameter", "atria"),
    ("Aortic Valve", "Peak Velocity", "av"),
    ("Pulmonic Valve", "Peak Gradient", "pv"),
    ("Aorta", "Ascending Aortic Diameter", "aorta"),
    ("Descending Aorta", "Peak Velocity", "aorta"),
    ("Vena Contracta", "Diameter", "other"),
    ("Unspecified", "LV Wall Motion Score Index", "lv"),
    ("Patient", "Body Surface Area", None),
    ("Unspecified", "Subject Age", None),
])
def test_sr_measurement_is_routed_by_finding_site(site, measurement, section):
    assert er.route_sr_measurement({"site": site, "measurement": measurement}, CFG) == section


# ----------------------------------------------------------------- report structure

def test_sections_follow_echo_order_and_measured_comes_first():
    report = er.build_report("PanEcho", panecho_result(), measured_result(), "male", CFG)
    ids = [s["id"] for s in report["sections"]]
    order = [s["id"] for s in CFG["sections"]]
    assert ids == [i for i in order if i in ids]
    assert ids[:3] == ["lv", "rv", "atria"] and "av" in ids
    lv = report["sections"][0]
    assert any("Ejection Fraction" in row["label"] for row in lv["measured"])
    assert any(row["key"] == "Left ventricular (LV) ejection fraction" and row["band"] == 9.7 for row in lv["ai"])
    rv = next(s for s in report["sections"] if s["id"] == "rv")
    assert any("TAPSE" in row["label"] for row in rv["measured"])  # Tricuspid Valve site → RV
    atria = next(s for s in report["sections"] if s["id"] == "atria")
    assert any(row.get("derived") for row in atria["measured"])  # LAVI computed from volume and BSA


def test_aortic_valve_subsection_starts_with_the_measured_grade_and_carries_the_ai_screening():
    report = er.build_report("PanEcho", panecho_result(), measured_result(avVmax=4.8, avMg=57.0), "female", CFG)
    av = next(s for s in report["sections"] if s["id"] == "av")
    assert av["measuredGrade"]["en"] == "Severe AS (measured)"
    assert av["asScreening"]["calibratedLabel"] == "No significant AS suspected"
    assert av["asScreening"]["vmaxBand"] == 0.68 and av["asScreening"]["vmaxUncorrected"] == 1.6


def test_empty_sections_are_omitted():
    report = er.build_report("PanEcho", {"predictions": {}, "diagnosis": "{}"}, None, None, CFG)
    assert report["sections"] == []
    assert report["noAbnormality"] is False
    assert er.conclusion_lines(report, "en") == ["Not assessed: this report could not interpret any result"]


# ----------------------------------------------------------------- conclusion

def test_normal_echo_has_the_no_abnormality_line():
    report = er.build_report("PanEcho", panecho_result(), measured_result(), "male", CFG)
    assert report["conclusion"] == []
    assert er.conclusion_lines(report, "en") == ["No significant abnormality detected (measured + AI)"]
    assert er.conclusion_lines(report, "fr") == ["Aucune anomalie significative détectée (mesures + IA)"]


def test_conclusion_lists_positive_findings_only_grouped_by_structure_in_order():
    measured = measured_result(lvef=35.0, tapse=1.4, laVolume=90.0, trPeakGradient=48.0, avVmax=4.8, avMg=57.0)
    result = panecho_result(**{"Mitral valve regurgitation": "Moderate|Severe"})
    result["predictions"]["Mitral valve regurgitation"] = [0.2, 0.7, 0.1]
    report = er.build_report("PanEcho", result, measured, "male", CFG)
    lines = er.conclusion_lines(report, "en")
    structures = [item["structure"] for item in report["conclusion"]]
    assert structures == ["lv", "rv", "la", "av", "mv", "tv"]
    assert lines[0].startswith("Left ventricle — Moderately reduced LVEF (measured: LVEF 35 %")
    # The calibrated AI label says "No significant AS suspected": measured wins, discordance noted.
    assert lines[3] == ("Aortic valve — Severe aortic stenosis (measured: Vmax 4.80 m/s, MG 57 mmHg, AVA 0.56 cm²)"
                        " (discordant: not flagged by the AI estimate)")
    assert lines[4] == "Mitral valve — Moderate or severe mitral regurgitation (AI estimate, 70 %)"
    assert "Left atrium — Moderate LA enlargement (measured: LAVI 45 mL/m²" in lines[2]
    assert not any("Normal" in line for line in lines)


def test_measured_lines_come_before_ai_lines_within_a_structure():
    measured = measured_result(lvef=35.0)
    result = panecho_result(**{"LV wall motion abnormalities": "Present"})
    report = er.build_report("PanEcho", result, measured, "male", CFG)
    lv = [item for item in report["conclusion"] if item["structure"] == "lv"]
    assert [item["source"] for item in lv] == ["measured", "ai"]
    assert lv[1]["text"]["en"] == "Regional wall motion abnormality (AI estimate, 100 %)"


def test_measured_wins_over_ai_and_discordance_is_noted():
    # Measured LVEF reduced, AI calls it normal: the measured line, flagged discordant.
    report = er.build_report("PanEcho", panecho_result(), measured_result(lvef=38.0), "male", CFG)
    item = report["conclusion"][0]
    assert item["source"] == "measured" and item["discordant"] is True
    assert "discordant: not flagged by the AI estimate" in item["text"]["en"]
    # Measured wall thickness normal, AI calls LVH: no conclusion line, a discordance note in the LV section.
    result = panecho_result(**{"Any level of LV hypertrophy (increased wall thickness)": "Increased"})
    result["binaryProbabilities"]["Any level of LV hypertrophy (increased wall thickness)"] = 0.47
    report = er.build_report("PanEcho", result, measured_result(), "male", CFG)
    assert report["conclusion"] == []
    lv = next(s for s in report["sections"] if s["id"] == "lv")
    assert lv["notes"] and "LV hypertrophy (AI estimate, 53 %)" in lv["notes"][0]["en"]
    assert "the measured values prevail" in lv["notes"][0]["en"]


def test_ai_finding_without_a_measured_value_is_listed_with_its_probability():
    result = panecho_result(**{"Any level of LV hypertrophy (increased wall thickness)": "Increased"})
    result["binaryProbabilities"]["Any level of LV hypertrophy (increased wall thickness)"] = 0.47
    report = er.build_report("PanEcho", result, None, None, CFG)
    assert er.conclusion_lines(report, "en") == ["Left ventricle — LV hypertrophy (AI estimate, 53 %)"]
    assert er.conclusion_lines(report, "fr") == ["Ventricule gauche — Hypertrophie VG (estimation IA, 53 %)"]


def test_calibrated_as_label_is_an_ai_finding_when_there_is_no_measured_grading():
    result = panecho_result(**{"Aortic valve stenosis": "Significant AS likely (MHI-calibrated screening, not a diagnosis): P(severe AS) 0.29, P(any AS) 0.61"})
    result["asScreening"] = {"pAny": 0.61, "pSevere": 0.29, "calibrated": {"label": "Significant AS likely"}}
    report = er.build_report("PanEcho", result, None, None, CFG)
    assert er.conclusion_lines(report, "en") == [
        "Aortic valve — Significant (moderate or severe) aortic stenosis likely (AI estimate, P(any AS) 61 %, MHI-calibrated)"]


def test_regression_estimate_uses_the_guideline_cut_and_its_band():
    result = panecho_result()
    result["predictions"]["Left ventricular (LV) ejection fraction"] = 37.6
    report = er.build_report("PanEcho", result, None, None, CFG)
    assert er.conclusion_lines(report, "en") == ["Left ventricle — Moderately reduced LVEF (AI estimate: 38 % ± 9.7)"]


def test_sex_specific_cut_offs_and_unknown_sex_uses_male_values():
    measured = measured_result(lvidd=5.5)
    assert er.build_report("PanEcho", None, measured, "F", CFG)["conclusion"][0]["text"]["en"].startswith("Mild LV dilation")
    assert er.build_report("PanEcho", None, measured, None, CFG)["conclusion"] == []
    assert er.build_report("PanEcho", None, measured, None, CFG)["sexUnknown"] is True


def test_values_are_graded_as_displayed():
    # 34.4 mL/m2 displays as 34: not above the LAVI cut of 34.
    assert er.build_report("PanEcho", None, measured_result(laVolume=68.8), "male", CFG)["conclusion"] == []
    assert er.build_report("PanEcho", None, measured_result(laVolume=70.0), "male", CFG)["conclusion"][0]["structure"] == "la"


def test_discordant_as_grading_is_listed():
    measured = measured_result(avVmax=3.87, avMg=39.4)
    measured["asGrading"] = {"grade": "moderate", "discordant": True, "label": "Moderate AS, AVA < 1.0 cm2 (measured, discordant)",
                             "labelFr": "x"}
    measured["summary"]["ava"] = {"value": 0.7, "unit": "cm2"}
    line = er.conclusion_lines(er.build_report("PanEcho", None, measured, None, CFG), "en")[0]
    assert line.startswith("Aortic valve — Moderate aortic stenosis; AVA < 1.0 cm² with non-severe gradients")


def test_echoalign_findings_use_released_thresholds():
    heads = {
        "lvh_grade": {"type": "ordinal", "grade": "mild", "probabilities": {"normal": 0.4, "borderline": 0.0, "mild": 0.5, "moderate": 0.1, "severe": 0.0}},
        "rv_systolic_dysfunction": {"type": "classification", "probability": 0.08, "threshold": 0.0043, "called": True},
        "aortic_stenosis_classification": {"type": "classification", "probability": 0.001, "threshold": 0.0177, "called": False},
        "aortic_stenosis_grade": {"type": "ordinal", "grade": "normal", "probabilities": {"normal": 0.99, "mild": 0.01, "moderate": 0.0, "severe": 0.0}},
        "transaortic_peak_velocity": {"type": "regression", "value": 2.4, "unit": "m/s"},
        "ejection_fraction": {"type": "regression", "value": 60.0, "unit": "%"},
        "pericardial_fat_pad": {"type": "classification", "probability": 0.03, "threshold": 0.01, "called": True},
    }
    report = er.build_report("EchoAlign (research use only)", {"predictions": {"allHeads": every_head(**heads)}}, None, None, CFG)
    assert er.conclusion_lines(report, "en") == [
        "Left ventricle — Mild LV hypertrophy (AI estimate, P(mild, moderate or severe) 60 %)",
        "Right ventricle — RV systolic dysfunction (AI estimate, 8 %, threshold <1 %)",
    ]
    av = next(s for s in report["sections"] if s["id"] == "av")
    assert av["asScreening"]["pModerateOrSevere"] == 0.001 and av["asScreening"]["vmaxBand"] == 1.14


def test_thresholds_file_is_versioned_with_references():
    assert CFG["schema"] == "echo-report-thresholds/1" and CFG["version"]
    refs = set(CFG["references"])
    assert {"ase2015", "ase2017as", "ase2017regurg"} <= refs
    for rule in CFG["measuredRules"]:
        assert rule["ref"] in refs, rule["id"]
    text = json.dumps(CFG).casefold()
    for drug in ("mg/kg", "dose", "furosemide", "beta-blocker", "anticoag"):
        assert drug not in text


def test_rv_s_prime_uses_the_systolic_tissue_velocity_not_the_first_sr_entry():
    # RV tissue Doppler can carry e' and a' entries before S'; the cardiac phase decides which is S'.
    measured = {"measurements": [
        {"site": "Right Ventricle", "measurement": "Peak Tissue Velocity", "value": 8.0, "unit": "cm/s",
         "cardiacPhase": "Early Diastole"},
        {"site": "Right Ventricle", "measurement": "Peak Tissue Velocity", "value": 12.0, "unit": "cm/s",
         "cardiacPhase": "Systole"},
    ]}
    assert er.measured_metrics(measured)["rvSPrime"]["value"] == 12.0
    only_diastolic = {"measurements": measured["measurements"][:1]}
    assert "rvSPrime" not in er.measured_metrics(only_diastolic)
    no_phase = {"measurements": [{"site": "Right Ventricle", "measurement": "Peak Tissue Velocity",
                                  "value": 11.0, "unit": "cm/s"}]}
    assert er.measured_metrics(no_phase)["rvSPrime"]["value"] == 11.0


def test_json_response_keeps_the_structured_report_and_binary_probabilities():
    from utils.http_utils import JsonPredictionResponse
    body = JsonPredictionResponse(predictions={}, diagnosis="{}", structuredReport={"schema": "s"},
                                  binaryProbabilities={"a": 0.5}, modelRecommendations=None).model_dump()
    assert body["structuredReport"] == {"schema": "s"}
    assert body["binaryProbabilities"] == {"a": 0.5}


def _bicuspid_lines(binary_value, called="Normal"):
    result = panecho_result(**{"Bicuspid aortic valve": called})
    result["binaryProbabilities"]["Bicuspid aortic valve"] = binary_value  # P(class index 1 = not bicuspid)
    report = er.build_report("PanEcho", result, None, "female", CFG)
    return [c for c in report["conclusion"] if c["concept"] == "bicuspid"]


def test_bicuspid_uses_the_mhi_cut_off_on_p_bicuspid_not_the_stored_probability():
    rule = next(r for r in CFG["aiRules"]["PanEcho"] if r["key"] == "Bicuspid aortic valve")
    assert rule["minProbability"] == 0.022 and rule["positiveIndex"] == 0
    assert _bicuspid_lines(0.979) == []                      # P(bicuspid) 0.021
    lines = _bicuspid_lines(0.978)                           # P(bicuspid) 0.022
    assert len(lines) == 1 and "threshold 2 %" in lines[0]["line"]["en"]
    assert _bicuspid_lines(0.995) == []                      # typical normal echo, P(bicuspid) 0.005


def test_bicuspid_without_binary_probabilities_keeps_the_model_label():
    result = panecho_result(**{"Bicuspid aortic valve": "Bicuspid"})
    result["binaryProbabilities"].pop("Bicuspid aortic valve", None)
    report = er.build_report("PanEcho", result, None, None, CFG)
    assert [c["concept"] for c in report["conclusion"]].count("bicuspid") == 1


# ---- 1.3.3: errors, skipped studies and damaged results never read as a normal exam

def _broken(*args, **kwargs):
    raise ValueError("broken")


REGRESSIONS = {"Left ventricular (LV) ejection fraction": (25.0, "Severely reduced LVEF"),
               "Transverse aortic root diameter": (5.3, "Aortic root aneurysm"),
               "Tricuspid valve peak gradient": (58.0, "High TR gradient"), "E/e' ratio": (18.0, "Elevated E/e'"),
               "Tricuspid annular plane systolic excursion": (1.3, "RV systolic dysfunction")}


@pytest.mark.parametrize("key", REGRESSIONS)
def test_a_fallback_lists_an_ai_estimate_past_a_cut_off(monkeypatch, key):
    value, text = REGRESSIONS[key]
    monkeypatch.setattr(er, "ai_findings", _broken)
    failed = er.not_assessed("PanEcho", {"predictions": {key: value}, "diagnosis": "{}"})
    assert len(failed["aiFlagged"]) == 1 and text in failed["aiFlagged"][0]["en"] and failed["complete"] is False
    failed = er.not_assessed("EchoAlign", {"predictions": {"allHeads": {"ejection_fraction": {"type": "regression", "value": 25.0}}}})
    assert ["Severely reduced LVEF" in item["en"] for item in failed["aiFlagged"]] == [True]


@pytest.mark.parametrize("p_normal,flagged", [(0.95, True), (0.978, True), (0.9781, False)])
def test_a_fallback_uses_the_bicuspid_cut_off(monkeypatch, p_normal, flagged):
    monkeypatch.setattr(er, "ai_findings", _broken)
    result = {"diagnosis": {"Bicuspid aortic valve": "Normal"}, "binaryProbabilities": {"Bicuspid aortic valve": p_normal}}
    assert [i["en"] for i in er.not_assessed("PanEcho", result)["aiFlagged"]] == ["Aortic valve — Bicuspid aortic valve"] * flagged


def test_without_the_thresholds_file_only_abnormal_labels_are_listed(monkeypatch):
    monkeypatch.setattr(er, "load_config", _broken)
    assert er.not_assessed("PanEcho", panecho_result())["aiFlagged"] == []
    labels = {"LV systolic function": "Moderately|Severely Decreased", "LV wall motion abnormalities": "Present",
              "Aortic valve stenosis": "Significant AS likely (MHI-calibrated screening, not a diagnosis): P(severe AS) 0.20, P(any AS) 0.57",
              "Left ventricular (LV) ejection fraction": "25.0 % (Severely Abnormal)", "Elevated RA pressure": "1.0"}
    failed = er.not_assessed("PanEcho", panecho_result(**labels))
    assert len(failed["aiFlagged"]) == len(labels) and failed["complete"] is False
    assert {"en": "LV systolic function: Moderately / Severely Decreased",
            "fr": "LV systolic function: Moderately / Severely Decreased"} in failed["aiFlagged"]
    heads = {name: {"type": "ordinal", "grade": grade} for name, grade in
             (("a", None), ("b", "Normal"), ("c", "severe"), ("d", "None"))}
    assert er.not_assessed("EchoAlign", {"predictions": {"allHeads": heads}})["aiFlagged"] == [{"en": "c: severe", "fr": "c: severe"}]


def test_a_missing_structure_does_not_lose_the_other_findings(monkeypatch):
    cfg = json.loads(json.dumps(er.load_config()))
    cfg["structures"] = [s for s in cfg["structures"] if s["id"] != "lv"]
    monkeypatch.setattr(er, "load_config", lambda path=None: cfg)
    failed = er.not_assessed("PanEcho", panecho_result(**{"LV size": "Mildly Increased", "RV size": "Mildly Increased"}))
    first, second = (i["en"] for i in failed["aiFlagged"])
    assert first.startswith("Mild LV dilation (AI") and second.startswith("Right ventricle — Mild RV dilation (AI")


NORMAL_TAPSE = {"schema": "echo-sr-measurements/1", "asGrading": None, "summary": {"tapse": {"value": 2.2, "unit": "cm"}},
                "measurements": [m("Tricuspid Valve", "Tricuspid Annular Plane Systolic Excursion (TAPSE)", 2.2, "cm")]}


@pytest.mark.parametrize("code,en,fr", [
    ("TEE_NOT_SUPPORTED", "transesophageal echo is not supported", "l'ETO n'est pas prise en charge"),
    ("NO_VIDEO_CLIPS", "no usable video clips", "aucun clip vidéo utilisable"),
    ("NO_STANDARD_TTE_VIEWS", "no standard transthoracic view", "aucune coupe transthoracique standard")])
def test_a_study_that_panecho_skipped_is_not_a_normal_exam(code, en, fr):
    skipped = {"diagnosis": "{}", "predictions": {}, "viewSelection": {"status": "skipped", "skipReason": code}}
    report = er.build_report("PanEcho", skipped, NORMAL_TAPSE, None)
    assert report["noAbnormality"] is False and report["aiSkipped"] == {"code": code, "reason": {"en": en, "fr": fr}}
    assert er.conclusion_lines(report, "en") == [
        f"No significant abnormality in the measured values; the AI model did not run ({en})"]
    report = er.build_report("PanEcho", skipped, None, None)
    assert er.conclusion_lines(report, "fr") == [
        f"Non évalué : le modèle IA n'a pas été exécuté ({fr}) et l'étude n'a pas de valeurs mesurées"]
    ran = er.build_report("PanEcho", {**panecho_result(), "viewSelection": {"status": "used", "skipReason": None}}, NORMAL_TAPSE, None)
    assert ran["aiSkipped"] is None and ran["noAbnormality"] is True


@pytest.mark.parametrize("damage", [
    {"diagnosis": "Error in _run_inference", "predictions": {}},
    {**panecho_result(), "diagnosis": "not JSON"},
    panecho_result(**{"LV size": "?"}),
    {**panecho_result(), "predictions": {**panecho_result()["predictions"], "Left ventricular (LV) ejection fraction": float("nan")}},
], ids=["error answer", "labels lost", "unknown class", "NaN"])
def test_ai_results_that_cannot_be_read_are_not_a_normal_exam(damage):
    report = er.build_report("PanEcho", damage, NORMAL_TAPSE, None)
    assert report["noAbnormality"] is False
    assert er.conclusion_lines(report, "en") == ["Not assessed: some AI results could not be read"]
    assert er.conclusion_lines(report, "fr") == ["Non évalué : des résultats de l'IA n'ont pas pu être lus"]
    assert er.not_assessed("PanEcho", damage)["complete"] is False
    low = {**NORMAL_TAPSE, "summary": {"tapse": {"value": 1.4, "unit": "cm"}}}
    lines = er.conclusion_lines(er.build_report("PanEcho", damage, low, None), "en")
    assert "TAPSE 1.4 cm" in lines[0] and lines[1] == "Incomplete report: some AI results could not be read"


def test_a_report_that_is_read_in_full_has_no_incomplete_field():
    for measured in (None, NORMAL_TAPSE, measured_result()):
        assert "incompleteText" not in er.build_report("PanEcho", panecho_result(), measured, None)


def _with(result, **fields):
    return {**result, **fields}


AI_NOT_READ = "Not assessed: some AI results could not be read"


@pytest.mark.parametrize("damage", [
    _with(panecho_result(), predictions="x"), _with(panecho_result(), predictions=["x"]),
    _with(panecho_result(), diagnosis=["x"]),
    _with(panecho_result(), binaryProbabilities="x"), _with(panecho_result(), binaryProbabilities=["x"]),
    _with(panecho_result(), binaryProbabilities={"Bicuspid aortic valve": "x"}),
    _with(panecho_result(), asScreening="x"), _with(panecho_result(), asScreening={"calibrated": "x"}),
    _with(panecho_result(), asScreening={"calibrated": {"label": "x"}}),
    _with(panecho_result(**{"Aortic valve stenosis": "x (MHI-calibrated screening, not a diagnosis)"}), asScreening=None),
    panecho_result(**{"LV wall motion abnormalities": "?"}), panecho_result(**{"LV wall motion abnormalities": ["x"]}),
], ids=["predictions text", "predictions list", "diagnosis list", "binary text", "binary list", "binary value",
        "screening text", "calibrated text", "calibrated label", "stenosis label", "yes/no label", "label is a list"])
def test_a_damaged_field_with_a_fallback_is_not_read(damage):
    report = er.build_report("PanEcho", damage, NORMAL_TAPSE, None)
    assert report["noAbnormality"] is False and er.conclusion_lines(report, "en") == [AI_NOT_READ]


@pytest.mark.parametrize("head", [
    {"type": "ordinal", "grade": "?", "probabilities": {"normal": 0.9, "severe": 0.1}},
    {"type": "ordinal", "grade": "normal", "probabilities": "x"}], ids=["grade", "probabilities"])
def test_a_damaged_grade_is_not_read(head):
    heads = every_head(aortic_regurgitation_grade=head)
    report = er.build_report("EchoAlign", {"predictions": {"allHeads": heads}}, None, None)
    assert er.conclusion_lines(report, "en") == [AI_NOT_READ]


SR_DAMAGE = {
    "text": "x", "list": ["x"], "measurements text": {"measurements": "x"}, "an entry": {"measurements": ["x"]},
    "a value": {"measurements": [m("Left Ventricle", "Left Ventricular Ejection Fraction", "x", "%")]},
    "summary list": {"summary": ["x"]}, "summary item": {"summary": {"tapse": "x"}},
    "summary value": {"summary": {"tapse": {"value": "x"}}}, "grading text": {"asGrading": "severe"},
    "unknown grade": {"asGrading": {"grade": "x"}}, "grade is a list": {"asGrading": {"grade": ["x"]}}}


@pytest.mark.parametrize("damage", SR_DAMAGE.values(), ids=SR_DAMAGE)
@pytest.mark.parametrize("ran", [True, False], ids=["AI normal", "AI skipped"])
def test_damaged_measurements_are_not_a_normal_exam(damage, ran):
    result = panecho_result() if ran else {"viewSelection": {"skipReason": "TEE_NOT_SUPPORTED"}}
    for measured in (damage, {**NORMAL_TAPSE, **damage} if isinstance(damage, dict) else damage):
        report = er.build_report("PanEcho", result, measured, None)
        line, = er.conclusion_lines(report, "en")
        assert report["noAbnormality"] is False and line.startswith("Not assessed: ") and "measured values" in line
        assert "No significant" not in line and report["incompleteText"]["fr"].startswith("Rapport incomplet : ")


def test_readable_measurements_stay_beside_damaged_ones():
    measured = {**NORMAL_TAPSE, "summary": {"tapse": {"value": 1.4, "unit": "cm"}}, "asGrading": "severe"}
    lines = er.conclusion_lines(er.build_report("PanEcho", panecho_result(), measured, None), "fr")
    assert "TAPSE 1,4 cm" in lines[0] and lines[1] == "Rapport incomplet : des valeurs mesurées n'ont pas pu être lues"


@pytest.mark.parametrize("label", ["None", "Screening score, not a diagnosis: P(severe AS) 0.01, P(any AS) 0.04"])
def test_a_result_from_before_the_stenosis_calibration_is_read_in_full(label):
    earlier = _with(panecho_result(**{"Aortic valve stenosis": label}), asScreening=None, binaryProbabilities=None)
    report = er.build_report("PanEcho", earlier, None, None)
    assert report["noAbnormality"] is True and "incompleteText" not in report
