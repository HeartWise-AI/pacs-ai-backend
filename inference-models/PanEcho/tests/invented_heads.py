"""The outputs of an invented exam, as EchoAlign logic.apply_head and _run_inference write them. Same file in PanEcho and
EchoAlign."""

import copy
import json
from pathlib import Path

CFG = json.loads((Path(__file__).resolve().parents[1] / "data/echo_report_thresholds.json").read_text(encoding="utf-8"))

# The cuts and thresholds of the released heads (echoalign_private_heads.json), written here again so that the tests do
# not take them from the file they test.
CUTS = {
    "aortic_regurgitation_grade": [0.7260467848946304, 1.5173137594339028, 2.058660926175929, 3.5],
    "aortic_stenosis_grade": [0.42534339835963936, 0.8434164495484507, 2.5],
    "la_enlargement_grade": [0.8602550356324595, 1.4925309441487689, 1.8919407945683409],
    "lv_diastolic_dysfunction_grade": [0.5878315082255133, 1.2726445386291256, 1.3980196825526778],
    "lv_enlargement_grade": [0.4410752208121994, 1.5, 2.5],
    "lv_systolic_dysfunction_grade": [0.46533091632240936, 0.8064127742165008, 2.5],
    "lvh_grade": [0.6244618182664482, 1.0519662082923027, 1.4698877141039357, 1.6424838828178316],
    "mitral_calcification_grade": [0.38493887722006953, 0.626932678186172, 2.5],
    "mitral_regurgitation_grade": [0.9269611050733662, 1.5275748854634024, 2.216981733937493, 3.5],
    "pulmonary_hypertension_grade": [0.4700535756386731, 0.7741281572482019, 1.386375573487481, 3.5],
    "tricuspid_regurgitation_grade": [0.9593361554754096, 1.5024553244712464, 2.0792223255660254, 3.5],
}
THRESHOLDS = {
    "aortic_root_dilation": 0.0703, "aortic_stenosis_classification": 0.0177, "aortic_valve_replacement": 0.0406,
    "ascending_aorta_dilation": 0.0702, "atrial_fibrillation": 0.0139, "bicuspid_av": 0.0349, "elevated_ra_pressure": 0.0139,
    "mitral_stenosis": 0.0144, "mitral_valve_prolapse": 0.0283, "ra_enlargement": 0.0159, "rv_enlargement": 0.0161,
    "rv_systolic_dysfunction": 0.0043, "rwma": 0.0659, "septal_motion_abnormality": 0.0623,
}
UNITS = {"transaortic_peak_velocity": "m/s", "transaortic_mean_gradient": "mmHg", "transaortic_peak_gradient": "mmHg",
         "ejection_fraction": "%", "aortic_root_dimension": "cm", "lavi": "mL/m2", "pa_pressure": "mmHg", "rvsp": "mmHg"}
GRADES = {spec["key"]: spec["grades"] for spec in [*CFG["aiDisplay"]["EchoAlign"], *CFG["aiRules"]["EchoAlign"],
                                                   {"key": "aortic_stenosis_grade", "grades": CFG["asScreening"]["grades"]}]
          if spec.get("grades")}
CALLS = [spec["key"] for spec in [*CFG["aiDisplay"]["EchoAlign"], *CFG["aiRules"]["EchoAlign"]]
         if spec["key"] not in GRADES and not spec.get("unit")]


def released(key):
    """The threshold of an output as it is stored (4 decimals); an invented one for the outputs not listed above."""
    return THRESHOLDS.get(key) or round(next((s["threshold"] for s in CFG["aiDisplay"]["EchoAlign"] if s["key"] == key and "threshold" in s), 0.1), 4)


def ordinal(key, called=0, chances=None):
    """The output that apply_head gives to these probabilities, or to probabilities that get this grade."""
    grades, cuts = GRADES[key], CUTS[key]
    if chances is None:
        edges = [0.0, *cuts, len(grades) - 1.0]
        mean = (edges[called] + edges[called + 1]) / 2 if called else edges[1] / 2
        low = min(int(mean), len(grades) - 2)
        chances = [0.0] * len(grades)
        chances[low], chances[low + 1] = 1 - (mean - low), mean - low
    chances = [round(chance, 4) for chance in chances]
    mean = sum(i * chance for i, chance in enumerate(chances))
    index = sum(cut <= mean for cut in cuts)
    return {"type": "ordinal", "probabilities": dict(zip(grades, chances)), "expectedGrade": round(mean, 3), "grade": grades[index],
            "gradeIndex": index}


def classification(key, called=False, probability=None):
    cut = released(key)
    probability = (0.9 if called else round(cut / 4, 4)) if probability is None else probability
    return {"type": "classification", "probability": probability, "threshold": cut, "called": probability >= cut}


def regression(key, value):
    return {"type": "regression", "value": value, "unit": UNITS[key]}


NUMBERS = {"ejection_fraction": (62.0, 30.0), "transaortic_peak_velocity": (1.3, 4.2), "transaortic_mean_gradient": (4.0, 45.0),
           "rvsp": (20.0, 58.0), "pa_pressure": (20.0, 58.0),
           "aortic_root_dimension": (3.4, 5.4)}


# The outputs of the release (echoalign_private_heads.json, the same file in 0.1.0 to 0.1.14) that no part of the report uses.
NOT_USED = (
    "aortic_regurgitation", "av_leaflet_degeneration", "heart_failure", "la_enlargement", "lv_diastolic_dysfunction", "lv_enlargement",
    "lv_systolic_dysfunction", "lvh", "mitraclip", "mitral_calcification", "mitral_regurgitation_classification", "mitral_valve_thickening",
    "pericardial_fat_pad", "pulmonary_hypertension", "study_quality", "tricuspid_regurgitation_classification")


def every_head(normal=True, **changed):
    """The 53 outputs of the release. An abnormal exam has the worst grade of each."""
    heads = {key: ordinal(key, 0 if normal else len(GRADES[key]) - 1) for key in GRADES}
    heads.update({key: classification(key, not normal) for key in CALLS})
    heads.update({key: regression(key, NUMBERS.get(key, (20.0, 20.0))[not normal]) for key in UNITS})
    heads.update({key: classification(key, not normal) for key in NOT_USED})
    return {**heads, **changed}


KEY_HEADS = ("aortic_stenosis_classification", "aortic_stenosis_grade", "transaortic_peak_velocity", "transaortic_mean_gradient",
             "transaortic_peak_gradient", "aortic_valve_replacement", "ejection_fraction", "lv_systolic_dysfunction", "lv_systolic_dysfunction_grade",
             "aortic_regurgitation", "aortic_regurgitation_grade", "mitral_regurgitation_classification", "mitral_regurgitation_grade",
             "tricuspid_regurgitation_classification", "tricuspid_regurgitation_grade")


def predictions_of(heads):
    """``predictions`` of a stored EchoAlign result with these outputs."""
    grade, call = heads["aortic_stenosis_grade"], heads["aortic_stenosis_classification"]
    return {
        "attribution": "x", "license": "x", "instanceSelection": "multiframe", "clipsUsed": 2, "skipped": {"tee": 0},
        "summary": copy.deepcopy({
            "aorticStenosis": {
                "moderateOrSevereProbability": call["probability"], "moderateOrSevereCalled": call["called"], "grade": grade["grade"],
                "gradeProbabilities": grade["probabilities"], "severeProbability": grade["probabilities"]["severe"],
                "avPeakVelocity": heads["transaortic_peak_velocity"]["value"], "meanGradient": heads["transaortic_mean_gradient"]["value"],
                "peakGradient": heads["transaortic_peak_gradient"]["value"]},
            "ejectionFraction": heads["ejection_fraction"]["value"],
            "regurgitation": {valve: heads[f"{valve}_grade"]["grade"]
                              for valve in ("aortic_regurgitation", "mitral_regurgitation", "tricuspid_regurgitation")}}),
        "keyHeads": {key: copy.deepcopy(heads[key]) for key in KEY_HEADS}, "allHeads": copy.deepcopy(heads),
        "zeroShotScores": {"aortic_stenosis": 0.1}, "perClip": [{"series": "1", "ejectionFraction": 62.0}], "seconds": 1.0,
    }


def diagnosis_of(predictions):
    a = predictions["summary"]["aorticStenosis"]
    return (f"AS grade {a['grade']} (P severe {a['severeProbability']:.2f}, P moderate or severe {a['moderateOrSevereProbability']:.2f}); "
            f"AV Vmax estimate {a['avPeakVelocity']:.2f} m/s; MG estimate {a['meanGradient']:.0f} mmHg; "
            f"LVEF {predictions['summary']['ejectionFraction']:.0f}%")


def stored_predictions(normal=True, **changed):
    return predictions_of(every_head(normal, **changed))


def completed(predictions):
    """The same result with the outputs it left out, normal, and the copies that go with them."""
    heads = predictions.get("allHeads")
    return {**predictions, **predictions_of(every_head(**heads))} if isinstance(heads, dict) and heads else predictions
