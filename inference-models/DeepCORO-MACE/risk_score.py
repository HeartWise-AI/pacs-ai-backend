"""The combined one-year risk score of DeepCORO-MACE (1.1.0): one number from three of the stored probabilities, its
risk group, and every sentence that states it. Pure Python (no torch).

`risk_score` is the only place the score is computed: a new result stores what it returns, and a result stored by
1.0.x, which has no `riskScore`, gets the same value from its stored probabilities.
"""
from __future__ import annotations

OUTCOMES = ("urgentRevascularization", "nonFatalMyocardialInfarction", "completeCoronaryOcclusion")
CUTOFF_LOW, CUTOFF_HIGH = 0.22, 0.52

# 262 validation exams (run 11zt0zl5, epoch 18). Event: any of the three outcomes within one year.
VALIDATION_N, VALIDATION_EVENTS, VALIDATION_RATE = 262, 75, 29
# exams and exams with an event, by group; the percentage shown is the rate, or the NPV for the low group
# (rounded so that it is never better than what was measured: 89.5 -> 89, 62.5 -> 62).
GROUPS = {"low": (152, 16, 89), "intermediate": (62, 29, 47), "high": (48, 30, 62)}
# experimental subscores: names, validation AUROC and exams with the outcome
SUBSCORES = {
    "urgentRevascularization": ("Urgent revascularization", "Revascularisation urgente", 0.77, 61),
    "nonFatalMyocardialInfarction": ("Non-fatal myocardial infarction", "Infarctus du myocarde non fatal", 0.78, 21),
    "completeCoronaryOcclusion": ("Complete coronary occlusion", "Occlusion coronaire complète", 0.85, 20),
    "compositeMace": ("Composite MACE", "MACE composite", 0.69, 105),
}

GROUP_NAMES = {
    "low": {"en": "Low risk", "fr": "Risque faible"},
    "intermediate": {"en": "Intermediate risk", "fr": "Risque intermédiaire"},
    "high": {"en": "High risk", "fr": "Risque élevé"},
}
OUTCOME_TEXT = {
    "en": "urgent revascularization, infarction or complete coronary occlusion within 1 year",
    "fr": "revascularisation urgente, infarctus ou occlusion coronaire complète à 1 an",
}
CAUTION = {
    "en": ("Research use only. The cut-offs were chosen and measured on the same 262 validation exams, with no "
           "independent test. The cohort left out patients without a readmission date, so these rates are probably "
           "higher than in everyday patients."),
    "fr": ("Usage en recherche seulement. Les seuils ont été choisis et mesurés sur les mêmes 262 examens de "
           "validation, sans test indépendant. La cohorte excluait les patients sans date de réadmission\u00a0: ces taux "
           "sont probablement plus élevés qu'en pratique courante."),
}


def risk_group(value: float) -> str:
    return "low" if value < CUTOFF_LOW else "intermediate" if value < CUTOFF_HIGH else "high"


def risk_score(primary: dict) -> dict:
    """`predictions.riskScore` from `predictions.primary`, whose probabilities have 3 decimals."""
    p_revascularization, p_infarction, p_occlusion = (float(primary[key]["probability"]) for key in OUTCOMES)
    value = round(1 - (1 - p_revascularization) * (1 - p_infarction) * (1 - p_occlusion), 3)
    group = risk_group(value)
    n, events, _ = GROUPS[group]
    return {
        "name": "Combined risk score",
        "value": value,
        "group": group,
        "cutoffs": {"low": CUTOFF_LOW, "high": CUTOFF_HIGH},
        "outcomes": list(OUTCOMES),
        "validation": {"groupN": n, "groupEvents": events, "n": VALIDATION_N, "events": VALIDATION_EVENTS},
    }


def percent(value: int, lang: str) -> str:
    return f"{value}\u00a0%" if lang == "fr" else f"{value}%"


def decimals(value: float, digits: int, lang: str) -> str:
    text = f"{value:.{digits}f}"
    return text.replace(".", ",") if lang == "fr" else text


def shown(value: float, lang: str) -> str:
    """The combined score with two decimals, or three where two would read as another group: 0.519 is never "0.52"."""
    return decimals(value, 2 if risk_group(round(value, 2)) == risk_group(value) else 3, lang)


def shown_subscore(value: float, lang: str) -> str:
    """Two decimals, or three under 0.01."""
    return decimals(value, 2 if value >= 0.01 else 3, lang)


def line(group: str, lang: str) -> str:
    """"High risk: urgent revascularization, infarction or complete coronary occlusion within 1 year"."""
    colon = "\u00a0: " if lang == "fr" else ": "
    return GROUP_NAMES[group][lang] + colon + OUTCOME_TEXT[lang]


def rate(group: str, lang: str) -> str:
    """"PPV 62%", "NPV 89%", or the rate alone for the intermediate group."""
    word = {"low": {"en": "NPV ", "fr": "VPN "}, "high": {"en": "PPV ", "fr": "VPP "}}.get(group, {"en": "", "fr": ""})
    return word[lang] + percent(GROUPS[group][2], lang)


def counts(group: str, lang: str) -> str:
    """"30 of 48 exams in this group had one of these events"."""
    n, events, _ = GROUPS[group]
    if group == "low":
        return (f"{n - events} examens sur {n} de ce groupe n'ont eu aucun de ces événements" if lang == "fr"
                else f"{n - events} of {n} exams in this group had none of these events")
    return (f"{events} examens sur {n} de ce groupe ont eu un de ces événements" if lang == "fr"
            else f"{events} of {n} exams in this group had one of these events")


def evidence(group: str, lang: str) -> str:
    """"In validation, 30 of 48 exams in this group had one of these events (PPV 62%)"."""
    return ("En validation, " if lang == "fr" else "In validation, ") + f"{counts(group, lang)} ({rate(group, lang)})"
