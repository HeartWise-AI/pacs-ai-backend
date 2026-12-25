"""The outputs of an invented normal exam, as logic.apply_head writes them: every one that the report uses, and two
that it does not."""

import copy
import json
from pathlib import Path

CFG = json.loads((Path(__file__).resolve().parents[1] / "data/echo_report_thresholds.json").read_text(encoding="utf-8"))


def ordinal(grades, called=0):
    chances = [0.05] * len(grades)
    chances[called] = round(1 - 0.05 * (len(grades) - 1), 4)
    return {"type": "ordinal", "probabilities": dict(zip(grades, chances)), "expectedGrade": 0.5, "grade": grades[called],
            "gradeIndex": called}


def classification(called=False):
    return {"type": "classification", "probability": 0.9 if called else 0.01, "threshold": 0.1, "called": called}


NUMBERS = {"ejection_fraction": (62.0, 30.0), "transaortic_peak_velocity": (1.3, 4.2)}


def every_head(normal=True, **changed):
    heads = {}
    for spec in [*CFG["aiDisplay"]["EchoAlign"], *CFG["aiRules"]["EchoAlign"], {"key": "transaortic_peak_velocity", "unit": "m/s"},
                 {"key": "aortic_stenosis_grade", "grades": CFG["asScreening"]["grades"]}, {"key": "heart_failure"}]:
        if spec.get("grades"):
            heads[spec["key"]] = ordinal(spec["grades"], 0 if normal else len(spec["grades"]) - 1)
        elif spec.get("unit"):
            heads[spec["key"]] = {"type": "regression", "value": NUMBERS.get(spec["key"], (20.0, 20.0))[not normal], "unit": spec["unit"]}
        elif spec["key"] not in heads or spec.get("kind") == "classification":
            heads[spec["key"]] = classification(not normal)
    return {**heads, **changed}


def completed(predictions):
    """The same result with the outputs it left out, normal."""
    heads = predictions.get("allHeads")
    return {**predictions, "allHeads": every_head(**heads)} if isinstance(heads, dict) and heads else predictions


def stored_predictions(normal=True):
    """``predictions`` of a stored EchoAlign result."""
    heads = every_head(normal)
    return {
        "attribution": "x", "license": "x", "instanceSelection": "multiframe", "clipsUsed": 2, "skipped": {"tee": 0},
        "summary": {"aorticStenosis": {"grade": "normal", "severeProbability": 0.01, "moderateOrSevereProbability": 0.01,
                                       "avPeakVelocity": 1.3, "meanGradient": 4.0}, "ejectionFraction": 62.0},
        "keyHeads": {key: copy.deepcopy(heads[key]) for key in ("aortic_stenosis_classification", "aortic_stenosis_grade", "ejection_fraction")},
        "allHeads": heads, "zeroShotScores": {"aortic_stenosis": 0.1},
        "perClip": [{"series": "1", "ejectionFraction": 62.0}], "seconds": 1.0,
    }
