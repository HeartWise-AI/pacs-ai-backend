"""Checks a stored JSON-mode result of DeepCoro_CLIP generic before the report is drawn from it.

Shape (the same since 1.1.1; the caller may pass the whole response envelope):

    {"diagnosis", "predictions": {<18 segment names of class_mapping.json>: {"stenosis_prob", "diagnosis_stenosis",
     "regression", "cto_prob", "diagnosis_cto", "thrombus_prob", "diagnosis_thrombus", "calcif_prob",
     "diagnosis_calcif"}}, "modelRecommendations": {"en", "fr", "presentable"},
     "final_reading": {"rules": "fr9"}}

`final_reading` (from 1.2.2, only with a reading) names the rules of final_reading.py: fr9 from 1.2.4, fr8 in 1.2.2 and 1.2.3;
both are drawn with fr9. A result without it was stored by 1.2.1 or earlier and is drawn with fr3, as that version drew it.

Every number is checked for type and range, every yes/no call against its probability and the threshold of
class_mapping.json. The two texts are not drawn; `report_html` in logic.py compares them with the text this model writes
for these predictions. The answers without a reading (READINGLESS: no diagnostic run, no video that could be decoded, and
the error text 1.1.3 and earlier stored for the latter) are accepted only word for word. Pure Python (no torch).
"""
from __future__ import annotations

import math

NO_DIAGNOSTIC_RUN_EN = (
    "No diagnostic left or right coronary contrast run was identified among the uploaded series "
    "(PCI, stented, post-PCI, non-contrast and non-coronary runs are excluded)."
)
NO_DIAGNOSTIC_RUN_FR = (
    "Aucune séquence diagnostique de coronaire gauche ou droite avec contraste n'a été identifiée "
    "(les séquences d'ICP, avec stent, post-ICP, sans contraste ou non coronariennes sont exclues)."
)
NO_DIAGNOSTIC_RUN_RESULT = {
    "diagnosis": NO_DIAGNOSTIC_RUN_EN,
    "predictions": {},
    "modelRecommendations": {"en": NO_DIAGNOSTIC_RUN_EN, "fr": NO_DIAGNOSTIC_RUN_FR, "presentable": False},
}
# predict could not decode any video of the study (1.2.0)
NO_VIDEO_EN = "No video could be extracted or processed from the current DICOM series"
NO_VIDEO_RESULT = {
    "diagnosis": NO_VIDEO_EN,
    "predictions": {},
    "modelRecommendations": {
        "en": "No video could be extracted or processed.",
        "fr": "Aucune vidéo n'a pu être extraite ou traitée.",
        "presentable": False,
    },
}
# what 1.1.3 and earlier answered instead, and also when the forward pass failed: the two cannot be told apart
UNREAD_RESULT = {
    "diagnosis": "Error in _process_predictions",
    "predictions": "Error in _process_predictions",
    "modelRecommendations": {
        "en": "Error in _process_predictions",
        "fr": "Erreur dans _process_predictions",
        "presentable": True,
    },
}
RESULT_KEYS = {"diagnosis", "predictions", "modelRecommendations"}
FINAL_READING_RULES = "fr9"  # of the results this version writes: the words of DeepCORO-JEPA 2.2.14
STORED_RULES = ("fr8", FINAL_READING_RULES)  # fr8: 1.2.2 and 1.2.3
RULES_BEFORE = "fr3"  # of a result that names none
# finding: (suffix of its class_mapping key, result key of its probability, result key of its call, word of a positive call)
FINDINGS = {"stenosis": ("stenosis_binary", "stenosis_prob", "diagnosis_stenosis", "blocked"),
            "calcif": ("calcif_binary", "calcif_prob", "diagnosis_calcif", "calcified"),
            "thrombus": ("thrombus", "thrombus_prob", "diagnosis_thrombus", "thrombus"),
            "cto": ("cto", "cto_prob", "diagnosis_cto", "cto")}


READINGLESS = (NO_DIAGNOSTIC_RUN_RESULT, NO_VIDEO_RESULT, UNREAD_RESULT)


class ResultError(ValueError):
    """The body is not a JSON-mode result of this model."""


def segment_names(class_mapping: dict) -> dict[str, str]:
    """{segment key: name in the result}, in the order of class_mapping.json: {"prox_rca": "Proximal RCA", ...}."""
    return {key.removesuffix("_stenosis"): head["name"] for key, head in class_mapping.items() if key.endswith("_stenosis")}


def _object(value, path: str, keys: set) -> dict:
    if not isinstance(value, dict):
        raise ResultError(f"{path}: must be an object")
    if set(value) != keys:
        raise ResultError(f"{path}: missing {sorted(keys - set(value))}, unexpected {len(set(value) - keys)} key(s)")
    return value


def _number(value, path: str, high: float) -> float:
    if isinstance(value, bool) or not isinstance(value, (int, float)) or not math.isfinite(value):
        raise ResultError(f"{path}: must be a number")
    if not 0.0 <= value <= high:
        raise ResultError(f"{path}: must be within [0, {high:g}]")
    return float(value) + 0.0  # -0.0 becomes 0.0


def reading_rules(result: dict) -> str:
    """The final reading rules of a result (without its envelope). Raises ResultError for a value this model does not write."""
    if "final_reading" not in result:
        return RULES_BEFORE
    if result["final_reading"] not in [{"rules": rules} for rules in STORED_RULES]:
        raise ResultError("final_reading: is not what this model writes")
    return result["final_reading"]["rules"]


def checked_predictions(result, class_mapping: dict) -> tuple[dict, dict]:
    """(result without its envelope, predictions in the order of class_mapping.json; {} for a result of READINGLESS).
    Raises ResultError."""
    if isinstance(result, dict) and "data" in result and "success" in result:
        result = result["data"]
    result = _object(result, "result", RESULT_KEYS | ({"final_reading"} if isinstance(result, dict) and "final_reading" in result else set()))
    reading_rules(result)
    if result in READINGLESS:
        return result, {}
    if not result["predictions"]:
        raise ResultError("predictions: is empty but the result is not an answer without a reading of this model")
    names = segment_names(class_mapping)
    stored = _object(result["predictions"], "predictions", set(names.values()))
    fields = {"regression", *(key for _, prob, call, _ in FINDINGS.values() for key in (prob, call))}
    out = {}
    for segment, name in names.items():
        path = f"predictions.{name}"
        values = _object(stored[name], path, fields)
        out[name] = {"regression": _number(values["regression"], f"{path}.regression", 100.0)}
        for suffix, prob, call, word in FINDINGS.values():
            p = _number(values[prob], f"{path}.{prob}", 1.0)
            expected = word if p > class_mapping[f"{segment}_{suffix}"]["threshold"] else "normal"
            if values[call] != expected:
                raise ResultError(f"{path}.{call}: does not agree with the probability and its threshold")
            out[name].update({prob: p, call: expected})
    return result, out
