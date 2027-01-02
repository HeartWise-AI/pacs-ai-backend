"""The sentences DeepCORO-MACE 1.0.x wrote in its JSON result, kept so /inference/render-report still draws results
stored by those versions. Only used to check a stored result; new results are written by logic.py.
"""
from __future__ import annotations


def diagnosis_text(preds: dict[str, float]) -> str:
    composite = preds["mace_binary"]
    return (
        "DeepCORO-MACE: one-year composite MACE research score = "
        f"{composite:.3f} | not a clinical diagnosis"
    )


def recommendations(preds: dict[str, float]) -> dict[str, object]:
    composite = preds["mace_binary"]
    return {
        "en": (
            f"<strong>Composite one-year MACE research score: {composite:.3f}.</strong> "
            "Use for research demonstration only. This sigmoid output is not a calibrated "
            "clinical probability. It is derived from coronary angiography alone and must "
            "not change monitoring, treatment, or discharge decisions. Assess the patient "
            "with validated clinical tools and clinician review."
        ),
        "fr": (
            f"<strong>Score de recherche du MACE composite à un an : {composite:.3f}.</strong> "
            "Utiliser uniquement à des fins de démonstration en recherche. Cette sortie "
            "sigmoïde n'est pas une probabilité clinique étalonnée. Elle est dérivée de la "
            "coronarographie seule et ne doit pas modifier la surveillance, le traitement "
            "ou le congé. Évaluer le patient avec des outils cliniques validés et une "
            "révision médicale."
        ),
        "presentable": True,
    }
