"""A result as PanEcho stores it, from invented numbers. Used by the tests of the report. No patient data."""

import json
import math
from pathlib import Path

from utils import echo_report as er
from utils.as_calibration import calibrated_as_label, corrected_vmax, load_calibration

ROOT = Path(__file__).resolve().parents[1]
CFG = er.load_config(str(ROOT / "data" / "echo_report_thresholds.json"))
RULES = {rule["key"]: rule for rule in CFG["aiRules"]["PanEcho"]}
CALIBRATION = load_calibration()
MAPPING = json.loads((ROOT / "models/output_class_mapping.json").read_text(encoding="utf-8"))
STENOSIS, VMAX, RAW = "Aortic valve stenosis", "Aortic valve peak velocity", "Aortic valve peak velocity (uncorrected)"
RESERVED = ("description", "units", "unit", "normal_range", "thresholds", "note", "indexed_normal", "regression")
CLASSES = {spec["description"]: {v: k for k, v in spec.items() if k not in RESERVED} for spec in MAPPING.values() if "regression" not in spec}
NUMBERS = {spec["description"]: spec for spec in MAPPING.values() if "regression" in spec}
UNITS = {spec["description"]: spec.get("units", "") for spec in MAPPING.values() if "regression" in spec}
NORMAL_NUMBERS = {"Aortic valve peak velocity": 1.6, "Left ventricular (LV) ejection fraction": 61.0, "Tricuspid annular plane systolic excursion": 2.3,
                  "E/e' ratio": 7.8, "Tricuspid valve peak gradient": 21.0, "Transverse aortic root diameter": 3.4}
ABNORMAL_NUMBERS = {"Aortic valve peak velocity": 2.4, "Left ventricular (LV) ejection fraction": 30.0, "Tricuspid annular plane systolic excursion": 1.1,
                    "E/e' ratio": 18.0, "Tricuspid valve peak gradient": 60.0, "Transverse aortic root diameter": 5.4,
                    "Right ventricular (RV) systolic pressure": 58.0}
# What each output is an estimate of, written here again (plausibleRanges.ai).
QUANTITIES = {
    "LV internal diameter at diastole": "lvidd", "LV internal diameter at systole": "lvids", "LV end-diastolic volume": "lvedv",
    "LV end-systolic volume": "lvesv", "LV intraventricular septum thickness at diastole": "ivsd", "LV posterior wall thickness at diastole": "lvpwd",
    "Left ventricular (LV) ejection fraction": "lvef", "Global longitudinal strain": "gls", "LV stroke volume": "lvsv", "E/e' ratio": "eOverEPrime",
    "LV outflow tract diameter": "lvotDiameter", "RV internal diameter at diastole": "rvBasal", "Tricuspid annular plane systolic excursion": "tapse",
    "RV systolic excursion velocity (RV S')": "rvSPrime", "Right ventricular (RV) systolic pressure": "rvsp", "LA internal diameter at systole": "laDimension",
    "LA volume": "laVolume", "RA major dimension": "raLength", "Tricuspid valve peak gradient": "trPeakGradient",
    "Transverse aortic root diameter": "aorticRoot", "Aortic valve peak velocity": "avVmax"}


def outputs(normal=True):
    """The numbers of the model, by output: a value, P(class 1), or the probabilities of the classes."""
    raw = {}
    for key in UNITS:
        limits = NUMBERS[key]["normal_range"]
        inside = limits.get("max", 1.0) * 0.95 if "max" in limits else limits.get("min", 1.6) * 1.1
        raw[key] = (NORMAL_NUMBERS if normal else ABNORMAL_NUMBERS).get(key, inside)
    for key, classes in CLASSES.items():
        rule = RULES[key]
        if key == STENOSIS:
            raw[key] = [0.03, 0.96, 0.01] if normal else [0.5, 0.2, 0.3]
        elif len(classes) == 2:
            raw[key] = 0.01 if (rule["positiveIndex"] == 1) == normal else 0.99
        else:
            called = next(i for i, name in classes.items() if (name in rule["positive"] and "ild" not in name) != normal and "ild" not in name)
            raw[key] = [0.9 if i == called else 0.05 for i in range(3)]
    return raw


def number_text(key, value):
    """logic._interpret_regression_value without a sex."""
    spec = NUMBERS[key]

    def has(limits):
        return limits.get("min", -math.inf) <= value <= limits.get("max", math.inf)

    names = [name.replace("_", " ").title() for name, limits in spec.get("thresholds", {}).items() if {"min", "max"} & set(limits) and has(limits)]
    return f"{value:.1f} {spec['units']} ({'Normal' if has(spec['normal_range']) else [*names, 'Abnormal'][0]})"


def stored_result(normal=True, **changed):
    """The result that PanEcho 1.3.4 stores for these numbers (logic.postprocess_predictions, binary_probabilities and
    aortic_stenosis_screening)."""
    raw = {**outputs(normal), **changed}
    diagnosis, predictions, binary = {}, {}, {}
    for key, value in raw.items():
        if key in UNITS:
            predictions[key], diagnosis[key] = value, number_text(key, value)
        elif len(CLASSES[key]) == 2:
            binary[key], diagnosis[key] = round(value, 6), CLASSES[key][int(value > 0.5)]
        else:
            predictions[key], diagnosis[key] = value, CLASSES[key][max(range(3), key=lambda i: value[i])]
    mild, none, severe = raw[STENOSIS]
    label = calibrated_as_label(raw[STENOSIS], CALIBRATION)
    diagnosis[STENOSIS] = f"{label} (MHI-calibrated screening, not a diagnosis): P(severe AS) {severe:.2f}, P(any AS) {mild + severe:.2f}"
    corrected = corrected_vmax(raw[VMAX], CALIBRATION)
    predictions.update({VMAX: corrected, RAW: raw[VMAX]})
    diagnosis[VMAX] = f"{corrected:.1f} m/s (AI estimate, MHI-calibrated; uncorrected {raw[VMAX]:.1f} m/s)"
    return {
        "diagnosis": diagnosis, "predictions": predictions, "binaryProbabilities": binary,
        "asScreening": {"pSevere": round(severe, 4), "pAny": round(mild + severe, 4), "pMildModerate": round(mild, 4), "pNone": round(none, 4),
                        "kind": "screening", "note": CALIBRATION["note"],
                        "avVmaxEstimate": {"value": round(corrected, 2), "unit": "m/s", "label": "x", "uncorrected": round(raw[VMAX], 2)},
                        "calibrated": {"label": label, "severeThreshold": CALIBRATION["severe_threshold"],
                                       "anyThreshold": CALIBRATION["any_as_threshold"], "scope": "x", "version": "x"}},
        "structuredReport": {"schema": "echo-structured-report/1"}, "reportNotAssessed": None,
        "modelRecommendations": {"en": "x", "fr": "x", "presentable": True},
        "viewSelection": {"status": "used", "skipReason": None, "totalClips": 3, "clipsUsed": 2, "viewCounts": {"A4C": 2},
                          "clips": [{"view": "A4C", "used": True}]},
    }


def numbers_of(**labels):
    """The numbers that give these classes: 0.999 for a yes/no output, 0.7 for one of three classes."""
    raw = {}
    for key, label in labels.items():
        index = next(i for i, name in CLASSES[key].items() if name == label)
        if len(CLASSES[key]) == 2:
            raw[key] = 0.999 if index else 0.001
        else:
            raw[key] = [0.7 if i == index else 0.15 for i in range(3)]
    return raw
