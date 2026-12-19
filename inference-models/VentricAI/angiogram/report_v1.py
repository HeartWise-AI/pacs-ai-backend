"""The JSON result of VENTRIC-AI 1.0.x / angiogram 1.1.0 (three categories: low / intermediate / high), kept so
/inference/render-report still draws results stored by those versions. Only used to check a stored result; new
results are written by logic.py.
"""
from __future__ import annotations

import math

# form labels of those versions (the "Not entered" list of modelRecommendations used them)
LABELS = {
    "age": ("Age", "Âge"),
    "diabetes": ("Diabetes (1 = yes, 0 = no)", "Diabète (1 = oui, 0 = non)"),
    "urgent": ("Urgent procedure (1 = yes, 0 = elective)", "Intervention urgente (1 = oui, 0 = élective)"),
    "creatinine_pre": ("Creatinine before the procedure", "Créatinine avant l'intervention"),
    "egfr": ("eGFR", "DFGe"),
    "hemoglobin_pre": ("Haemoglobin before the procedure", "Hémoglobine avant l'intervention"),
    "hematocrit_pre": ("Haematocrit before the procedure", "Hématocrite avant l'intervention"),
    "wbc_pre": ("White blood cells before the procedure", "Leucocytes avant l'intervention"),
    "rdw_pct": ("RDW", "IDR (RDW)"),
    "qtc_ms": ("QTc, last resting ECG", "QTc, dernier ECG au repos"),
    "ventricular_rate_bpm": ("Ventricular rate, last resting ECG", "Fréquence ventriculaire, dernier ECG au repos"),
    "ai_lvef_pct": ("LVEF, AI (CathEF)", "FEVG, IA (CathEF)"),
    "ai_rv_abnormal_prob": ("Probability of RV dysfunction, AI (DeepRV)", "Probabilité de dysfonction VD, IA (DeepRV)"),
    "ai_stenosis_burden": ("Stenosis burden, AI (DeepCORO-JEPA: sum of 17 segment probabilities)",
                           "Charge sténotique, IA (DeepCORO-JEPA : somme des probabilités des 17 segments)"),
    "ai_occlusion_any": ("Total occlusion, AI (DeepCORO-JEPA; 1 = yes, 0 = no)", "Occlusion totale, IA (1 = oui, 0 = non)"),
    "ai_calcif_burden": ("Calcification burden, AI (DeepCORO-JEPA: sum of segment probabilities)",
                         "Fardeau de calcification, IA (DeepCORO-JEPA : somme des probabilités par segment)"),
    "ai_thrombus_any": ("Thrombus, AI (DeepCORO-JEPA; 1 = yes, 0 = no)", "Thrombus, IA (1 = oui, 0 = non)"),
}
CATEGORIES = {"low": "Low", "intermediate": "Intermediate", "high": "High"}
NOTES = ("Probabilities are TabPFN model outputs (VentricAI V11), not calibrated risks. Low: below "
         "the rule-out threshold (sensitivity >= 90 %); high: at or above the rule-in threshold "
         "(specificity >= 90 %); thresholds from MHI development out-of-fold predictions.")


def category(probability: float, thresholds: dict) -> str:
    if probability < thresholds["se90_rule_out"]:
        return "low"
    if probability >= thresholds["sp90_rule_in"]:
        return "high"
    return "intermediate"


def json_result(logic, registry, preds: dict, values: dict, ai: dict) -> dict:
    """What the earlier versions wrote for these probabilities, inputs and AI values."""
    by_column = logic.model_values(values, ai)
    form = logic.form_fields()
    entries = [{
        "id": o.model,
        "outcome": o.outcome,
        "label": o.en,
        "probability": preds[o.model],
        "category": category(preds[o.model], o.thresholds),
        "thresholds": {k: round(v, 6) for k, v in o.thresholds.items()},
        "missingInputs": [f for f in form if any(c in o.inputs and math.isnan(by_column[c]) for c in logic.columns(f))],
    } for o in registry]
    diagnosis = f"{logic.NAME}: " + "; ".join(
        f"{o.en}: {CATEGORIES[category(preds[o.model], o.thresholds)].lower()} ({preds[o.model]:.1%})"
        for o in registry) + " | research use only, not a clinical decision tool"
    high = [o for o in registry if category(preds[o.model], o.thresholds) == "high"]
    missing = [n for n in form if all(math.isnan(by_column[c]) for c in logic.columns(n))]
    en, fr = [], []
    if high:
        en.append("At or above the rule-in threshold: " + ", ".join(o.en for o in high) + ".")
        fr.append("Au-dessus du seuil d'inclusion : " + ", ".join(o.fr for o in high) + ".")
    else:
        en.append("No outcome at or above its rule-in threshold.")
        fr.append("Aucune issue au-dessus de son seuil d'inclusion.")
    if missing:
        en.append("Not entered (scored as missing): " + ", ".join(LABELS[m][0] for m in missing) + ".")
        fr.append("Non saisi (traité comme manquant) : " + ", ".join(LABELS[m][1] for m in missing) + ".")
    en.append("Research use only: do not change management on the basis of these outputs.")
    fr.append("Usage en recherche seulement : ne pas modifier la prise en charge sur la base de ces résultats.")
    result = {
        "diagnosis": diagnosis,
        "predictions": {
            "stage": logic.STAGE,
            "outcomes": entries,
            "inputs": {n: (None if math.isnan(values[n]) else values[n]) for n in form},
            "notes": NOTES,
        },
        "modelRecommendations": {"en": " ".join(en), "fr": " ".join(fr), "presentable": True},
    }
    if logic.STAGE == "pre":
        result["predictions"]["aiInputs"] = {
            "values": {c: (None if math.isnan(v) else round(v, 6)) for c, v in sorted(ai["values"].items())},
            "sources": {r: dict(sorted(v.items())) for r, v in sorted(ai["sources"].items())},
            "warnings": list(ai["warnings"]),
        }
    return result
