"""Structured echo report: sections in standard echo order, measured SR values first, then AI
estimates, and a conclusion that lists only positive, actionable findings by structure.

Pure functions, no model and no I/O except reading the thresholds file. The same module is used
by PanEcho, EchoAlign (model HTML report) and CardioAgent (chat summary); the PACS-AI viewer has
a TypeScript port. Cut-offs, routing and wording live in ``echo_report_thresholds.json``
(versioned, with literature references); change them there, not here.

Inputs:
- ``measured``: the ``echo-sr-measurements/1`` result (study-service pseudo-model) or ``None``.
  ``MEASURED_NOT_READ`` when the study has measured values that were not read.
- ``model`` + ``result``: the stored JSON result of PanEcho (1.1.x/1.2.x) or EchoAlign (0.1.x).
- ``sex``: 'male', 'female' or None (sex-specific cut-offs use the male values when unknown).

Rules:
- Each SR measurement goes to a section by its Finding Site (``srRouting``).
- Measured abnormalities use guideline cut-offs (``measuredRules``). AI findings are positive at
  the model's released or calibrated threshold (``aiRules``).
- Precedence per finding (concept): when the SR has a value for it, the measured grading wins.
  Measured positive and AI negative: the measured line notes the discordance. Measured normal and
  AI positive: no conclusion line; the section carries a discordance note.
- Conclusion order: structures in echo order; within a structure measured lines, then AI lines.
- The conclusion names only the sources that contributed to it (``conclusionSources``): "measured" when at least one
  measured value was compared with a cut-off (``measuredRules``), "ai" when the model ran and at least one AI rule was
  evaluated. A measured value without a cut-off is shown in its section and does not count. When neither
  contributed, nothing was assessed and the report says so.
- "No abnormality" is only said of values that were read: when the measured values or some AI results could not be read,
  the report says "not assessed" in its place and names what is missing (``incompleteText``).
- One validation step (``read_inputs``) comes first; everything after it uses only what it returned. "No abnormality"
  also needs that no section shows an abnormal result: an AI result that the measured values overrule, or an EchoAlign
  stenosis grade that its classifier does not call, is named in its section and the conclusion points to it.
"""

from __future__ import annotations

import json
import math
import os
import re
from numbers import Real
from typing import Any, Dict, Iterable, List, Mapping, NamedTuple, Optional, Tuple

SCHEMA = "echo-structured-report/1"
_HERE = os.path.dirname(os.path.abspath(__file__))
_DEFAULT_PATHS = (
    os.path.join(_HERE, "..", "data", "echo_report_thresholds.json"),
    os.path.join(_HERE, "echo_report_thresholds.json"),
)
_CONFIG_CACHE: Dict[str, Dict[str, Any]] = {}

MODEL_PANECHO = "PanEcho"
MODEL_ECHOALIGN = "EchoAlign"
# Passed as ``measured`` when the study has, or may have, measured values that were not read.
MEASURED_NOT_READ: Mapping[str, Any] = {"notRead": True}


def load_config(path: Optional[str] = None) -> Dict[str, Any]:
    candidates = [path] if path else list(_DEFAULT_PATHS)
    for candidate in candidates:
        if candidate and os.path.exists(candidate):
            real = os.path.realpath(candidate)
            if real not in _CONFIG_CACHE:
                with open(real, "r", encoding="utf-8") as fp:
                    _CONFIG_CACHE[real] = json.load(fp)
            return _CONFIG_CACHE[real]
    raise FileNotFoundError("echo_report_thresholds.json not found")


def model_family(model_name: Optional[str]) -> Optional[str]:
    name = (model_name or "").casefold()
    if name.startswith("echoalign"):
        return MODEL_ECHOALIGN
    if name.startswith("panecho"):
        return MODEL_PANECHO
    return None


def normalize_sex(sex: Any) -> Optional[str]:
    text = str(sex or "").strip().casefold()
    if text in {"m", "male", "man", "homme", "h"}:
        return "male"
    if text in {"f", "female", "woman", "femme"}:
        return "female"
    return None


# ---------------------------------------------------------------------------------------------
# Formatting
# ---------------------------------------------------------------------------------------------


def _finite(value: Any) -> Optional[float]:
    if isinstance(value, bool):
        return None
    try:
        number = float(value)
    except (TypeError, ValueError, OverflowError):
        return None
    return number if math.isfinite(number) else None


def _probability(value: Any) -> Optional[float]:
    number = _finite(value)
    return number if number is not None and 0.0 <= number <= 1.0 else None


def format_number(value: float, digits: int, lang: str = "en") -> str:
    text = f"{value:.{digits}f}"
    return text.replace(".", ",") if lang == "fr" else text


def format_value(value: float, unit: Optional[str], digits: int, lang: str = "en") -> str:
    unit = (unit or "").strip()
    text = format_number(value, digits, lang)
    if not unit:
        return text
    return f"{text} {unit}"


def format_percent(probability: Optional[float]) -> Optional[str]:
    if probability is None:
        return None
    pct = probability * 100.0
    if 0 < pct < 1:
        return "<1 %"
    return f"{round(pct):d} %"


def _digits_for(unit: str) -> int:
    if unit in {"m/s", "cm", "cm2", "cm²", "m²"}:
        return 2
    if unit in {"%", "mmHg", "ml", "mL", "ms", "1/min", "l/min"}:
        return 0
    return 1


def _unit_display(unit: Any) -> str:
    unit = str(unit or "")
    return {"cm2": "cm²", "ml": "mL", "ml/m2": "mL/m²", "m2": "m²", "(l/min)/m2": "L/min/m²", "l/min": "L/min"}.get(unit, unit)


# ---------------------------------------------------------------------------------------------
# SR routing by Finding Site
# ---------------------------------------------------------------------------------------------


def route_sr_measurement(entry: Mapping[str, Any], cfg: Optional[Mapping[str, Any]] = None) -> Optional[str]:
    """Section id of one echo-sr measurement, or None when it is not shown (patient data)."""
    cfg = cfg or load_config()
    routing = cfg["srRouting"]
    site = str(entry.get("site") or "").strip().casefold()
    name = str(entry.get("measurement") or "").strip().casefold()
    for override in routing.get("measurementOverrides", []):
        if override["contains"] in name and (not override.get("site") or override["site"] == site):
            return override["section"]
    if site in routing["sites"]:
        return routing["sites"][site]
    for pattern in routing.get("sitePatterns", []):
        if pattern["contains"] in site:
            return pattern["section"]
    if site in routing.get("ignoredSites", []) or not site:
        return None
    return "other"


def _measurement_label(entry: Mapping[str, Any]) -> str:
    label = str(entry.get("measurement") or "")
    qualifiers = [str(entry[k]) for k in ("method", "flowDirection", "cardiacPhase", "mode", "view") if entry.get(k)]
    site = str(entry.get("site") or "")
    generic = {"peak velocity", "peak gradient", "mean gradient", "velocity time integral", "diameter",
               "cardiovascular orifice area", "cardiovascular orifice diameter", "pressure half-time",
               "deceleration time", "volume flow", "flow radius", "alias velocity", "stroke volume",
               "cardiac output", "cardiac index", "peak tissue velocity", "mean velocity",
               "peak instantaneous flow rate", "acceleration time", "deceleration slope",
               "acceleration slope", "ejection time", "stroke index", "area", "distance"}
    if label.casefold() in generic and site:
        label = f"{site} {label[0].lower()}{label[1:]}"
    if qualifiers:
        label = f"{label} ({', '.join(qualifiers)})"
    return label


# ---------------------------------------------------------------------------------------------
# Measured metrics and rules
# ---------------------------------------------------------------------------------------------


def _is_regurgitant(entry: Mapping[str, Any]) -> bool:
    return "regurg" in str(entry.get("flowDirection") or "").casefold()


def _metric_from_measurements(spec: Mapping[str, Any], measurements: List[Mapping[str, Any]]) -> Optional[Dict[str, Any]]:
    sites = [s.casefold() for s in spec.get("site", [])]
    names = [n.casefold() for n in spec.get("measurement", [])]
    prefix = str(spec.get("measurementPrefix") or "").casefold()
    found = []
    for entry in measurements:
        site = str(entry.get("site") or "").casefold()
        name = str(entry.get("measurement") or "").casefold()
        if sites and site not in sites:
            continue
        if names and name not in names:
            continue
        if prefix and not name.startswith(prefix):
            continue
        if not names and not prefix:
            continue
        if spec.get("antegrade") and _is_regurgitant(entry):
            continue
        if spec.get("regurgitantJet") and (
                not _is_regurgitant(entry) or "pulsed" in str(entry.get("mode") or "").casefold()
                or "proximal isovelocity" in str(entry.get("method") or "").casefold()):
            continue
        if _finite(entry.get("value")) is None:
            continue
        found.append(entry)
    phases = [p.casefold() for p in spec.get("cardiacPhase", [])]
    if phases:
        # The phase decides what an entry measures (RV S' is the systolic tissue velocity); SR order must not.
        phased = [e for e in found if str(e.get("cardiacPhase") or "").casefold() in phases]
        found = phased or [e for e in found if not e.get("cardiacPhase")]
    if not found:
        return None
    chosen = None
    for word in spec.get("prefer", []):
        matching = [e for e in found if word in str(e.get("method") or "").casefold()]
        if matching:
            chosen = matching[0]
            break
    if chosen is None:
        chosen = max(found, key=lambda e: float(e["value"])) if spec.get("max") else found[0]
    return {"value": float(chosen["value"]), "method": chosen.get("method")}


def measured_metrics(measured: Optional[Mapping[str, Any]], cfg: Optional[Mapping[str, Any]] = None) -> Dict[str, Dict[str, Any]]:
    """Graded values read from an echo-sr-measurements result: {metric: {value, unit, label, digits, method}}."""
    cfg = cfg or load_config()
    if not isinstance(measured, Mapping):
        return {}
    summary = measured.get("summary") if isinstance(measured.get("summary"), Mapping) else {}
    measurements = [m for m in measured.get("measurements") or [] if isinstance(m, Mapping)]
    out: Dict[str, Dict[str, Any]] = {}
    for metric, spec in cfg["metrics"].items():
        if metric == "comment":
            continue
        found = None
        if spec.get("summary"):
            item = summary.get(spec["summary"])
            if isinstance(item, Mapping) and _finite(item.get("value")) is not None:
                found = {"value": float(item["value"]), "method": item.get("method")}
        else:
            found = _metric_from_measurements(spec, measurements)
        if found is None:
            continue
        value = found["value"] * float(spec.get("scale", 1.0))
        if spec.get("abs"):
            value = abs(value)
        out[metric] = {"value": value, "unit": spec.get("unit", ""), "label": spec["label"],
                       "digits": spec.get("digits", 1), "method": found.get("method")}
    for metric, spec in cfg.get("derivedMetrics", {}).items():
        if metric == "comment":
            continue
        if spec.get("prefer") and spec["prefer"] in out:
            base = out[spec["prefer"]]
            out[metric] = {**base, "label": spec["label"], "unit": spec["unit"], "digits": spec["digits"]}
            continue
        if spec.get("maxOf"):
            parts = [(m, out[m]) for m in spec["maxOf"] if m in out]
            if parts:
                name, best = max(parts, key=lambda p: p[1]["value"])
                out[metric] = {"value": best["value"], "unit": spec["unit"], "label": best["label"],
                               "digits": spec["digits"], "method": None, "from": name}
            continue
        num, den = out.get(spec.get("numerator", "")), out.get(spec.get("denominator", ""))
        if num and den and den["value"] > 0:
            out[metric] = {"value": num["value"] / den["value"], "unit": spec["unit"], "label": spec["label"],
                           "digits": spec["digits"], "method": None, "derived": True}
    return out


def _cuts(rule: Mapping[str, Any], sex: Optional[str]) -> List[float]:
    cuts = rule.get("cuts") or {}
    if "any" in cuts:
        return list(cuts["any"])
    return list(cuts.get(sex or "male") or cuts.get("male") or [])


def grade_value(rule: Mapping[str, Any], value: float, sex: Optional[str], digits: Optional[int] = None) -> int:
    """0 when normal, else the 1-based level of the most severe cut crossed.

    The value is compared as displayed (rounded to ``digits``), the way it is read clinically.
    """
    if digits is not None:
        value = round(value, digits)
    level = 0
    for index, cut in enumerate(_cuts(rule, sex)):
        compare = rule.get("compare")
        crossed = (
            (compare == "gt" and value > cut) or (compare == "ge" and value >= cut)
            or (compare == "lt" and value < cut) or (compare == "le" and value <= cut)
        )
        if crossed:
            level = index + 1
    return level


def _metric_text(metric: Mapping[str, Any], lang: str) -> str:
    text = f"{metric['label'][lang]} {format_value(metric['value'], metric.get('unit'), metric.get('digits', 1), lang)}"
    if metric.get("method"):
        text += f" ({metric['method']})"
    return text


def _as_values_text(measured: Mapping[str, Any], lang: str) -> str:
    summary = measured.get("summary") or {}
    parts = []
    for key, label, digits, unit in (("avVmax", "Vmax", 2, "m/s"), ("avMeanGradient", "MG" if lang == "en" else "GM", 0, "mmHg"),
                                     ("ava", "AVA" if lang == "en" else "SVA", 2, "cm²")):
        item = summary.get(key)
        value = _finite(item.get("value")) if isinstance(item, Mapping) else None
        if value is not None:
            parts.append(f"{label} {format_value(value, unit, digits, lang)}")
    return ", ".join(parts)


def measured_findings(measured: Optional[Mapping[str, Any]], sex: Optional[str] = None,
                      cfg: Optional[Mapping[str, Any]] = None) -> List[Dict[str, Any]]:
    """One entry per measured rule whose value is available: positive or not, with its wording."""
    cfg = cfg or load_config()
    if not isinstance(measured, Mapping):
        return []
    metrics = measured_metrics(measured, cfg)
    findings: List[Dict[str, Any]] = []
    for rule in cfg["measuredRules"]:
        base = {"ruleId": rule["id"], "concept": rule["concept"], "structure": rule["structure"], "ref": rule.get("ref")}
        if rule["metric"] == "asGrading":
            grading = measured.get("asGrading")
            if not isinstance(grading, Mapping) or not grading.get("grade"):
                continue
            grade = str(grading["grade"])
            level = {"mild": 1, "moderate": 2, "severe": 3}.get(grade, 0)
            discordant = bool(grading.get("discordant"))
            texts = {}
            for lang in ("en", "fr"):
                parts = []
                if level:
                    parts.append(rule["labels"][level - 1][lang])
                if discordant:
                    parts.append(rule["discordantLabel"][lang])
                texts[lang] = "; ".join(parts)
            findings.append({**base, "positive": bool(level or discordant), "level": level, "discordantGrading": discordant,
                             "label": texts,
                             "values": {lang: _as_values_text(measured, lang) for lang in ("en", "fr")},
                             "gradeLabel": {"en": grading.get("label"), "fr": grading.get("labelFr") or grading.get("label")}})
            continue
        metric = metrics.get(rule["metric"])
        if metric is None:
            continue
        level = grade_value(rule, metric["value"], sex, metric.get("digits"))
        findings.append({**base, "positive": level > 0, "level": level,
                         "label": rule["labels"][level - 1] if level else None,
                         "values": {lang: _metric_text(metric, lang) for lang in ("en", "fr")},
                         "value": metric["value"], "unit": metric.get("unit")})
    return findings


# ---------------------------------------------------------------------------------------------
# The one validation step: what the report is built from
# ---------------------------------------------------------------------------------------------


class Reading(NamedTuple):
    """What ``read_inputs`` read. The report is built from these values only: each one has the type, the range and the
    name that its model can store, and what is not so is left out and named in ``ai_unread`` or ``measured_unread``."""

    result: Dict[str, Any]
    measured: Optional[Dict[str, Any]]
    skip: Optional[Dict[str, Any]]
    ai_unread: List[str]
    measured_unread: List[str]


def _number(value: Any) -> Optional[float]:
    """A finite number that is stored as one (not a text or a yes/no)."""
    return _finite(value) if isinstance(value, Real) else None


def _estimate(value: Any, unit: Optional[str]) -> Optional[float]:
    """A finite number and, for a percentage, one from 0 to 100. Other quantities have no range that all readings keep."""
    number = _number(value)
    return None if number is None or unit == "%" and not 0.0 <= number <= 100.0 else number


def _chance(value: Any) -> Optional[float]:
    return _probability(value) if isinstance(value, Real) else None


def _distribution(values: Any, size: int) -> Optional[List[float]]:
    """The probabilities of all the classes of an output: as many as there are classes, and 1 together."""
    if not isinstance(values, (list, tuple)) or len(values) != size:
        return None
    read = [_chance(value) for value in values]
    return read if None not in read and abs(sum(read) - 1.0) <= 0.02 else None


def _is_name(value: Any) -> bool:
    return isinstance(value, str) and bool(value.strip())


NOT_SIGNIFICANT_AS = "No significant AS suspected"
_CALIBRATED = " (MHI-calibrated"


def _read_stenosis(rule: Mapping[str, Any], label: Any, screening: Any, unread: List[str]) -> Tuple[Optional[str], Dict[str, Any]]:
    """(calibrated label or None, the screening values that are shown). Before 1.1.3 there is no calibrated label and the
    stenosis is not judged by this report."""
    known = [*rule["positiveLabels"], NOT_SIGNIFICANT_AS]
    name = "diagnosis." + rule["key"]
    label = label if isinstance(label, str) else ""
    from_text = next((k for k in sorted(known, key=len, reverse=True) if label.startswith(k + _CALIBRATED)), None)
    if from_text is None and label != "None" and not label.startswith("Screening score, not a diagnosis"):
        # Also the "Severe" and "Mild|Moderate" of up to 1.1.1: a call that this report has no line for.
        unread.append(name)
    if screening is None:
        return from_text, {}
    if not isinstance(screening, Mapping):
        unread.append("asScreening")
        return from_text, {}
    shown: Dict[str, Any] = {key: _chance(screening.get(key)) for key in ("pAny", "pSevere")}
    unread += [f"asScreening.{key}" for key, value in shown.items() if value is None]
    if isinstance(screening.get("note"), Mapping) and all(_is_name(screening["note"].get(lang)) for lang in ("en", "fr")):
        shown["note"] = dict(screening["note"])
    calibrated = screening.get("calibrated")
    if calibrated is None and from_text is None:
        return None, shown
    stored = calibrated.get("label") if isinstance(calibrated, Mapping) else None
    stored = stored if isinstance(stored, str) and stored in known else None
    cut = _chance(calibrated.get("anyThreshold")) if isinstance(calibrated, Mapping) else None
    # Both say the same. When they do not, the one that calls the stenosis is kept, beside "not read".
    called = next((k for k in (stored, from_text) if k in rule["positiveLabels"]), stored or from_text)
    if stored != from_text or (called == NOT_SIGNIFICANT_AS and None not in (cut, shown["pAny"]) and shown["pAny"] > cut + 1e-4):
        unread.append("asScreening.calibrated")
    return called, shown


def _read_panecho(result: Mapping[str, Any], cfg: Mapping[str, Any], unread: List[str]) -> Dict[str, Any]:
    predictions, stored = result.get("predictions"), result.get("binaryProbabilities")
    if not isinstance(predictions, Mapping):
        unread.append("predictions")
        predictions = {}
    labels = result.get("diagnosis")
    if isinstance(labels, str):
        try:
            labels = json.loads(labels)
        except (ValueError, RecursionError):
            labels = None
    if not isinstance(labels, Mapping):
        unread.append("diagnosis")
        labels = {}
    # 1.1.4 and later store a report and the probabilities of the yes/no outputs. Before, there is neither.
    if stored is not None and not isinstance(stored, Mapping) or stored is None and (
            "structuredReport" in result or "reportNotAssessed" in result):
        unread.append("binaryProbabilities")
    stored = stored if isinstance(stored, Mapping) else None
    values: Dict[str, Any] = {}
    names: Dict[str, str] = {}
    binary: Dict[str, float] = {}
    screening: Optional[Dict[str, Any]] = None
    for rule in cfg["aiRules"][MODEL_PANECHO]:
        key, kind, label = rule["key"], rule["kind"], labels.get(rule["key"])
        if kind == "regression":
            number = _estimate(predictions.get(key), rule.get("unit"))
            if number is None:
                unread.append(f"predictions.{key}")
            else:
                values[key] = number
        elif kind == "multiclass":
            chances = _distribution(predictions.get(key), len(rule["classes"]))
            if chances is None:
                unread.append(f"predictions.{key}")
            else:
                values[key] = chances
            if not isinstance(label, str) or label not in rule["classes"]:
                unread.append(f"diagnosis.{key}")
                continue
            names[key] = label
            # The label is the most probable class: one that is not a finding cannot stand beside a finding.
            if chances and label not in rule["positive"] and any(
                    chance > chances[rule["classes"].index(label)] + 1e-6 and name in rule["positive"]
                    for name, chance in zip(rule["classes"], chances)):
                unread.append(f"diagnosis.{key}")
        elif kind == "binary":
            if isinstance(label, str) and label in rule["labels"]:
                names[key] = label
            else:
                unread.append(f"diagnosis.{key}")
            if stored is None:
                continue
            chance = _chance(stored.get(key))
            if chance is None:
                unread.append(f"binaryProbabilities.{key}")
                continue
            binary[key] = chance
            chance = chance if rule["positiveIndex"] == 1 else 1.0 - chance
            if names.get(key, rule["positiveLabel"]) != rule["positiveLabel"] and chance > 0.5 + 1e-6:
                unread.append(f"diagnosis.{key}")
        elif kind == "asCalibrated":
            called, screening = _read_stenosis(rule, label, result.get("asScreening"), unread)
            if called is not None:
                screening["calibrated"] = {"label": called}
            chances = _distribution(predictions.get(key), 3)
            if chances is None:
                unread.append(f"predictions.{key}")
            else:
                values[key] = chances
    shown = [(spec["key"], spec.get("unit")) for spec in cfg["aiDisplay"][MODEL_PANECHO]]
    for key, unit in [*shown, ("Aortic valve peak velocity", "m/s"), ("Aortic valve peak velocity (uncorrected)", "m/s")]:
        if key in values or key in names:
            continue
        if unit is not None and key in predictions:
            number = _estimate(predictions[key], unit)
            if number is None and unit == "%" and _estimate(-(_number(predictions[key]) or 0.0), unit):
                number = _number(predictions[key])  # a strain may be negative; it is shown and no rule reads it
            if number is None:
                unread.append(f"predictions.{key}")
                continue
            values[key] = number
        if unit is not None and isinstance(labels.get(key), str):
            names[key] = labels[key]
    return {"predictions": values, "diagnosis": names, "binaryProbabilities": binary, "asScreening": screening or None}


def _read_head(head: Any, kind: str, grades: Optional[List[str]], unit: Optional[str]) -> Tuple[Optional[Dict[str, Any]], bool]:
    """(the part of one EchoAlign output that can be read, whether that is all of it)."""
    if not isinstance(head, Mapping) or head.get("type") != kind:
        return None, False
    if kind == "regression":
        number = _estimate(head.get("value"), unit)
        return (None, False) if number is None else ({"type": kind, "value": number, "unit": str(head.get("unit") or "")}, True)
    if kind == "classification":
        called, chance, cut = head.get("called"), _chance(head.get("probability")), _chance(head.get("threshold"))
        if not isinstance(called, bool):
            return None, False
        agrees = None not in (chance, cut) and (chance >= cut if called else chance <= cut)
        return {"type": kind, "called": called, "probability": chance, "threshold": cut}, agrees
    grade, stored = head.get("grade"), head.get("probabilities")
    if not isinstance(grade, str) or grade not in (grades or []):
        return None, False
    chances = _distribution([stored.get(g) for g in grades], len(grades)) if isinstance(stored, Mapping) and len(stored) == len(grades) else None
    return {"type": kind, "grade": grade, "probabilities": dict(zip(grades, chances)) if chances else None}, chances is not None


def _read_echoalign(result: Mapping[str, Any], cfg: Mapping[str, Any], unread: List[str], every_head: bool) -> Dict[str, Any]:
    predictions = result.get("predictions")
    predictions = predictions if isinstance(predictions, Mapping) else {}
    stored = predictions.get("allHeads")
    if not isinstance(stored, Mapping) or not stored:
        # Every release stores allHeads. Without it only the few key heads are left, which say nothing of the others.
        unread.append("predictions.allHeads")
        stored = predictions.get("keyHeads")
        stored = stored if isinstance(stored, Mapping) else {}
    rules = {rule["key"]: rule for rule in cfg["aiRules"][MODEL_ECHOALIGN]}
    expected = {key: (rule["kind"], rule.get("grades"), rule.get("unit")) for key, rule in rules.items()}
    for spec in cfg["aiDisplay"][MODEL_ECHOALIGN]:
        kind = "ordinal" if spec.get("grades") else "regression" if spec.get("unit") else "classification"
        expected.setdefault(spec["key"], (kind, spec.get("grades"), spec.get("unit")))
    expected["aortic_stenosis_grade"] = ("ordinal", cfg["asScreening"]["grades"], None)
    expected["transaortic_peak_velocity"] = ("regression", None, "m/s")
    heads: Dict[str, Any] = {}
    for key, (kind, grades, unit) in expected.items():
        if key not in stored:
            if every_head and key in rules:
                unread.append(f"predictions.allHeads.{key}")
            continue
        head, whole = _read_head(stored[key], kind, grades, unit)
        if head is not None:
            heads[key] = head
        if not whole:
            unread.append(f"predictions.allHeads.{key}")
    return {"predictions": {"allHeads": heads}}


def _read_skip(family: str, result: Mapping[str, Any], cfg: Mapping[str, Any], unread: List[str]) -> Optional[Dict[str, Any]]:
    """Why the model did not run. A skipped study has no result: one that has both is damaged."""
    predictions, selection = result.get("predictions"), result.get("viewSelection")
    for name, holder in (("", result), ("predictions.", predictions), ("viewSelection.", selection)):
        code = holder.get("skipReason") if isinstance(holder, Mapping) else None
        if code is not None and not _is_name(code):
            unread.append(f"{name}skipReason")
    skip = ai_skip(result, cfg)
    if selection is not None and (not isinstance(selection, Mapping) or selection.get("status") not in (
            [None, "skipped"] if skip else ["used", "unfiltered"])):
        unread.append("viewSelection")
    if skip is not None and isinstance(predictions, Mapping) and (
            predictions.get("allHeads") or predictions.get("keyHeads") or family == MODEL_PANECHO and set(predictions) - {"skipReason"}):
        unread.append("skipReason")
    return skip


def _read_ai(family: str, result: Any, cfg: Mapping[str, Any], every_head: bool = True
             ) -> Tuple[Dict[str, Any], Optional[Dict[str, Any]], List[str]]:
    if not family:  # a report of the measured values alone
        return {}, None, []
    if family not in (MODEL_PANECHO, MODEL_ECHOALIGN) or not isinstance(result, Mapping) or not result:
        return {}, None, ["result"]
    unread: List[str] = []
    skip = _read_skip(family, result, cfg, unread)
    ignored: List[str] = []  # a model that did not run has none of the outputs
    outputs = ignored if skip else unread
    read = (_read_panecho(result, cfg, outputs) if family == MODEL_PANECHO
            else _read_echoalign(result, cfg, outputs, every_head))
    return read, skip, unread


def _stenosis_of(summary: Mapping[str, Any]) -> Optional[Tuple[str, bool]]:
    """(grade, discordant) that echo-sr-measurements/1 gives to these values (ASE/EACVI 2017, ACC/AHA 2020)."""
    vmax, gradient, area = ((summary.get(key) or {}).get("value") for key in ("avVmax", "avMeanGradient", "ava"))
    if vmax is None and gradient is None:
        return None
    if vmax is not None and vmax >= 4.0 or gradient is not None and gradient >= 40:
        return "severe", False
    discordant = area is not None and area < 1.0
    if vmax is not None and vmax >= 3.0 or gradient is not None and gradient >= 20:
        return "moderate", discordant
    if vmax is None:
        return "none_or_mild", discordant
    return ("mild" if vmax >= 2.6 else "none"), discordant


def _unit_name(unit: Any) -> str:
    return _unit_display(unit).casefold().replace("m2", "m²")


def _wrong_units(cfg: Mapping[str, Any], entries: List[Dict[str, Any]], summary: Dict[str, Any]) -> List[str]:
    """The graded values that are not in the unit of their cut-off. They are taken out of ``entries`` and ``summary``."""
    wrong = []
    units = {spec["summary"]: spec["unit"] for spec in cfg["metrics"].values() if isinstance(spec, Mapping) and spec.get("summary")}
    for key, unit in {**units, "avVmax": "m/s", "avMeanGradient": "mmHg", "ava": "cm2"}.items():
        item = summary.get(key)
        if item and unit and _unit_name(item["unit"]) != _unit_name(unit):
            wrong.append(f"summary.{key}.unit")
            del summary[key]
    for name, spec in cfg["metrics"].items():
        if not isinstance(spec, Mapping) or spec.get("summary") or not spec.get("unit"):
            continue
        unit = _unit_name(spec.get("srUnit") or spec["unit"])
        for entry in [e for e in entries if _unit_name(e.get("unit")) != unit and _metric_from_measurements(spec, [e])]:
            wrong.append(f"measurements.{name}.unit")
            entries.remove(entry)
    return wrong


_ENTRY_TEXTS = ("site", "measurement", "unit", "method", "flowDirection", "cardiacPhase", "mode", "view")


def _read_measured(measured: Any, cfg: Mapping[str, Any], unread: List[str]) -> Optional[Dict[str, Any]]:
    """The echo-sr-measurements/1 result. It holds only measurements that have a value: a null one was lost."""
    if measured is None:
        return None
    if not isinstance(measured, Mapping) or measured.get("notRead") is True or measured.get("schema") != "echo-sr-measurements/1":
        unread.append("measured")
        return None
    entries: List[Dict[str, Any]] = []
    stored = measured.get("measurements")
    if not isinstance(stored, (list, tuple)):
        unread.append("measurements")
        stored = []
    for index, entry in enumerate(stored):
        if (isinstance(entry, Mapping) and isinstance(entry.get("measurement"), str) and _number(entry.get("value")) is not None
                and all(entry.get(key) is None or isinstance(entry[key], str) for key in _ENTRY_TEXTS)):
            entries.append(dict(entry))
        else:
            unread.append(f"measurements.{index}")
    summary: Dict[str, Any] = {}
    stored = measured.get("summary")
    if not isinstance(stored, Mapping):
        unread.append("summary")
        stored = {}
    for key, item in stored.items():
        if (isinstance(item, Mapping) and _estimate(item.get("value"), "%" if key == "lvef" else None) is not None
                and all(item.get(k) is None or isinstance(item[k], str) for k in ("unit", "method"))):
            summary[key] = {**item, "unit": item.get("unit") or ""}
        else:
            unread.append(f"summary.{key}")
    # The summary is made of the measurements: one without the other has lost something.
    if summary and not entries:
        unread.append("measurements")
    for key, sources in cfg["summarySources"].items():
        if key != "comment" and key not in summary and any(
                _metric_from_measurements(spec, entries) for spec in sources):
            unread.append(f"summary.{key}")
    unread += _wrong_units(cfg, entries, summary)
    grading = measured.get("asGrading")
    names = next(rule for rule in cfg["measuredRules"] if rule["metric"] == "asGrading")["gradeLabels"]
    read = None
    if grading is not None:
        grade = grading.get("grade") if isinstance(grading, Mapping) else None
        if isinstance(grade, str) and grade in names:
            read = {**grading, "discordant": grading.get("discordant") is True}
            texts = (("label", names[grade]["en"]), ("labelFr", names[grade]["fr"]))
            if not all(isinstance(grading.get(key), str) and grading[key].startswith(name) for key, name in texts):
                unread.append("asGrading.label")
                read["label"] = None  # never a label of another grade
            if (not isinstance(grading.get("basis"), (list, tuple)) or not all(isinstance(b, str) for b in grading["basis"])
                    or not isinstance(grading.get("avaNote"), (str, type(None)))
                    or not isinstance(grading.get("discordant"), (bool, type(None)))):
                unread.append("asGrading")
                read["basis"], read["avaNote"] = [], None
        else:
            unread.append("asGrading.grade")
    if (None if read is None else (read["grade"], read["discordant"])) != _stenosis_of(summary) and "asGrading.grade" not in unread:
        unread.append("asGrading")
    return {"measurements": entries, "summary": summary, "asGrading": read}


def read_inputs(family: str, result: Any, measured: Any, cfg: Mapping[str, Any], every_head: bool = True) -> Reading:
    """Checks everything the report relies on, once: types, names, ranges, what each version always stores, and that the
    parts agree. ``every_head=False``: an EchoAlign result may hold a part of the outputs only."""
    read, skip, ai_unread = _read_ai(family, result, cfg, every_head)
    measured_unread: List[str] = []
    values = _read_measured(measured, cfg, measured_unread)
    return Reading(read, values, skip, ai_unread, measured_unread)


# ---------------------------------------------------------------------------------------------
# AI findings and rows
# ---------------------------------------------------------------------------------------------


def _diagnosis_mapping(value: Any) -> Mapping[str, Any]:
    if isinstance(value, str):
        try:
            value = json.loads(value)
        except ValueError:
            return {}
    return value if isinstance(value, Mapping) else {}


def _parse_diagnoses(value: Any) -> Dict[str, str]:
    return {str(k): str(v) for k, v in _diagnosis_mapping(value).items() if isinstance(v, (str, int, float))}


def _panecho_parts(result: Mapping[str, Any]) -> Tuple[Dict[str, Any], Dict[str, str], Dict[str, float], Optional[Mapping[str, Any]]]:
    predictions = result.get("predictions") if isinstance(result.get("predictions"), Mapping) else {}
    diagnoses = _parse_diagnoses(result.get("diagnosis"))
    binary = result.get("binaryProbabilities") if isinstance(result.get("binaryProbabilities"), Mapping) else {}
    binary = {str(k): float(v) for k, v in binary.items() if _probability(v) is not None}
    screening = result.get("asScreening") if isinstance(result.get("asScreening"), Mapping) else None
    return dict(predictions), diagnoses, binary, screening


def _echoalign_heads(result: Mapping[str, Any]) -> Dict[str, Mapping[str, Any]]:
    predictions = result.get("predictions") if isinstance(result.get("predictions"), Mapping) else {}
    heads = predictions.get("allHeads")
    if not isinstance(heads, Mapping) or not heads:
        heads = predictions.get("keyHeads")
    return dict(heads) if isinstance(heads, Mapping) else {}


def _rule_by_id(cfg: Mapping[str, Any], rule_id: str) -> Mapping[str, Any]:
    for rule in cfg["measuredRules"]:
        if rule["id"] == rule_id:
            return rule
    raise KeyError(rule_id)


def _calibrated_as_label(diagnoses: Mapping[str, str], screening: Optional[Mapping[str, Any]], labels: Iterable[str]) -> Optional[str]:
    calibrated = (screening or {}).get("calibrated") if screening else None
    if isinstance(calibrated, Mapping) and calibrated.get("label"):
        return str(calibrated["label"])
    text = diagnoses.get("Aortic valve stenosis", "")
    for label in sorted(list(labels) + ["No significant AS suspected"], key=len, reverse=True):
        if text.startswith(label + " (MHI-calibrated"):
            return label
    return None


# Labels of PanEcho that are not a finding (models/output_class_mapping.json).
_PANECHO_NORMAL = {"normal", "none", "none|trace", "none_trace", "normal|hyperdynamic", "normal or mildly increased", "0.0"}


def ai_findings(model: str, result: Mapping[str, Any], sex: Optional[str] = None,
                cfg: Optional[Mapping[str, Any]] = None) -> List[Dict[str, Any]]:
    """Evaluated AI rules (positive or not) for one model result."""
    cfg = cfg or load_config()
    family = model_family(model) or model
    rules = cfg["aiRules"].get(family) or []
    out: List[Dict[str, Any]] = []
    if family == MODEL_PANECHO:
        predictions, diagnoses, binary, screening = _panecho_parts(result)
        for rule in rules:
            key, kind = rule["key"], rule["kind"]
            base = {"key": key, "kind": kind, "concept": rule["concept"], "structure": rule["structure"]}
            if kind == "multiclass":
                called = diagnoses.get(key)
                probs = predictions.get(key)
                if called is None:
                    continue
                positive = called in rule["positive"]
                finding = {**base, "positive": positive, "text": rule["positive"].get(called) if positive else None,
                           "probability": None, "called": called}
                if positive and isinstance(probs, list) and len(probs) == len(rule["classes"]):
                    by_class = dict(zip(rule["classes"], map(_probability, probs)))
                    # Of the called class, the one the text names; never with the milder or worse classes.
                    finding["probability"] = by_class[called]
                    also = (rule.get("alsoNamed") or {}).get(called)
                    worse = by_class.get(also["class"]) if also else None
                    # Rounded so that the cut-off does not depend on the last bits of a softmax.
                    if None not in (finding["probability"], worse) and round(worse, 6) >= also["minProbability"]:
                        finding["also"] = {"probability": worse, "en": also["en"], "fr": also["fr"]}
                out.append(finding)
            elif kind == "binary":
                called = diagnoses.get(key)
                if called is None:
                    continue
                probability = None
                if key in binary:
                    probability = binary[key] if rule["positiveIndex"] == 1 else 1.0 - binary[key]
                finding = {**base, "probability": probability, "called": called}
                if rule.get("minProbability") is not None and probability is not None:
                    # MHI site cut-off on P(positive class) (positiveIndex already applied); the model's own
                    # label uses 0.5. Rounded to the 6 decimals of the stored binaryProbabilities.
                    finding["threshold"] = float(rule["minProbability"])
                    positive = round(probability, 6) >= finding["threshold"]
                else:
                    positive = called == rule["positiveLabel"]
                out.append({**finding, "positive": positive, "text": rule["text"] if positive else None})
            elif kind == "regression":
                value = _finite(predictions.get(key))
                if value is None:
                    continue
                measured_rule = _rule_by_id(cfg, rule["rule"])
                level = grade_value(measured_rule, value, sex, rule.get("digits", 1))
                out.append({**base, "positive": level > 0, "text": measured_rule["labels"][level - 1] if level else None,
                            "value": value, "unit": rule.get("unit", ""), "digits": rule.get("digits", 1),
                            "band": rule.get("band")})
            elif kind == "asCalibrated":
                label = _calibrated_as_label(diagnoses, screening, rule["positiveLabels"])
                if label is None:
                    continue
                probability = _probability((screening or {}).get("pAny"))
                probs = predictions.get(key)
                if probability is None and isinstance(probs, list) and len(probs) == 3:
                    parts = [_probability(probs[0]), _probability(probs[2])]
                    probability = None if None in parts else sum(parts)
                positive = label in rule["positiveLabels"]
                out.append({**base, "positive": positive, "text": rule["text"].get(label) if positive else None,
                            "probability": probability, "called": label, "calibrated": True})
    elif family == MODEL_ECHOALIGN:
        heads = _echoalign_heads(result)
        for rule in rules:
            head = heads.get(rule["key"])
            if not isinstance(head, Mapping):
                continue
            kind = rule["kind"]
            base = {"key": rule["key"], "kind": kind, "concept": rule["concept"], "structure": rule["structure"]}
            if kind == "classification" and head.get("type") == "classification":
                positive = head.get("called") is True
                out.append({**base, "positive": positive, "text": rule["text"] if positive else None,
                            "probability": _probability(head.get("probability")), "threshold": _probability(head.get("threshold"))})
            elif kind == "ordinal" and head.get("type") == "ordinal":
                grade = str(head.get("grade") or "")
                probs = head.get("probabilities") if isinstance(head.get("probabilities"), Mapping) else {}
                positive = grade in rule["positive"]
                # The grade comes from the expected grade, so its own probability can be low beside a worse
                # one: the percentage is of several grades, and the line names them. No percentage without
                # both (thresholds before 2026-12-22.1 have none).
                percentage = ((rule.get("percentages") or {}).get(grade) if positive else None) or {}
                parts = [_probability(probs.get(g)) for g in percentage.get("sumOf") or []]
                out.append({**base, "positive": positive, "text": rule["positive"].get(grade) if positive else None,
                            "probability": sum(parts) if parts and None not in parts else None,
                            "probabilityOf": percentage,
                            "called": grade})
            elif kind == "regression" and head.get("type") == "regression":
                value = _finite(head.get("value"))
                if value is None:
                    continue
                measured_rule = _rule_by_id(cfg, rule["rule"])
                level = grade_value(measured_rule, value, sex, rule.get("digits", 1))
                out.append({**base, "positive": level > 0, "text": measured_rule["labels"][level - 1] if level else None,
                            "value": value, "unit": rule.get("unit", ""), "digits": rule.get("digits", 1),
                            "band": rule.get("band")})
    return out


def _pretty_class(value: str) -> str:
    return value.replace("|", " / ").replace("_", " ")


def ai_rows(model: str, result: Mapping[str, Any], cfg: Optional[Mapping[str, Any]] = None) -> List[Dict[str, Any]]:
    """Display rows of every AI output, with their section (AS screening rows excluded)."""
    cfg = cfg or load_config()
    family = model_family(model) or model
    rows: List[Dict[str, Any]] = []
    if family == MODEL_PANECHO:
        predictions, diagnoses, binary, _screening = _panecho_parts(result)
        for spec in cfg["aiDisplay"]["PanEcho"]:
            key = spec["key"]
            if key not in predictions and key not in diagnoses:
                continue
            value = predictions.get(key)
            row = {"key": key, "section": spec["section"], "label": {"en": spec["en"], "fr": spec["fr"]}}
            number = _finite(value)
            if number is not None and spec.get("unit") is not None:
                row.update({"value": number, "unit": spec.get("unit", ""), "band": spec.get("band"),
                            "display": format_value(number, spec.get("unit"), 1)})
            else:
                row["display"] = _pretty_class(diagnoses.get(key, "")) or "—"
            rows.append(row)
    elif family == MODEL_ECHOALIGN:
        heads = _echoalign_heads(result)
        for spec in cfg["aiDisplay"]["EchoAlign"]:
            head = heads.get(spec["key"])
            if not isinstance(head, Mapping):
                continue
            row = {"key": spec["key"], "section": spec["section"], "label": {"en": spec["en"], "fr": spec["fr"]}}
            if head.get("type") == "regression" and _finite(head.get("value")) is not None:
                number = float(head["value"])
                row.update({"value": number, "unit": spec.get("unit", head.get("unit", "")), "band": spec.get("band"),
                            "display": format_value(number, spec.get("unit", head.get("unit", "")), 1)})
            elif head.get("type") == "ordinal":
                row["display"] = _pretty_class(str(head.get("grade") or "—"))
            elif head.get("type") == "classification":
                row["display"] = "called" if head.get("called") else "not called"
                row["probability"] = _probability(head.get("probability"))
                row["threshold"] = _probability(head.get("threshold"))
            else:
                continue
            rows.append(row)
    return rows


def as_screening(model: str, result: Mapping[str, Any], cfg: Optional[Mapping[str, Any]] = None) -> Optional[Dict[str, Any]]:
    """AI aortic stenosis screening for the aortic valve subsection."""
    cfg = cfg or load_config()
    family = model_family(model) or model
    band = (cfg.get("asScreening") or {}).get("vmaxBand", {}).get(family)
    if family == MODEL_PANECHO:
        predictions, diagnoses, _binary, screening = _panecho_parts(result)
        probs = predictions.get("Aortic valve stenosis")
        p_severe = p_any = None
        if isinstance(probs, list) and len(probs) == 3:
            p_severe, p_mild = _probability(probs[2]), _probability(probs[0])
            p_any = None if None in (p_severe, p_mild) else min(1.0, p_mild + p_severe)
        vmax = _finite(predictions.get("Aortic valve peak velocity"))
        uncorrected = _finite(predictions.get("Aortic valve peak velocity (uncorrected)"))
        calibrated = _calibrated_as_label(diagnoses, screening, ["Significant AS likely, severe possible", "Significant AS likely"])
        if p_severe is None and vmax is None and calibrated is None:
            return None
        note = (screening or {}).get("note") if isinstance((screening or {}).get("note"), Mapping) else None
        return {"pSevere": p_severe, "pAny": p_any, "vmax": vmax, "vmaxUncorrected": uncorrected, "vmaxBand": band,
                "calibratedLabel": calibrated, "note": note}
    if family == MODEL_ECHOALIGN:
        heads = _echoalign_heads(result)
        grade = heads.get("aortic_stenosis_grade")
        classifier = heads.get("aortic_stenosis_classification")
        vmax = heads.get("transaortic_peak_velocity")
        p_severe = p_any = None
        if isinstance(grade, Mapping) and isinstance(grade.get("probabilities"), Mapping):
            p_severe = _probability(grade["probabilities"].get("severe"))
            normal = _probability(grade["probabilities"].get("normal"))
            p_any = None if normal is None else max(0.0, min(1.0, 1.0 - normal))
        out = {"pSevere": p_severe, "pAny": p_any, "grade": grade.get("grade") if isinstance(grade, Mapping) else None,
               "vmax": _finite(vmax.get("value")) if isinstance(vmax, Mapping) else None, "vmaxUncorrected": None,
               "vmaxBand": band, "calibratedLabel": None}
        if isinstance(classifier, Mapping):
            out["pModerateOrSevere"] = _probability(classifier.get("probability"))
            out["moderateOrSevereCalled"] = classifier.get("called") is True
            out["threshold"] = _probability(classifier.get("threshold"))
        if all(out.get(k) is None for k in ("pSevere", "pAny", "vmax")):
            return None
        return out
    return None


# ---------------------------------------------------------------------------------------------
# Report
# ---------------------------------------------------------------------------------------------


def _ai_text(finding: Mapping[str, Any], cfg: Mapping[str, Any], lang: str) -> str:
    strings = cfg["strings"]
    label = finding["text"][lang]
    ai = strings["aiEstimate"][lang]
    if finding["kind"] == "regression":
        value = format_value(finding["value"], finding.get("unit"), finding.get("digits", 1), lang)
        band = finding.get("band")
        if band is not None:
            value += f" ± {format_number(band, 1 if band < 10 else 0, lang)}"
        return f"{label} ({ai}: {value})"
    pct = format_percent(finding.get("probability"))
    if finding.get("calibrated"):
        parts = [ai]
        if pct:
            parts.append(("P(any AS) " if lang == "en" else "P(toute SA) ") + pct)
        parts.append("MHI-calibrated" if lang == "en" else "calibré ICM")
        return f"{label} ({', '.join(parts)})"
    parts = [ai]
    if pct:
        named = finding.get("probabilityOf")
        also = finding.get("also")
        if also:
            colon, stop = (":", ";") if lang == "en" else (" :", " ;")
            parts.append(f"{pct}{stop} {also[lang]}{colon} {format_percent(also['probability'])}")
        elif named is None:
            parts.append(pct)
        elif named.get(lang):  # never a sum that does not say what it is of
            parts.append(f"P({named[lang]}) {pct}")
    if finding.get("threshold") is not None:
        parts.append(f"{strings['threshold'][lang]} {format_percent(finding['threshold'])}")
    return f"{label} ({', '.join(parts)})"


def _ai_short(finding: Mapping[str, Any], lang: str, cfg: Mapping[str, Any]) -> str:
    return _ai_text(finding, cfg, lang)


def build_conclusion(measured: List[Dict[str, Any]], ai: List[Dict[str, Any]], cfg: Optional[Mapping[str, Any]] = None
                     ) -> Tuple[List[Dict[str, Any]], List[Dict[str, Any]]]:
    """(conclusion items, section discordance notes)."""
    cfg = cfg or load_config()
    structures = {s["id"]: s for s in cfg["structures"]}
    order = {s["id"]: i for i, s in enumerate(cfg["structures"])}
    concepts_measured: Dict[str, List[Dict[str, Any]]] = {}
    for finding in measured:
        concepts_measured.setdefault(finding["concept"], []).append(finding)
    ai_by_concept: Dict[str, List[Dict[str, Any]]] = {}
    for finding in ai:
        ai_by_concept.setdefault(finding["concept"], []).append(finding)

    items: List[Dict[str, Any]] = []
    notes: List[Dict[str, Any]] = []
    strings = cfg["strings"]
    seen: List[str] = []
    for finding in measured + ai:
        if finding["concept"] not in seen:
            seen.append(finding["concept"])
    for concept in seen:
        m = concepts_measured.get(concept, [])
        a = ai_by_concept.get(concept, [])
        ai_positive = next((f for f in a if f["positive"]), None)
        m_positive = [f for f in m if f["positive"]]
        if m_positive:
            top = max(m_positive, key=lambda f: f["level"])
            values = {lang: "; ".join(f["values"][lang] for f in m_positive if f["values"][lang]) for lang in ("en", "fr")}
            text = {}
            for lang in ("en", "fr"):
                body = top["label"][lang]
                if values[lang]:
                    body += f" ({strings['measured'][lang]}: {values[lang]})"
                if a and ai_positive is None:
                    body += f" ({strings['discordantAiNegative'][lang]})"
                text[lang] = body
            items.append({"structure": top["structure"], "concept": concept, "source": "measured", "text": text,
                          "level": top["level"], "discordant": bool(a and ai_positive is None), "ref": top.get("ref")})
        elif m and ai_positive is not None:
            measured_values = {lang: "; ".join(f["values"][lang] for f in m if f["values"][lang]) for lang in ("en", "fr")}
            note = {lang: strings["discordantMeasuredNormal"][lang].replace("{ai}", _ai_short(ai_positive, lang, cfg))
                    .replace("{measured}", measured_values[lang]) for lang in ("en", "fr")}
            notes.append({"structure": ai_positive["structure"], "section": structures[ai_positive["structure"]]["section"],
                          "concept": concept, "text": note})
        elif not m and ai_positive is not None:
            items.append({"structure": ai_positive["structure"], "concept": concept, "source": "ai",
                          "text": {lang: _ai_text(ai_positive, cfg, lang) for lang in ("en", "fr")},
                          "probability": ai_positive.get("probability"),
                          # Only beside a mild class, when the line names it too.
                          **({"moderateOrSevereProbability": ai_positive["also"]["probability"]} if ai_positive.get("also") else {})})
    items.sort(key=lambda item: (order.get(item["structure"], 99), 0 if item["source"] == "measured" else 1))
    for item in items:
        s = structures.get(item["structure"], {"en": item["structure"], "fr": item["structure"]})
        item["structureLabel"] = {"en": s["en"], "fr": s["fr"]}
        item["line"] = {lang: f"{s[lang]} — {item['text'][lang]}" for lang in ("en", "fr")}
    return items, notes


def _measured_rows(measured: Optional[Mapping[str, Any]], cfg: Mapping[str, Any]) -> Dict[str, List[Dict[str, Any]]]:
    rows: Dict[str, List[Dict[str, Any]]] = {}
    if not isinstance(measured, Mapping):
        return rows
    for entry in measured.get("measurements") or []:
        if not isinstance(entry, Mapping):
            continue
        section = route_sr_measurement(entry, cfg)
        value = _finite(entry.get("value"))
        if section is None or value is None:
            continue
        unit = _unit_display(entry.get("unit"))
        rows.setdefault(section, []).append({
            "label": _measurement_label(entry), "site": entry.get("site"), "measurement": entry.get("measurement"),
            "value": value, "unit": unit, "display": format_value(value, unit, _digits_for(unit)),
        })
    metrics = measured_metrics(measured, cfg)
    for metric, structure_section in (("lavi", "atria"), ("lvedvi", "lv")):
        item = metrics.get(metric)
        if item and item.get("derived"):
            rows.setdefault(structure_section, []).append({
                "label": f"{item['label']['en']} (computed from the SR volume and BSA)",
                "labelFr": f"{item['label']['fr']} (calculé à partir du volume et de la SC du SR)",
                "value": item["value"], "unit": item["unit"], "derived": True,
                "display": format_value(item["value"], item["unit"], item["digits"]),
            })
    return rows


def build_report(model: Optional[str], result: Optional[Mapping[str, Any]], measured: Optional[Mapping[str, Any]] = None,
                 sex: Any = None, cfg: Optional[Mapping[str, Any]] = None, earlier_wording: bool = False) -> Dict[str, Any]:
    """The structured report (JSON) for one echo AI result and the study's measured SR values.

    ``earlier_wording``: draw a result stored before ``conclusionSources`` existed as the releases of that time did
    (EchoAlign). Refused for PanEcho: up to 1.3.1 the percentage of its graded findings was of all the abnormal classes,
    so its earlier reports can only be drawn as they are stored. A result that cannot be read in full never gets the
    earlier wording, which says "no abnormality" in every case.

    ``measured``: ``MEASURED_NOT_READ`` when there are measured values and they were not read.
    ``model`` is None for a report of the measured values alone; a model without a result is one that was not read.

    Built only from what ``read_inputs`` validated. "No abnormality" needs every input read in full and no abnormal
    result in any section; ``contradiction`` checks it once more at the end and raises.
    """
    cfg = cfg or load_config()
    sex_norm = normalize_sex(sex)
    family = model_family(model) or (model or "")
    if earlier_wording and family != MODEL_ECHOALIGN:
        raise ValueError("earlier_wording is for EchoAlign results only")
    result, measured, skip, ai_unread, measured_unread = read_inputs(family, result, measured, cfg, not earlier_wording)
    m_findings = measured_findings(measured, sex_norm, cfg)
    a_findings = ai_findings(family, result, sex_norm, cfg) if family else []
    conclusion, notes = build_conclusion(m_findings, a_findings, cfg)
    m_rows = _measured_rows(measured, cfg)
    a_rows = ai_rows(family, result, cfg) if family else []
    positive_ai = {f["key"] for f in a_findings if f["positive"]}
    screening = as_screening(family, result, cfg) if family else None
    grading = measured.get("asGrading") if isinstance(measured, Mapping) else None

    sections = []
    for section in cfg["sections"]:
        sid = section["id"]
        ai_section_rows = [dict(row, flagged=row["key"] in positive_ai) for row in a_rows if row["section"] == sid]
        entry: Dict[str, Any] = {
            "id": sid, "title": {"en": section["en"], "fr": section["fr"]}, "group": section.get("group"),
            "measured": m_rows.get(sid, []), "ai": ai_section_rows,
            "notes": [n["text"] for n in notes if n["section"] == sid],
        }
        if sid == "av":
            if isinstance(grading, Mapping) and grading.get("label"):
                entry["measuredGrade"] = {"en": grading.get("label"), "fr": grading.get("labelFr") or grading.get("label"),
                                          "grade": grading.get("grade"), "discordant": bool(grading.get("discordant")),
                                          "basis": grading.get("basis"), "avaNote": grading.get("avaNote")}
            if screening:
                entry["asScreening"] = screening
        if entry["measured"] or entry["ai"] or entry["notes"] or entry.get("measuredGrade") or entry.get("asScreening"):
            sections.append(entry)
    sources = {"measured": bool(m_findings), "ai": skip is None and bool(a_findings)}
    has_measured = bool(m_findings or m_rows or any(s.get("measuredGrade") for s in sections))
    not_read = [cfg["strings"][key] for key, value in (
        ("measuredNotRead", measured_unread and not has_measured), ("measuredPartlyNotRead", measured_unread and has_measured),
        ("aiNotRead", ai_unread or family and skip is None and not a_findings)) if value]
    shown = any(_abnormal(section, cfg) for section in sections)
    report = {
        "schema": SCHEMA,
        "thresholdsVersion": cfg["version"],
        "model": family or None,
        "sex": sex_norm,
        "sexUnknown": sex_norm is None,
        # A measured value is shown or graded; an SR without a usable value is no measurement.
        "hasMeasured": has_measured,
        "sections": sections,
        "conclusion": conclusion,
        # A model that skipped the study assessed nothing: its silence is not a normal finding.
        "noAbnormality": not conclusion and skip is None and any(sources.values()) and not not_read and not shown,
        # None beside a finding: "no abnormality" must not be read there.
        "noAbnormalityText": None if conclusion else _no_abnormality_text(skip, sources, has_measured, not_read, shown, cfg),
        "conclusionSources": sources,
        "aiSkipped": skip,
    }
    if not_read:
        report["incompleteText"] = _with_reason(cfg["strings"]["incomplete"], _joined(not_read))
    problem = contradiction(report, cfg)
    if problem:
        raise ValueError(problem)
    if earlier_wording and assessed(report) and not not_read:
        return _with_earlier_wording(report, measured, cfg)
    return report


def _abnormal(section: Mapping[str, Any], cfg: Mapping[str, Any]) -> bool:
    """Whether a section shows a result that this report, or the aortic stenosis screening in it, calls abnormal."""
    grade, screening = section.get("measuredGrade") or {}, section.get("asScreening") or {}
    called = next(rule for rule in cfg["aiRules"][MODEL_PANECHO] if rule["kind"] == "asCalibrated")["positiveLabels"]
    return bool(section["notes"] or any(row["flagged"] for row in section["ai"])
                or grade.get("grade") in ("mild", "moderate", "severe") or grade.get("discordant")
                or screening.get("calibratedLabel") in called or screening.get("moderateOrSevereCalled")
                or screening.get("grade") in ("moderate", "severe"))


def contradiction(report: Mapping[str, Any], cfg: Optional[Mapping[str, Any]] = None, sections: bool = True) -> Optional[str]:
    """Why this report cannot say what it says about the absence of an abnormality, or None. ``sections=False`` leaves
    out the AI results of the sections (reports stored before thresholds 2026-12-25.3: a discordant AI result was
    only a note there)."""
    cfg = cfg or load_config()
    sources, skip, text = report["conclusionSources"], report.get("aiSkipped"), report.get("noAbnormalityText")
    if report["conclusion"]:
        return "no abnormality beside a finding" if report["noAbnormality"] is not False or text is not None else None
    strings = cfg["strings"]
    normal = [strings[key] for key in ("noAbnormality", "noAbnormalityAiOnly", "noAbnormalityMeasuredOnly")]
    partly = {lang: strings["aiNotRunMeasured"][lang].split("{reason}")[0] for lang in ("en", "fr")}
    says_normal = [any(text[lang] == n[lang] for n in normal) for lang in ("en", "fr")]
    says_partly = [text[lang].startswith(partly[lang]) for lang in ("en", "fr")]
    if says_normal != [report["noAbnormality"]] * 2 or len(set(says_partly)) != 1:
        return "the sentence and noAbnormality disagree"
    if not any(says_normal + says_partly):
        return None
    if report.get("incompleteText") is not None:
        return "no abnormality in an incomplete report"
    if (says_partly[0] and (skip is None or not sources["measured"])) or (says_normal[0] and (
            skip is not None or text != _no_abnormality_text(None, sources, report["hasMeasured"], [], False, cfg))):
        return "no abnormality from a source that did not contribute"
    shown = report["sections"] if sections else [{"notes": [], "ai": [], "measuredGrade": s.get("measuredGrade")} for s in report["sections"]]
    return "no abnormality beside an abnormal result" if any(_abnormal(s, cfg) for s in shown) else None


def ai_skip(result: Optional[Mapping[str, Any]], cfg: Optional[Mapping[str, Any]] = None) -> Optional[Dict[str, Any]]:
    """{code, reason{en, fr}} when the AI model did not run on the study (skip results: EchoAlign says so in
    ``predictions``, PanEcho in ``viewSelection``), else None."""
    cfg = cfg or load_config()
    if not isinstance(result, Mapping):
        return None
    preds = result.get("predictions") if isinstance(result.get("predictions"), Mapping) else {}
    selection = result.get("viewSelection") if isinstance(result.get("viewSelection"), Mapping) else {}
    code = next((code for code in (preds.get("skipReason"), result.get("skipReason"), selection.get("skipReason"))
                 if _is_name(code)), None)
    if code is None:
        return None
    reasons = cfg["strings"].get("skipReasons", {})
    reason = reasons.get(code) or {"en": code, "fr": code}
    return {"code": code, "reason": {"en": reason["en"], "fr": reason["fr"]}}


def _no_abnormality_text(skip: Optional[Mapping[str, Any]], sources: Mapping[str, bool], has_measured: bool,
                         not_read: List[Mapping[str, str]], shown: bool, cfg: Mapping[str, Any]) -> Dict[str, str]:
    """The sentence of a conclusion without a finding. It never names a source that did not contribute."""
    strings = cfg["strings"]
    if skip is None:
        if not_read and any(sources.values()):
            return _with_reason(strings["notAssessedReason"], _joined(not_read))
        if shown:
            return strings["abnormalNotRetained"]
        if sources["measured"]:
            return strings["noAbnormality" if sources["ai"] else "noAbnormalityMeasuredOnly"]
        return strings["noAbnormalityAiOnly" if sources["ai"] else "notAssessed"]
    if not_read:
        text = _with_reason(strings["aiNotRunMeasuredNotRead"], skip)
        return {lang: text[lang].replace("{missing}", _joined(not_read)["reason"][lang]) for lang in ("en", "fr")}
    if sources["measured"]:
        key = "aiNotRunMeasured"
    else:
        key = "aiNotRunNotGraded" if has_measured else "aiNotRun"
    return _with_reason(strings[key], skip)


def _joined(reasons: List[Mapping[str, str]]) -> Dict[str, Any]:
    return {"reason": {"en": "; ".join(r["en"] for r in reasons), "fr": " ; ".join(r["fr"] for r in reasons)}}


def _with_reason(text: Mapping[str, str], skip: Mapping[str, Any]) -> Dict[str, str]:
    return {lang: text[lang].replace("{reason}", skip["reason"][lang]) for lang in ("en", "fr")}


def _with_earlier_wording(report: Dict[str, Any], measured: Any, cfg: Mapping[str, Any]) -> Dict[str, Any]:
    """The report as thresholds ``earlierWording.version`` and before worded it: "(measured + AI)" in every case."""
    strings, skip = cfg["strings"], report["aiSkipped"]
    has_measured = isinstance(measured, Mapping) and bool(measured.get("measurements") or measured.get("summary"))
    text = strings["noAbnormality"]
    if skip is not None:
        text = _with_reason(strings["aiNotRunMeasured" if has_measured else "aiNotRun"], skip)
    earlier = {**report, "thresholdsVersion": cfg["earlierWording"]["version"], "hasMeasured": has_measured,
               "noAbnormality": not report["conclusion"] and skip is None, "noAbnormalityText": text}
    del earlier["conclusionSources"]
    return earlier


def assessed(report: Mapping[str, Any]) -> bool:
    """False when no source contributed although the model ran: such a report is not stored as one. A report with the
    earlier wording (no ``conclusionSources``) is only made of one that is."""
    return bool(report["aiSkipped"]) or "conclusionSources" not in report or any(report["conclusionSources"].values())


def _raw_flag(rule: Mapping[str, Any], family: str, result: Mapping[str, Any], sex: Optional[str],
              cfg: Mapping[str, Any]) -> Optional[Mapping[str, str]]:
    """The text of a positive AI result, read without ``ai_findings`` (labels, grades and cut-offs only)."""
    kind = rule["kind"]
    predictions = result.get("predictions") if isinstance(result.get("predictions"), Mapping) else {}
    head = _echoalign_heads(result).get(rule["key"]) if family == MODEL_ECHOALIGN else None
    head = head if isinstance(head, Mapping) else {}
    if kind == "regression":
        value = _finite(head.get("value") if family == MODEL_ECHOALIGN else predictions.get(rule["key"]))
        if value is None:
            return None
        measured_rule = _rule_by_id(cfg, rule["rule"])
        level = grade_value(measured_rule, value, sex, rule.get("digits", 1))
        return measured_rule["labels"][level - 1] if level else None
    if family == MODEL_ECHOALIGN:
        if kind == "classification":
            return rule["text"] if head.get("called") is True else None
        return rule["positive"].get(head.get("grade")) if kind == "ordinal" else None
    called = _parse_diagnoses(result.get("diagnosis")).get(rule["key"], "")
    if kind == "binary":
        stored = result.get("binaryProbabilities")
        stored = _probability(stored.get(rule["key"])) if isinstance(stored, Mapping) else None
        if rule.get("minProbability") is not None and stored is not None:
            probability = stored if rule["positiveIndex"] == 1 else 1.0 - stored
            return rule["text"] if round(probability, 6) >= rule["minProbability"] else None
        return rule["text"] if called == rule["positiveLabel"] else None
    if kind == "asCalibrated":
        screening = result.get("asScreening") if isinstance(result.get("asScreening"), Mapping) else None
        return rule["text"].get(_calibrated_as_label({rule["key"]: called}, screening, rule["positiveLabels"]))
    return rule["positive"].get(called) if kind == "multiclass" else None


def _flagged_without_thresholds(family: str, result: Mapping[str, Any]) -> List[Dict[str, str]]:
    """The calls of the model under its own names, when the thresholds file cannot be read."""
    flagged = []
    if family == MODEL_PANECHO:
        for name, label in _parse_diagnoses(result.get("diagnosis")).items():
            number = re.match(r"-?[\d.]+ .*?(?:\((.*)\))?$", label)
            verdict = (number.group(1) or "") if number else label
            if (not verdict or verdict.casefold() in _PANECHO_NORMAL or verdict == "Unknown" or "AI estimate" in verdict
                    or re.fullmatch(r"-?\d+\.\d{3}|nan", verdict)
                    or verdict.startswith(("No significant AS suspected", "Screening score, not a diagnosis"))):
                continue
            flagged.append({lang: f"{name}: {_pretty_class(label)}" for lang in ("en", "fr")})
    elif family == MODEL_ECHOALIGN:
        for key, head in _echoalign_heads(result).items():
            name = str(key).replace("_", " ")
            if not isinstance(head, Mapping):
                continue
            grade = head.get("grade")
            if head.get("called") is True:
                flagged.append({"en": name, "fr": name})
            elif head.get("type") == "ordinal" and grade is not None and str(grade).casefold() not in (
                    "", "normal", "none", "trace", "0", "no_mitral_calcification"):
                flagged.append({lang: f"{name}: {_pretty_class(str(grade))}" for lang in ("en", "fr")})
    return flagged


def _flagged_by_ai(model: str, result: Mapping[str, Any], sex: Optional[str]) -> Tuple[List[Dict[str, str]], bool]:
    """(the positive AI results as text, whether all of them could be read). One rule at a time: an error in one does
    not lose the others."""
    family = model_family(model) or model
    try:
        cfg = load_config()
        rules = cfg["aiRules"][family]
        structures = {s["id"]: s for s in cfg["structures"]}
    except Exception:
        return _flagged_without_thresholds(family, result), False
    flagged: List[Dict[str, str]] = []
    evaluated, concepts = False, set()
    try:
        result, skip, unread = _read_ai(family, result, cfg)
        complete = not unread
    except Exception:
        skip, complete = None, False
    for rule in rules:
        text = None
        try:
            found = ai_findings(family, result, sex, {**cfg, "aiRules": {family: [rule]}})
            evaluated = evaluated or bool(found)
            text = next(({lang: _ai_text(f, cfg, lang) for lang in ("en", "fr")} for f in found if f["positive"]), None)
        except Exception:
            complete = False
            try:
                text = _raw_flag(rule, family, result, sex, cfg)
            except Exception:
                pass
        if text and rule.get("concept") not in concepts:  # one line per finding, as in the conclusion
            concepts.add(rule.get("concept"))
            place = structures.get(rule.get("structure"))
            flagged.append({lang: f"{place[lang]} — {text[lang]}" if place else text[lang] for lang in ("en", "fr")})
    return flagged, complete and (evaluated or skip is not None)


NOT_ASSESSED = {"en": "Not assessed: this report could not interpret any result",
                "fr": "Non évalué : ce rapport n'a pu interpréter aucun résultat"}


def not_assessed(model: str, result: Mapping[str, Any], sex: Any = None) -> Dict[str, Any]:
    """What is stored and drawn in place of a report that could not be built. Never raises, needs no other part of
    the report code, and lists what the AI flagged."""
    try:
        flagged, complete = _flagged_by_ai(model, result, normalize_sex(sex))
    except Exception as e:
        print(f"AI findings not read: {type(e).__name__}: {e}")
        flagged, complete = [], False
    return {"text": dict(NOT_ASSESSED), "aiFlagged": flagged, "complete": complete}


def conclusion_lines(report: Mapping[str, Any], lang: str = "en") -> List[str]:
    lines = [item["line"][lang] for item in report.get("conclusion", [])]
    if lines and report.get("incompleteText"):
        lines.append(report["incompleteText"][lang])
    return lines or [report["noAbnormalityText"][lang]]
