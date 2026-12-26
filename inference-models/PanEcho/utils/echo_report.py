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
- Each fact is read once (``read_inputs``), from its most primary numbers: probabilities, values, measurements and the cuts
  of the thresholds file. Every other field with the same fact must be equal to it, else the result is not read and
  nothing of it is shown. Everything after this step uses only what it returned.
- "No abnormality" also needs that no section shows an abnormal result: an AI result that the measured values overrule,
  or an EchoAlign stenosis grade that its classifier does not call, stays in its section and the conclusion points to it.
  Beside findings it does so too: when a highlighted row or a note of a section has no line, the last item of the conclusion
  is that sentence (concept ``NOT_LISTED``, since thresholds 2026-12-25.13), with the rows it points to and why (``rows``, and
  ``detail`` in words; since 2026-12-26.1).
- A number outside ``plausibleRanges`` cannot be true (a negative velocity, a body surface area of 0). It is not read, and
  the report names it (``impossibleValues``). ``aiMax`` has a lower limit for some estimates of the models.
- ``aiHighlights``: an RV systolic pressure of PanEcho in the band that the model calls moderate, and a normal class that is not
  more likely than the abnormal ones together, are no finding. Their row is highlighted and the exam is not called normal.
- ``contradiction`` and ``checked_page`` are the last steps, on the finished report and page.
"""

from __future__ import annotations

import html as _html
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
    if unit in {"%", "mmHg", "ml", "mL", "ms", "1/min"}:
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


def _metric_from_measurements(spec: Mapping[str, Any], measurements: List[Mapping[str, Any]]) -> Optional[Mapping[str, Any]]:
    """The measurement that gives this graded value."""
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
    return chosen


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
        value = float(found["value"]) * float(spec.get("scale", 1.0))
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


def measured_findings(measured: Optional[Mapping[str, Any]], sex: Optional[str] = None, cfg: Optional[Mapping[str, Any]] = None,
                      metrics: Optional[Mapping[str, Any]] = None) -> List[Dict[str, Any]]:
    """One entry per measured rule whose value is available: positive or not, with its wording. ``metrics``: the values of
    ``measured_metrics`` when they are known already."""
    cfg = cfg or load_config()
    if not isinstance(measured, Mapping):
        return []
    metrics = measured_metrics(measured, cfg) if metrics is None else metrics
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
# The one validation step: one finding per rule, from its numbers
# ---------------------------------------------------------------------------------------------


class Reading(NamedTuple):
    """What ``read_inputs`` read. The report is built from these values only.

    Each fact is derived once, from its most primary numbers: the probabilities of an AI output, the measurements of the
    SR, and the cut-offs of the thresholds file. Every other field that says the same (label, grade, call, the key heads,
    summaries, screening values, texts) is a claim that must equal the derived value. A copy that is absent says nothing;
    one that is there and differs makes the fact unread: it is left out everywhere and named in ``ai_unread`` or
    ``measured_unread``."""

    result: Dict[str, Any]
    measured: Optional[Dict[str, Any]]
    skip: Optional[Dict[str, Any]]
    ai_unread: List[str]
    measured_unread: List[str]
    impossible: List[Dict[str, Any]]


def _number(value: Any) -> Optional[float]:
    """A finite number that is stored as one (not a text or a yes/no)."""
    return _finite(value) if isinstance(value, Real) else None


def _possible(quantity: str, value: float, cfg: Mapping[str, Any]) -> bool:
    """Whether a patient can have this value (``plausibleRanges``)."""
    limits = cfg["plausibleRanges"]["quantities"][quantity]
    return limits["min"] <= (abs(value) if limits.get("abs") else value) <= limits["max"]


def impossible_value(source: str, quantity: Optional[str], value: float, unit: Any, cfg: Mapping[str, Any], name: Any = None,
                     entry: Mapping[str, Any] = {}) -> Dict[str, Any]:
    """What the report says of a value that cannot be true. ``name``: of a measurement that has no range of its own; its
    ``entry`` gives what else decided it (``VALUE_SOURCE``), so that a stored report can be checked."""
    known = cfg["plausibleRanges"]["quantities"].get(quantity) or {"en": name, "fr": name}
    return {"source": source, "quantity": quantity, "name": {"en": known["en"], "fr": known["fr"]}, "value": value, "unit": _unit_display(unit),
            **{key: entry[key] for key in VALUE_SOURCE if entry.get(key)}}


VALUE_SOURCE = ("code", "site", "flowDirection")  # with the name, the value and the unit, all that ``verdict`` reads


def _estimate(family: str, key: str, value: Any, cfg: Mapping[str, Any], impossible: List[Dict[str, Any]]) -> Optional[float]:
    """The number of an AI output, or None. One that cannot be true is added to ``impossible``: no output has a sign."""
    number, quantity = _number(value), cfg["plausibleRanges"]["ai"][family][key]
    most = cfg["plausibleRanges"].get("aiMax", {}).get(quantity, math.inf)
    if number is None or 0 <= number <= most and _possible(quantity, number, cfg):
        return number
    impossible.append(impossible_value("ai", quantity, number, cfg["plausibleRanges"]["quantities"][quantity]["unit"], cfg))
    return None


def _chance(value: Any) -> Optional[float]:
    return _probability(value) if isinstance(value, Real) else None


def _distribution(values: Any, size: int, tolerance: float) -> Optional[List[float]]:
    """The probabilities of all the classes of an output: as many as there are classes, and 1 together."""
    if not isinstance(values, (list, tuple)) or len(values) != size:
        return None
    read = [_chance(value) for value in values]
    return read if None not in read and abs(sum(read) - 1.0) <= tolerance else None


def _is_name(value: Any) -> bool:
    return isinstance(value, str) and bool(value.strip())


def _rounds_to(claim: Any, value: Optional[float], digits: int) -> bool:
    """Whether ``claim`` is ``value`` rounded to ``digits`` decimals."""
    number = _number(claim)
    return None not in (number, value) and abs(number - value) <= 0.5 * 10 ** -digits * (1 + 1e-6) + 1e-9


NOT_SIGNIFICANT_AS = "No significant AS suspected"
_AS_TEXT = re.compile(r"(?:(?P<label>.+) \(MHI-calibrated screening, not a diagnosis\)|Screening score, not a diagnosis)"
                      r": P\(severe AS\) (?P<severe>\d\.\d\d), P\(any AS\) (?P<any>\d\.\d\d)")


def calibrated_label(rule: Mapping[str, Any], chances: List[float], claim: Any = None) -> str:
    """The MHI-calibrated label of the stenosis output [mild or moderate, none, severe]. "Severe possible" is a choice of
    the calibration: it is kept when the result says it and P(severe) reaches its threshold."""
    severe_possible, likely = rule["positiveLabels"]
    if chances[0] + chances[2] < rule["anyThreshold"]:
        return NOT_SIGNIFICANT_AS
    return severe_possible if claim == severe_possible and chances[2] >= rule["severeThreshold"] else likely


def _read_stenosis(rule: Mapping[str, Any], result: Mapping[str, Any], label: Any, stored: Any, cfg: Mapping[str, Any],
                   ) -> Optional[Tuple[List[float], Dict[str, Any]]]:
    """(probabilities, screening) of PanEcho, or None. Before 1.1.3 there is no calibrated label, and before 1.1.2 only the
    most probable class: the stenosis is then not judged by this report, unless it is the class "none"."""
    chances = _distribution(stored, 3, 1e-3)
    if chances is None or not isinstance(label, str):
        return None
    any_stenosis = min(1.0, chances[0] + chances[2])
    screening, text = result.get("asScreening"), _AS_TEXT.fullmatch(label)
    if text is None:
        # Up to 1.1.1. Its "Severe" and "Mild|Moderate" are calls that this report has no line for.
        return (chances, {}) if label == "None" and screening is None and chances[1] >= max(chances) - 1e-6 else None
    if not (_rounds_to(float(text["severe"]), chances[2], 2) and _rounds_to(float(text["any"]), any_stenosis, 2)):
        return None
    claim = text["label"]
    called = calibrated_label(rule, chances, claim) if claim else None
    if called != claim:
        return None
    read: Dict[str, Any] = {"note": dict(cfg["asScreening"]["notes"]["PanEcho" if called else "PanEchoUncalibrated"])}
    if called:
        read["calibrated"] = {"label": called}
    if screening is None:
        return chances, read
    if not isinstance(screening, Mapping):
        return None
    numbers = {"pSevere": chances[2], "pAny": any_stenosis, "pMildModerate": chances[0], "pNone": chances[1]}
    if not all(_rounds_to(screening.get(key), value, 4) for key, value in numbers.items()):
        return None
    calibrated = screening.get("calibrated")
    if called is None:
        return (chances, {**read, "pAny": screening["pAny"]}) if calibrated is None else None
    if not isinstance(calibrated, Mapping) or calibrated.get("label") != called or not (
            _rounds_to(calibrated.get("anyThreshold"), rule["anyThreshold"], 9)
            and _rounds_to(calibrated.get("severeThreshold"), rule["severeThreshold"], 9)):
        return None
    return chances, {**read, "pAny": screening["pAny"]}


def _read_peak_velocity(rule: Mapping[str, Any], predictions: Mapping[str, Any], labels: Mapping[str, Any], screening: Any,
                        calibrated: bool, cfg: Mapping[str, Any], impossible: List[Dict[str, Any]]) -> Optional[Dict[str, float]]:
    """The peak velocity of PanEcho and, from 1.1.3, the output it is corrected from. Its text is the one of the model:
    with the correction, as an estimate (1.1.2), or with the range "Normal" (up to 1.1.1). The other ranges of that time are
    calls that this report has no line for."""
    value = _estimate(MODEL_PANECHO, _VMAX, predictions.get(_VMAX), cfg, impossible)
    raw = _estimate(MODEL_PANECHO, _VMAX_RAW, predictions.get(_VMAX_RAW), cfg, impossible)
    if value is None or (raw is None) == calibrated or (raw is None and _VMAX_RAW in predictions):
        return None
    if calibrated:
        line = rule["vmaxMap"]
        texts = [f"AI estimate, MHI-calibrated; uncorrected {raw:.1f} m/s"]
        if abs(min(line["max"], max(line["min"], line["slope"] * raw + line["intercept"])) - value) > 1e-6:
            return None
    else:
        texts = ["AI estimate, under-estimates severe AS", *(["Normal"] if value <= rule["vmaxNormalMax"] else [])]
    if labels.get(_VMAX) not in [f"{value:.1f} m/s ({text})" for text in texts]:
        return None
    if isinstance(screening, Mapping):
        copy = screening.get("avVmaxEstimate")
        if (not isinstance(copy, Mapping) or not _rounds_to(copy.get("value"), value, 2)
                or (not _rounds_to(copy.get("uncorrected"), raw, 2) if calibrated else copy.get("uncorrected") is not None)):
            return None
    return {_VMAX: value, **({_VMAX_RAW: raw} if calibrated else {})}


_VMAX, _VMAX_RAW = "Aortic valve peak velocity", "Aortic valve peak velocity (uncorrected)"


def _class_of(value: float, words: Mapping[str, Any]) -> Mapping[str, Any]:
    """The class that the model writes beside a number: the first of ``words`` whose range has it."""
    return next(w for w in words["words"] if w.get("min", -math.inf) <= value <= w.get("max", math.inf))


def _says(label: Any, value: float, words: Mapping[str, Any]) -> bool:
    """Whether the text of a number ("61.0 % (Normal)") gives this number and the word that the model has for it."""
    text = re.fullmatch(r"(-?\d+\.\d)(?: ([^()]+?))?(?: \((.+)\))?", label) if isinstance(label, str) else None
    if not text or text.group(1) != f"{value:.1f}":
        return False
    return text.group(2) in (None, words["unit"]) and text.group(3) in (None, _class_of(value, words)["word"])


def _read_panecho(result: Mapping[str, Any], cfg: Mapping[str, Any], unread: List[str], impossible: List[Dict[str, Any]]) -> Dict[str, Any]:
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
    # 1.1.4 and later store a report and the probabilities of the yes/no outputs. Before, their label is all there is.
    earlier = stored is None and not {"structuredReport", "reportNotAssessed", "viewSelection"} & set(result)
    stored = stored if isinstance(stored, Mapping) else {}
    values: Dict[str, Any] = {}
    names: Dict[str, str] = {}
    binary: Dict[str, float] = {}
    screening: Optional[Dict[str, Any]] = None
    numbers = dict.fromkeys(spec["key"] for spec in cfg["aiDisplay"][MODEL_PANECHO] if spec.get("unit") is not None)
    for rule in cfg["aiRules"][MODEL_PANECHO]:
        key, kind, label = rule["key"], rule["kind"], labels.get(rule["key"])
        if kind == "regression":
            numbers[key] = None
        elif kind == "multiclass":
            # The label is the most probable class.
            chances = _distribution(predictions.get(key), len(rule["classes"]), 1e-3)
            chance = dict(zip(rule["classes"], chances or [])).get(label) if isinstance(label, str) else None
            if chance is None or chance < max(chances) - 1e-6:
                unread.append(key)
                continue
            values[key], names[key] = chances, label
        elif kind == "binary":
            chance = _chance(stored.get(key))
            called = isinstance(label, str) and label in rule["labels"]
            if not called or not earlier and (
                    chance is None or label != rule["labels"][chance > 0.5] and abs(chance - 0.5) > 1e-6):
                unread.append(key)
                continue
            names[key] = label
            if chance is not None:
                binary[key] = chance
        elif kind == "asCalibrated":
            read = _read_stenosis(rule, result, label, predictions.get(key), cfg)
            if read is None:
                unread.append(key)
            else:
                values[key], screening = read
            calibrated = isinstance(label, str) and "(MHI-calibrated" in label
            velocity = _read_peak_velocity(rule, predictions, labels, result.get("asScreening"), calibrated, cfg, impossible)
            if velocity is None:
                unread.append(_VMAX)
            values.update(velocity or {})
    for key in numbers:
        number = _estimate(MODEL_PANECHO, key, predictions.get(key), cfg, impossible)
        if number is None or not _says(labels.get(key), number, cfg["numberTexts"][key]):
            unread.append(key)
        else:
            values[key] = number
    return {"predictions": values, "diagnosis": names, "binaryProbabilities": binary, "asScreening": screening or None}


_HALF = 0.5e-4  # EchoAlign stores its probabilities and thresholds with 4 decimals


def _read_head(head: Any, spec: Mapping[str, Any], cfg: Mapping[str, Any], impossible: List[Dict[str, Any]]) -> Optional[Dict[str, Any]]:
    """One EchoAlign output (logic.apply_head), or None when one of its fields contradicts its probabilities."""
    kind = spec["kind"]
    if not isinstance(head, Mapping) or head.get("type") != kind:
        return None
    if kind == "regression":
        number, unit = _estimate(MODEL_ECHOALIGN, spec["key"], head.get("value"), cfg, impossible), head.get("unit")
        same = isinstance(unit, str) and _unit_name(unit) == _unit_name(spec["unit"])
        return {"type": kind, "value": number, "unit": unit} if number is not None and same else None
    if kind == "classification":
        called, chance, cut = head.get("called"), _chance(head.get("probability")), spec["threshold"]
        if not isinstance(called, bool) or chance is None or not _rounds_to(head.get("threshold"), cut, 4):
            return None
        # The call was made before the rounding: it decides only when the rounded probability is at the threshold.
        possible = chance + _HALF >= cut if called else chance - _HALF < cut
        return {"type": kind, "called": called, "probability": chance, "threshold": head["threshold"]} if possible else None
    grades, stored, index = spec["grades"], head.get("probabilities"), head.get("gradeIndex")
    size = len(grades)
    if not isinstance(stored, Mapping) or len(stored) != size or isinstance(index, bool) or not isinstance(index, int):
        return None
    chances = _distribution([stored.get(g) for g in grades], size, _HALF * size + 1e-9)
    mean = _number(head.get("expectedGrade"))
    if chances is None or mean is None or not 0 <= index < size or head.get("grade") != grades[index]:
        return None
    # The grade is the number of cuts that the expected grade reaches, calculated before the rounding.
    expected, slack = sum(i * p for i, p in enumerate(chances)), _HALF * sum(range(size)) + 1e-9
    if abs(expected - mean) > slack + 0.5e-3:
        return None
    low, high = max(expected - slack, mean - 0.5e-3 - 1e-9), min(expected + slack, mean + 0.5e-3 + 1e-9)
    if not sum(cut <= low for cut in spec["cuts"]) <= index <= sum(cut <= high for cut in spec["cuts"]):
        return None
    return {"type": kind, "grade": grades[index], "gradeIndex": index, "expectedGrade": mean,
            "probabilities": dict(zip(grades, chances))}


_HEAD_VMAX = "transaortic_peak_velocity"


def _head_specs(cfg: Mapping[str, Any]) -> Dict[str, Dict[str, Any]]:
    """The EchoAlign outputs that the report uses. Every release stores them all."""
    specs = {}
    for spec in [*cfg["aiDisplay"][MODEL_ECHOALIGN], *cfg["aiRules"][MODEL_ECHOALIGN],
                 {"key": "aortic_stenosis_grade", "grades": cfg["asScreening"]["grades"], "cuts": cfg["asScreening"]["cuts"]},
                 {"key": _HEAD_VMAX, "unit": "m/s"}]:
        kind = "ordinal" if spec.get("grades") else "regression" if spec.get("unit") else "classification"
        specs[spec["key"]] = {**spec, "kind": kind}
    return specs


# Where predictions.summary repeats an output: its path there, the output, and the path in the output.
_SUMMARY_COPIES = (
    (("aorticStenosis", "moderateOrSevereProbability"), "aortic_stenosis_classification", ("probability",)),
    (("aorticStenosis", "moderateOrSevereCalled"), "aortic_stenosis_classification", ("called",)),
    (("aorticStenosis", "grade"), "aortic_stenosis_grade", ("grade",)),
    (("aorticStenosis", "gradeProbabilities"), "aortic_stenosis_grade", ("probabilities",)),
    (("aorticStenosis", "severeProbability"), "aortic_stenosis_grade", ("probabilities", "severe")),
    (("aorticStenosis", "avPeakVelocity"), "transaortic_peak_velocity", ("value",)),
    (("aorticStenosis", "meanGradient"), "transaortic_mean_gradient", ("value",)),
    (("aorticStenosis", "peakGradient"), "transaortic_peak_gradient", ("value",)),
    (("ejectionFraction",), "ejection_fraction", ("value",)),
    *((("regurgitation", valve), f"{valve}_grade", ("grade",))
      for valve in ("aortic_regurgitation", "mitral_regurgitation", "tricuspid_regurgitation")),
)
_RESEARCH_PREFIX = "[Research use only] "
_ECHOALIGN_TEXT = re.compile(
    rf"(?:{re.escape(_RESEARCH_PREFIX)})?" r"AS grade (?P<grade>\S+) \(P severe (?P<severe>\S+), P moderate or severe (?P<any>\S+)\); "
    r"AV Vmax estimate (?P<vmax>\S+) m/s; MG estimate (?P<gradient>\S+) mmHg; LVEF (?P<lvef>\S+)%")
_TEXT_COPIES = (("grade", "aortic_stenosis_grade", ("grade",), "{}"), ("severe", "aortic_stenosis_grade", ("probabilities", "severe"), "{:.2f}"),
                ("any", "aortic_stenosis_classification", ("probability",), "{:.2f}"), ("vmax", "transaortic_peak_velocity", ("value",), "{:.2f}"),
                ("gradient", "transaortic_mean_gradient", ("value",), "{:.0f}"), ("lvef", "ejection_fraction", ("value",), "{:.0f}"))
_ABSENT = object()


def _at(value: Any, path: Iterable[str]) -> Any:
    """What is stored at ``path``. A container that is there and is none is a wrong value, not an absent one."""
    for key in path:
        if not isinstance(value, Mapping):
            return None
        if key not in value:
            return _ABSENT
        value = value[key]
    return value


def _same(claim: Any, value: Any) -> bool:
    """Equal at every depth, and a yes/no is not a number."""
    if isinstance(claim, Mapping) and isinstance(value, Mapping):
        return set(claim) == set(value) and all(_same(claim[key], value[key]) for key in value)
    return claim == value and isinstance(claim, bool) == isinstance(value, bool)


def _read_echoalign(result: Mapping[str, Any], cfg: Mapping[str, Any], unread: List[str], impossible: List[Dict[str, Any]]) -> Dict[str, Any]:
    predictions = result.get("predictions")
    predictions = predictions if isinstance(predictions, Mapping) else {}
    stored = predictions.get("allHeads")
    stored = stored if isinstance(stored, Mapping) else {}
    heads = {key: _read_head(stored.get(key), spec, cfg, impossible) for key, spec in _head_specs(cfg).items()}
    wrong = [key for key, head in heads.items() if head is None]
    if "keyHeads" in predictions:
        copies = predictions["keyHeads"]
        wrong += [key for key in heads if not isinstance(copies, Mapping) or key in copies and not _same(copies[key], stored.get(key))]
    if "summary" in predictions:
        for path, key, field in _SUMMARY_COPIES:
            claim = _at(predictions["summary"], path)
            if claim is not _ABSENT and (heads[key] is None or not _same(claim, _at(heads[key], field))):
                wrong.append(key)
    if "diagnosis" in result:
        text = _ECHOALIGN_TEXT.fullmatch(result["diagnosis"]) if isinstance(result["diagnosis"], str) else None
        wrong += [key for name, key, field, form in _TEXT_COPIES
                  if text is None or heads[key] is None or text[name] != form.format(_at(heads[key], field))]
    unread += dict.fromkeys(wrong)
    return {"predictions": {"allHeads": {key: head for key, head in heads.items() if key not in wrong}}}


def _read_skip(family: str, result: Mapping[str, Any], cfg: Mapping[str, Any]) -> Tuple[Optional[Dict[str, Any]], bool]:
    """(why the model did not run or None, whether the result is of one piece). A study that was skipped has a known
    reason and no output, and a result says in one way only whether the model ran."""
    predictions, selection = result.get("predictions"), result.get("viewSelection")
    predictions = predictions if isinstance(predictions, Mapping) else {}
    if selection is not None and not isinstance(selection, Mapping):
        return None, False
    chosen = selection or {}
    reasons = [holder["skipReason"] for holder in (predictions, result, chosen) if holder.get("skipReason") is not None]
    clips = [holder["clipsUsed"] for holder in (predictions, chosen) if "clipsUsed" in holder]
    if any(isinstance(count, bool) or not isinstance(count, int) or count < 0 for count in clips):
        return None, False
    if not reasons:
        ran = (selection is None or chosen.get("status") in ("used", "unfiltered")) and not predictions.get("skipMessage") and 0 not in clips
        return None, ran
    diagnosis = result.get("diagnosis")
    if family == MODEL_ECHOALIGN:
        outputs = [predictions.get(key) for key in ("allHeads", "keyHeads", "summary", "zeroShotScores", "perClip")]
        # 0.1.5 to 0.1.7 wrote the prefix of _ECHOALIGN_TEXT here too.
        said = diagnosis.removeprefix(_RESEARCH_PREFIX) if isinstance(diagnosis, str) else diagnosis
        outputs.append(diagnosis is not None and said != (predictions.get("skipMessage") or "Not run"))
    else:
        outputs = [set(predictions) - {"skipReason"}, result.get("binaryProbabilities"), result.get("asScreening"),
                   diagnosis not in (None, "{}", {})]
    known = all(isinstance(code, str) and code in cfg["strings"]["skipReasons"] and code == reasons[0] for code in reasons)
    if not known or any(outputs) or any(clips) or chosen.get("status") not in (None, "skipped"):
        return None, False
    return ai_skip({"skipReason": reasons[0]}, cfg), True


def _read_ai(family: str, result: Any, cfg: Mapping[str, Any], impossible: Optional[List[Dict[str, Any]]] = None
             ) -> Tuple[Dict[str, Any], Optional[Dict[str, Any]], List[str]]:
    if not family:  # a report of the measured values alone
        return {}, None, []
    if family not in (MODEL_PANECHO, MODEL_ECHOALIGN) or not isinstance(result, Mapping) or not result:
        return {}, None, ["result"]
    skip, whole = _read_skip(family, result, cfg)
    if not whole:
        return {}, None, ["skipReason"]
    if skip:
        return {}, skip, []
    if foreign_outputs(family, result, cfg):  # nobody knows what it says, or of which model the others are
        return {}, None, ["foreign"]
    unread: List[str] = []
    return (_read_panecho if family == MODEL_PANECHO else _read_echoalign)(
        result, cfg, unread, [] if impossible is None else impossible), None, unread


def grade_stenosis(vmax: Optional[float], gradient: Optional[float], area: Optional[float],
                   cfg: Mapping[str, Any]) -> Optional[Dict[str, Any]]:
    """The grade that echo-sr-measurements gives to these values (ASE/EACVI 2017, ACC/AHA 2020), with its texts."""
    if vmax is None and gradient is None:
        return None
    if vmax is not None and vmax >= 4.0 or gradient is not None and gradient >= 40:
        grade = "severe"
    elif vmax is not None and vmax >= 3.0 or gradient is not None and gradient >= 20:
        grade = "moderate"
    elif vmax is None:
        grade = "none_or_mild"
    else:
        grade = "mild" if vmax >= 2.6 else "none"
    small = area is not None and area < 1.0
    discordant = small and grade != "severe"
    rule = next(rule for rule in cfg["measuredRules"] if rule["metric"] == "asGrading")
    label = dict(rule["gradeLabels"][grade])
    note = f"AVA {area:.2f} cm2 < 1.0 cm2" if small else None
    if discordant:
        label = {lang: label[lang][:label[lang].rindex(" (")] + rule["discordantGradeLabel"][lang] for lang in ("en", "fr")}
        note += " with non-severe Vmax and mean gradient: discordant grading, consider low-flow, low-gradient AS"
    basis = ([f"AV Vmax {vmax:.2f} m/s"] if vmax is not None else []) + (
        [f"AV mean gradient {gradient:.0f} mmHg"] if gradient is not None else [])
    return {"grade": grade, "label": label["en"], "labelFr": label["fr"], "basis": basis, "discordant": discordant,
            "avaNote": note, "ava": None if area is None else {"value": area, "unit": "cm2"}}


def _unit_name(unit: Any) -> str:
    return _unit_display(unit).casefold().replace("m2", "m²")


_ENTRY_TEXTS = ("site", "measurement", "unit", "method", "flowDirection", "cardiacPhase", "mode", "view", "code", "rule")
_STENOSIS_VALUES = ("avVmax", "avMeanGradient", "ava")


def _folded(entry: Mapping[str, Any], key: str) -> str:
    return str(entry.get(key) or "").casefold()


def _from_source(source: Mapping[str, Any], entries: List[Dict[str, Any]]) -> List[Dict[str, Any]]:
    found = [e for e in entries if (not source.get("site") or _folded(e, "site") in source["site"])
             and (_folded(e, "measurement") in source["measurement"] or e.get("code") in source["codes"])]
    if source.get("antegrade"):
        found = [e for e in found if not _is_regurgitant(e)]
    if source.get("regurgitantJet"):
        found = [e for e in found if "proximal isovelocity" not in _folded(e, "method")]
        found = ([e for e in found if _is_regurgitant(e) and "pulsed" not in _folded(e, "mode")]
                 or [e for e in found if not e.get("flowDirection") and "continuous" in _folded(e, "mode")])
    return found


def summary_candidates(spec: Mapping[str, Any], entries: List[Dict[str, Any]]) -> Tuple[List[Dict[str, Any]], List[Dict[str, Any]]]:
    """(the measurements that echo-sr-measurements can have chosen for a summary value, all those it chose from)."""
    pool = next(filter(None, (_from_source(source, entries) for source in spec["from"])), [])
    found = pool
    if spec.get("continuousFirst"):
        found = ([e for e in pool if "continuous" in _folded(e, "mode")]
                 or [e for e in pool if "pulsed" not in _folded(e, "mode")] or pool)
    if spec.get("methods"):
        groups = ([e for e in found if any(word in _folded(e, "method") for word in words)] for words in spec["methods"])
        found = next(filter(None, groups), [] if spec.get("onlyMethods") else found)
    if spec.get("max") and found:
        found = [max(found, key=lambda e: e["value"])]
    return found, pool


def _is_summary_of(item: Any, chosen: Mapping[str, Any], pool: List[Dict[str, Any]]) -> bool:
    texts = ("unit", "method", "mode", "site", "rule")
    if (not isinstance(item, Mapping) or _number(item.get("value")) != chosen["value"]
            or not all(isinstance(item.get(key), (str, type(None))) and (item.get(key) or "") == (chosen.get(key) or "") for key in texts)):
        return False
    if "otherMethods" not in item:
        return True
    others = sorted({e["method"] for e in pool if e.get("method")} - {str(chosen.get("method"))})
    return item["otherMethods"] == [{"method": m, "value": next(e["value"] for e in pool if e.get("method") == m)} for m in others]


def _summary_text(item: Mapping[str, Any], digits: int, with_method: bool = False) -> str:
    text = f"{item['value']:.{digits}f}"
    text = text.rstrip("0").rstrip(".") if "." in text else text
    text = f"{text} {item.get('unit') or ''}".strip()
    return f"{text} ({item['method']})" if with_method and item.get("method") else text


def _entries_of(quantity: str, entries: List[Dict[str, Any]], cfg: Mapping[str, Any]) -> List[Dict[str, Any]]:
    """The measurements that a value of the report can come from, in the unit of its range or in a wrong one."""
    if quantity in cfg["summarySources"]:
        return [e for e in entries if any(_from_source(source, [e]) for source in cfg["summarySources"][quantity]["from"])
                and (not cfg["summarySources"][quantity].get("onlyMethods") or summary_candidates(cfg["summarySources"][quantity], [e])[0])]
    return [e for e in entries if _metric_from_measurements(cfg["metrics"][quantity], [e])]


def _unit_limit(entry: Mapping[str, Any], cfg: Mapping[str, Any]) -> Optional[float]:
    """The largest magnitude of a measurement that is only shown, or None when its unit is not known. Without a unit, only
    a ratio or a score is known; a row up to 0.1.12, which was shown whatever it is, has the same limit."""
    ranges, unit = cfg["plausibleRanges"], _unit_name(entry.get("unit"))
    if not unit:
        return ranges["withoutUnit"]["max"] if entry.get("sourceNotStored") or _known_without_unit(entry, cfg) else None
    known = {**ranges["units"], **(ranges["earlierUnits"] if entry.get("sourceNotStored") else {})}
    return next((limit for name, limit in known.items() if _unit_name(name) == unit), None)


def _known_without_unit(entry: Mapping[str, Any], cfg: Mapping[str, Any]) -> bool:
    return bool(re.search(cfg["plausibleRanges"]["withoutUnit"]["names"], _folded(entry, "measurement")))


def _has_unit(units: Iterable[str], unit: str) -> bool:
    return _unit_name(unit) in map(_unit_name, units)


def _kind(entry: Mapping[str, Any], unit: str, sign: Mapping[str, Any]) -> Optional[str]:
    """What a measurement is (``plausibleRanges.sign``): by its code, else by its unit, else by its name. None: nothing says it."""
    name, code = _folded(entry, "measurement"), entry.get("code")
    by_code = next((kind for kind, codes in sign["codes"].items() if code in codes), None)
    by_unit = next((kind for kind, units in sign["units"].items() if _has_unit(units, unit)), None)
    first, names = (next((kind for kind, words in sign[key] if re.search(words, name)), None) for key in ("first", "names"))
    return by_code or first or by_unit or names


def verdict(entry: Mapping[str, Any], cfg: Mapping[str, Any]) -> Optional[str]:
    """Of a measurement that is only shown: "impossible" when no patient can have it with this sign or as 0, "uncertain" when
    nothing says whether one can, else None. A value that the page prints as 0 counts as 0 (in s and m: below 0.0005, since 0.04 s
    is a time that the page prints as 0.0). ``sourceNotStored``: a row of a
    report up to 0.1.12, which has no code and no direction of the flow. They are not guessed: a 0 that a regurgitation could
    have is "uncertain"."""
    value, unit, sign = entry["value"], _unit_display(entry.get("unit")), cfg["plausibleRanges"]["sign"]
    if value > 0 and round(value, 3 if unit in ("s", "m") else _digits_for(unit)) != 0:
        return None
    kind = _kind(entry, unit, sign)
    if kind == "signed":
        return None
    if kind == "change":
        return "uncertain"
    if value < 0:
        unknown = not unit and entry.get("sourceNotStored") and not _known_without_unit(entry, cfg)
        return "impossible" if kind and not unknown else "uncertain"
    if kind == "absent":
        return None
    # Not the label: it has the method and the view too, and a measurement of the SR has none.
    flow = f"{_folded(entry, 'flowDirection')} {_folded(entry, 'measurement')}"
    if not _has_unit(sign["alwaysPresent"], unit):
        if re.search("regurg|retrograd", flow) or not _has_unit(sign["onlyRegurgitant"], unit) and any(
                re.search(sign["canBeZero"], _folded(entry, key)) for key in ("measurement", "site")):
            return None
        if entry.get("sourceNotStored"):
            return "uncertain"
    return "impossible" if kind == "present" or "antegrad" in flow else "uncertain"


def cannot_be_true(entry: Mapping[str, Any], cfg: Mapping[str, Any], graded: bool = False) -> bool:
    """Whether no patient can have a measurement, whatever the report does with it: beyond the limit of its unit, or with a
    sign that it cannot have. ``graded``: it has a range of its own, which says what its sign can be."""
    value, limit, sign = entry["value"], _unit_limit(entry, cfg), cfg["plausibleRanges"]["sign"]
    if limit is not None and abs(value) > limit:
        return True
    if graded:
        return False
    if "canBeNegative" in sign:  # the rules of 2026-12-25.12 (``before_config``)
        name = _folded(entry, "measurement")
        if value < 0:
            return not re.search(sign["canBeNegative"], name)
        return (value == 0 and bool(re.search(sign["neverZero"], name)) and not re.search(sign["canBeZero"], name)
                and "regurg" not in _folded(entry, "flowDirection"))
    return verdict(entry, cfg) == "impossible"


def _is_graded(row: Mapping[str, Any], cfg: Mapping[str, Any]) -> bool:
    """Whether a value of the report can come from this row. Not known of a row without its source: it is judged as one that is
    only shown, which clears every graded value that is not positive (a strain, a collapsed vena cava)."""
    return not row.get("sourceNotStored") and any(_entries_of(quantity, [dict(row)], cfg) for quantity in cfg["plausibleRanges"]["quantities"]
               if quantity in cfg["summarySources"] or quantity in cfg["metrics"])


def shown_impossible(row: Mapping[str, Any], cfg: Mapping[str, Any]) -> bool:
    """Whether no patient can have the value of a row that the report only shows."""
    return cannot_be_true(row, cfg) and cannot_be_true(row, cfg, _is_graded(row, cfg))


def uncertain_values(rows: Mapping[str, List[Mapping[str, Any]]], cfg: Mapping[str, Any]) -> List[Dict[str, Any]]:
    """The values of the rows that are shown although nothing says whether a patient can have them."""
    return [impossible_value("measured", None, row["value"], row["unit"], cfg, row["measurement"], row)
            for section in cfg["sections"] for row in rows.get(section["id"], [])
            if not row.get("derived") and verdict(row, cfg) == "uncertain" and not _is_graded(row, cfg)]


def _sort_out(entries: List[Dict[str, Any]], cfg: Mapping[str, Any], impossible: List[Dict[str, Any]], unread: List[str]
              ) -> Tuple[List[Dict[str, Any]], set]:
    """(the measurements without those that cannot be true or are in another unit, the values of the report that these were
    for). The other measurements of such a value are left out too: they do not grade what the report could not read.
    A value in another unit is not compared with the range: it is named in ``unread``."""
    ranges = cfg["plausibleRanges"]
    lost, dropped, named, graded = set(), set(), set(), set()  # the sets of measurements by id
    for quantity in ranges["quantities"]:
        if quantity not in cfg["summarySources"] and quantity not in cfg["metrics"]:
            continue
        spec = cfg["metrics"].get(quantity) or {}
        unit, scale = _unit_name(spec.get("srUnit") or ranges["quantities"][quantity]["unit"]), float(spec.get("scale", 1.0))
        found = _entries_of(quantity, entries, cfg)
        graded.update(map(id, found))
        foreign = [e for e in found if _unit_name(e.get("unit")) != unit]
        wrong = [e for e in found if _unit_name(e.get("unit")) == unit and not _possible(quantity, e["value"] * scale, cfg)]
        for entry in wrong:
            if id(entry) not in named:
                named.add(id(entry))
                impossible.append(impossible_value("measured", quantity, entry["value"], entry.get("unit"), cfg))
        if foreign:
            unread.append(f"measurements.{quantity}.unit")
        if wrong or foreign:
            lost.add(quantity)
            dropped.update(map(id, found))
    for entry in entries:
        if (id(entry) not in named and (id(entry) in graded or route_sr_measurement(entry, cfg) or "canBeNegative" in ranges["sign"])
                and cannot_be_true(entry, cfg, graded=id(entry) in graded)):  # one that no page shows says nothing
            impossible.append(impossible_value("measured", None, entry["value"], entry.get("unit"), cfg, entry["measurement"], entry))
            dropped.add(id(entry))
        elif _unit_limit(entry, cfg) is None and id(entry) not in graded and route_sr_measurement(entry, cfg):
            unread.append("measurements.unit")
            dropped.add(id(entry))
    return [e for e in entries if id(e) not in dropped], lost


def _read_measured(measured: Any, cfg: Mapping[str, Any], unread: List[str], impossible: List[Dict[str, Any]]) -> Optional[Dict[str, Any]]:
    """The echo-sr-measurements/1 result: its measurements, and the summary and the grade that they give. A value whose
    copies disagree, or that cannot be true, is left out with the measurements it comes from. ``summaryKeys`` of a
    measurement: the summary values that it is."""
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
        if (isinstance(entry, Mapping) and _is_name(entry.get("measurement")) and _is_name(entry.get("site"))
                and _number(entry.get("value")) is not None
                and all(entry.get(key) is None or isinstance(entry[key], str) for key in _ENTRY_TEXTS)
                and not reassures(entry, cfg)):  # a row shows the names of the measurement
            entries.append({key: value for key, value in entry.items() if key != "summaryKeys"})
        else:
            unread.append(f"measurements.{index}")
    claims, texts, grading = measured.get("summary"), measured.get("diagnosis", {}), measured.get("asGrading")
    if not isinstance(claims, Mapping):
        unread.append("summary")
        claims = {}
    if not isinstance(texts, Mapping):
        unread.append("measured.diagnosis")
        texts = {}
    entries, lost = _sort_out(entries, cfg, impossible, unread)
    if impossible:
        unread.append("impossible")
    summary: Dict[str, Any] = {}
    sources = {key: spec for key, spec in cfg["summarySources"].items() if key != "comment"}
    wrong = [key for key in sources if key in lost]
    for key, spec in sources.items():
        if key in lost:
            continue
        found, pool = summary_candidates(spec, entries)
        item = next((e for e in found if _is_summary_of(claims.get(key), e, pool)), None)
        if item is None:
            if found or key in claims:
                wrong.append(key)
        else:
            item.setdefault("summaryKeys", []).append(key)
            summary[key] = {k: item[k] for k in ("value", "unit", "method") if item.get(k) is not None}
    for text, row in cfg["summaryTexts"].items():
        if text != "comment" and text in texts and (row[0] not in summary or texts[text] != _summary_text(summary[row[0]], *row[1:])):
            wrong.append(row[0])
    derived = grade_stenosis(*((summary.get(key) or {}).get("value") for key in _STENOSIS_VALUES), cfg)
    said = texts.get("Aortic stenosis (derived from measurements)", derived["label"] if derived else _ABSENT)
    if not _is_grading(grading, derived) or said != (derived["label"] if derived else _ABSENT):
        wrong.append("asGrading")
    if set(wrong) & {"asGrading", *_STENOSIS_VALUES}:  # one fact: the grade and the values it rests on
        wrong += _STENOSIS_VALUES
        derived = None
    for key in dict.fromkeys(wrong):
        unread.append(f"summary.{key}" if key in sources else key)
        summary.pop(key, None)
        gone = {id(e) for source in sources.get(key, {}).get("from", []) for e in _from_source(source, entries)}
        entries = [e for e in entries if id(e) not in gone]
    for entry in entries:
        if "summaryKeys" in entry:
            entry["summaryKeys"] = [key for key in entry["summaryKeys"] if key in summary]
    return {"measurements": entries, "summary": summary, "asGrading": derived}


def _is_grading(claim: Any, derived: Optional[Mapping[str, Any]]) -> bool:
    if derived is None or claim is None:
        return derived is None and claim is None
    if not isinstance(claim, Mapping) or not isinstance(claim.get("discordant", False), bool):
        return False
    return claim.get("discordant", False) == derived["discordant"] and all(
        claim.get(key) == derived[key] for key in ("grade", "label", "labelFr", "basis", "avaNote", "ava"))


def read_inputs(family: str, result: Any, measured: Any, cfg: Mapping[str, Any]) -> Reading:
    """Reads everything the report relies on, once: types, names, ranges, what each version always stores, and that all
    the copies of a fact agree."""
    impossible: List[Dict[str, Any]] = []
    measured_unread: List[str] = []
    values = _read_measured(measured, cfg, measured_unread, impossible)
    read, skip, ai_unread = _read_ai(family, result, cfg, impossible)
    return Reading(read, values, skip, ai_unread, measured_unread, impossible)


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
                    probability = None if None in parts else min(1.0, sum(parts))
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
                            "probability": min(1.0, sum(parts)) if parts and None not in parts else None,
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


def _doubtful_normal(rule: Mapping[str, Any], spec: Mapping[str, Any], chances: Mapping[str, float]) -> Tuple[bool, float, Optional[float]]:
    """(whether the row is highlighted, P(any abnormal class), P(moderate or severe) when the row names it) of an output
    whose most probable class is the normal one. The second probability is a part of the first, which decides as printed."""
    abnormal = min(1.0, sum(chance for name, chance in chances.items() if name != spec["normal"]))
    worse = chances[spec["moderateOrSevere"]["class"]]
    # Rounded so that a cut-off does not depend on the last bits of a softmax.
    return round(round(abnormal, 6) * 100.0) >= rule["minAbnormalPercent"], abnormal, worse if round(worse, 6) >= rule["minModerateOrSevere"] else None


def ai_highlights(model: str, result: Mapping[str, Any], cfg: Optional[Mapping[str, Any]] = None) -> Dict[str, Dict[str, Any]]:
    """``aiHighlights`` by output: what its row says more (``detail``), whether the row is highlighted (``flagged``), and the
    ``finding`` that a discordance note names. It is never a line of the conclusion."""
    cfg = cfg or load_config()
    family = model_family(model) or model
    band, doubtful, classes = (cfg["aiHighlights"][name] for name in ("rvPressureBand", "doubtfulNormal", "abnormalClass"))
    shown = {spec["key"]: spec for spec in cfg["aiDisplay"].get(family, [])}
    heads = _echoalign_heads(result) if family == MODEL_ECHOALIGN else {}
    predictions, diagnoses, _binary, _screening = _panecho_parts(result) if family == MODEL_PANECHO else ({}, {}, {}, None)
    out: Dict[str, Dict[str, Any]] = {}
    for key in band["outputs"].get(family, []):
        value = _finite((heads.get(key) or {}).get("value") if family == MODEL_ECHOALIGN else predictions.get(key))
        if value is None or round(value, band["digits"]) < band["min"]:
            continue
        spec = shown[key]
        out[key] = {"detail": {lang: band[lang] for lang in ("en", "fr")}, "flagged": True, "finding": {
            "key": key, "kind": "regression", "concept": band["concept"], "structure": band["structure"], "value": value,
            "unit": spec["unit"], "digits": band["digits"], "band": spec.get("band"), "noNoteWith": band["noNoteWith"],
            "text": {"en": f"{spec['en']} {band['en']}", "fr": f"{spec['fr']} : {band['fr']}"}}}
    if family == MODEL_PANECHO:
        rules = {rule["key"]: rule for rule in cfg["aiRules"][family] if rule["kind"] == "regression"}
        positive = {finding["key"] for finding in ai_findings(family, result, None, cfg) if finding["positive"]}
        for key, words in cfg["numberTexts"].items():
            value = _finite(predictions.get(key))
            if value is None or key in out or key in positive:
                continue
            called, rule, spec = _class_of(value, words), rules.get(key), shown[key]
            if called["word"] in classes["notAbnormal"] or called.get("betweenClasses"):
                continue
            word = {"en": called["word"], "fr": classes["words"][called["word"]]}
            marked, plain = key in classes["highlighted"], classes["notIndexed"]
            note = {lang: f" ({plain[lang]})" if key in plain["outputs"] else "" for lang in ("en", "fr")}
            out[key] = {"detail": {lang: classes[lang] + word[lang] + note[lang] for lang in ("en", "fr")}, "flagged": marked, "finding": rule and marked and {
                "key": key, "kind": "regression", "concept": rule["concept"], "structure": rule["structure"], "value": value,
                "unit": rule["unit"], "digits": 1, "band": spec.get("band"),
                "text": {"en": f"{spec['en']}, {classes['en']}{word['en']}", "fr": f"{spec['fr']}, {classes['fr']}{word['fr']}"}}}
    for key, text in cfg["aiHighlights"]["notAnEstimate"]["outputs"].get(family, {}).items():
        if key in heads:
            out[key] = {"detail": {lang: text[lang] for lang in ("en", "fr")}, "band": None, "flagged": False, "finding": None}
    for rule in cfg["aiRules"].get(family) or []:
        key, chances = rule["key"], predictions.get(rule["key"])
        spec = doubtful["outputs"].get(key)
        if spec is None or diagnoses.get(key) != spec["normal"] or not isinstance(chances, (list, tuple)) or len(chances) != len(rule["classes"]):
            continue
        marked, abnormal, worse = _doubtful_normal(doubtful, spec, dict(zip(rule["classes"], chances)))
        parts = ([(spec, abnormal)] if marked else []) + ([(spec["moderateOrSevere"], worse)] if worse is not None else [])
        if not parts:
            continue
        out[key] = {"detail": {"en": "; ".join(f"{text['en']}: {format_percent(p)}" for text, p in parts),
                               "fr": " ; ".join(f"{text['fr']} : {format_percent(p)}" for text, p in parts)}, "flagged": marked, "finding": None}
        if spec.get("normalFr"):
            out[key]["displayFr"] = spec["normalFr"]
        if marked:
            out[key]["finding"] = {
                "key": key, "kind": rule["kind"], "concept": rule["concept"], "structure": rule["structure"], "probability": abnormal,
                "text": {"en": f"{shown[key]['en']}: {spec['en']}", "fr": f"{shown[key]['fr']} : {spec['fr']}"},
                **({"also": {"probability": worse, "en": spec["moderateOrSevere"]["en"], "fr": spec["moderateOrSevere"]["fr"]}} if worse is not None else {})}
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
        out = {"pSevere": p_severe, "pAny": p_any, "vmax": vmax, "vmaxUncorrected": uncorrected, "vmaxBand": band,
               "calibratedLabel": calibrated, "note": note}
        rule = next(rule for rule in cfg["aiRules"][MODEL_PANECHO] if rule["kind"] == "asCalibrated")
        if calibrated is None and p_any is not None and p_any >= rule["anyThreshold"]:
            out["flagged"] = True  # before 1.1.3: a high probability that has no label, so no line in the conclusion
        return out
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
        out["note"] = dict(cfg["asScreening"]["notes"][MODEL_ECHOALIGN])
        if out["grade"] in ("moderate", "severe"):
            out["flagged"] = True  # this grade is shown here only: the finding is the one of the classifier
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
        return f"{label} ({ai}{strings['valueColon'][lang]}{value})"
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


def build_conclusion(measured: List[Dict[str, Any]], ai: List[Dict[str, Any]], cfg: Optional[Mapping[str, Any]] = None,
                     highlights: Iterable[Mapping[str, Any]] = ()) -> Tuple[List[Dict[str, Any]], List[Dict[str, Any]]]:
    """(conclusion items, section discordance notes). ``highlights``: the findings of ``ai_highlights``. They have no line
    of their own: a normal measured value gives them a note, and an abnormal one is not discordant with them."""
    cfg = cfg or load_config()
    structures = {s["id"]: s for s in cfg["structures"]}
    order = {s["id"]: i for i, s in enumerate(cfg["structures"])}
    concepts_measured: Dict[str, List[Dict[str, Any]]] = {}
    for finding in measured:
        concepts_measured.setdefault(finding["concept"], []).append(finding)
    ai_by_concept: Dict[str, List[Dict[str, Any]]] = {}
    for finding in ai:
        ai_by_concept.setdefault(finding["concept"], []).append(finding)

    highlighted: Dict[str, List[Mapping[str, Any]]] = {}
    for finding in highlights:
        highlighted.setdefault(finding["concept"], []).append(finding)
    measured_positive = {finding["ruleId"] for finding in measured if finding["positive"]}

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
        marked = highlighted.get(concept, [])
        ai_silent = ai_positive is None and not marked
        m_positive = [f for f in m if f["positive"]]
        if m_positive:
            top = max(m_positive, key=lambda f: f["level"])
            values = {lang: "; ".join(f["values"][lang] for f in m_positive if f["values"][lang]) for lang in ("en", "fr")}
            text = {}
            for lang in ("en", "fr"):
                body = top["label"][lang]
                if values[lang]:
                    body += f" ({strings['measured'][lang]}{strings['valueColon'][lang]}{values[lang]})"
                if a and ai_silent:
                    body += f" ({strings['discordantAiNegative'][lang]})"
                text[lang] = body
            items.append({"structure": top["structure"], "concept": concept, "source": "measured", "text": text,
                          "level": top["level"], "discordant": bool(a and ai_silent), "ref": top.get("ref")})
        elif m and not ai_silent:
            measured_values = {lang: "; ".join(f["values"][lang] for f in m if f["values"][lang]) for lang in ("en", "fr")}
            noted: Dict[str, List[Mapping[str, Any]]] = {}  # by structure: a note is in the section of the rows it speaks of
            for finding in ([ai_positive] if ai_positive else []) + [f for f in marked if f.get("noNoteWith") not in measured_positive]:
                noted.setdefault(finding["structure"], []).append(finding)
            for structure, found in noted.items():
                said = {"en": "; ".join(_ai_text(f, cfg, "en") for f in found), "fr": " ; ".join(_ai_text(f, cfg, "fr") for f in found)}
                note = {lang: strings["discordantMeasuredNormal"][lang].replace("{ai}", said[lang])
                        .replace("{measured}", measured_values[lang]) for lang in ("en", "fr")}
                notes.append({"structure": structure, "section": structures[structure]["section"], "concept": concept, "text": note,
                              "found": found})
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


NOT_LISTED = "abnormalNotRetained"  # the concept of the last item of a conclusion that does not name every highlighted row


def number_grade(key: str, value: float, cfg: Mapping[str, Any]) -> int:
    """The grade (1 to 3) of a highlighted number of PanEcho that is no finding."""
    rule = cfg["conclusionGrades"]["numbers"].get(key)
    return 1 + (grade_value(rule, value, None, rule["digits"]) if rule else 0)


_REASONS = ("worseThanLine", "notListed", "sectionNote")


def not_listed(conclusion: List[Mapping[str, Any]], notes: List[Mapping[str, Any]], measured: List[Mapping[str, Any]],
               findings: List[Mapping[str, Any]], highlights: Mapping[str, Mapping[str, Any]], screening: Optional[Mapping[str, Any]],
               family: str, result: Mapping[str, Any], cfg: Mapping[str, Any]) -> List[Dict[str, Any]]:
    """The highlighted rows that no line of the conclusion represents (``conclusionGrades``) and those that a note of a section speaks of:
    {structure, key, reason, text}, by reason (``_REASONS``), then in echo order.
    A line, of the AI or measured, represents its own row and a row of the same abnormality whose grade is not worse. A row is not represented
    when the measured value of its own quantity is normal, whatever another line says."""
    grades = cfg["conclusionGrades"]
    sections = {spec["key"]: spec["section"] for spec in cfg["aiDisplay"].get(family, [])}
    found_rows: Dict[str, Dict[str, Any]] = {}

    def add(key: str, reason: str, finding: Mapping[str, Any]) -> None:
        structure = finding.get("structure") or next(s["id"] for s in cfg["structures"] if s["section"] == sections[key])
        found_rows.setdefault(key, {"structure": structure, "key": key, "reason": reason, "text": finding.get("text")})

    for note in notes:
        for finding in note["found"]:
            add(finding["key"], "sectionNote", finding)
    rules = {rule["id"]: rule for rule in cfg["measuredRules"]}
    by_key = {rule["key"]: rule for rule in cfg["aiRules"].get(family) or []}

    def of_measured(rule_id: str, level: int) -> Tuple[int, int]:
        grade = grades["measured"][rule_id][level - 1] if level else 0
        return grade, grade

    def of_finding(finding: Mapping[str, Any]) -> Tuple[int, int]:
        if finding["kind"] == "regression":
            rule = rules[by_key[finding["key"]]["rule"]]
            return of_measured(rule["id"], next(i for i, label in enumerate(rule["labels"], 1) if label == finding["text"]))
        classes = grades["ai"][family].get(finding["key"]) or {}
        return (2, 1) if finding.get("also") else tuple(classes.get(finding.get("called") or "", (1, 1)))

    lines: Dict[str, int] = {}  # the worst grade that the line of an abnormality names
    own = set()  # the outputs that have a line
    for item in conclusion:
        if item["source"] == "measured":
            top = max((f for f in measured if f["positive"] and f["concept"] == item["concept"]), key=lambda f: f["level"])
            name, grade = top["ruleId"], of_measured(top["ruleId"], top["level"])
        else:
            top = next(f for f in findings if f["positive"] and f["concept"] == item["concept"])
            name, grade = top["key"], of_finding(top)
            own.add(name)
        lines[grades["abnormality"].get(name, item["concept"])] = grade[1]
    normal = {rules[f["ruleId"]]["metric"] for f in measured if not f["positive"]}
    quantities = cfg["plausibleRanges"]["ai"].get(family) or {}

    def compare(key: str, abnormality: str, grade: int, finding: Mapping[str, Any]) -> None:
        line = lines.get(grades["abnormality"].get(key, abnormality), 0)
        if quantities.get(key) in normal or key not in own and grade > line:
            add(key, "worseThanLine" if 0 < line < grade else "notListed", finding)

    predictions = result.get("predictions") if isinstance(result.get("predictions"), Mapping) else {}
    for finding in findings:
        if finding["positive"]:
            compare(finding["key"], finding["concept"], of_finding(finding)[0], finding)
    for key, item in highlights.items():
        if not item["flagged"]:
            continue
        found = item["finding"] or {}
        if key in cfg["numberTexts"]:
            if predictions[key] > grades["anotherAbove"].get(key, math.inf):
                add(key, "notListed", found)
                continue
            grade = number_grade(key, predictions[key], cfg)
        else:
            grade = 2 if found.get("also") else 1
        compare(key, found.get("concept", ""), grade, found)
    if screening and screening.get("flagged"):  # the grade of EchoAlign, or a high probability of PanEcho without a label
        grade = grades["ai"][family].get("aortic_stenosis_grade", {}).get(screening.get("grade"), (2, 2))[0]
        names = (cfg["strings"].get("notListedRows") or {}).get("screening") or {}
        compare("aortic_stenosis_grade" if family == MODEL_ECHOALIGN else "Aortic valve stenosis", "as", grade,
                {"structure": "av", "text": names.get(screening.get("grade")) or names.get("other")})
    place = [structure["id"] for structure in cfg["structures"]]
    return sorted(found_rows.values(), key=lambda row: (_REASONS.index(row["reason"]), place.index(row["structure"])))


def _not_listed_item(found: List[Mapping[str, Any]], rows: List[Mapping[str, Any]], cfg: Mapping[str, Any]) -> Dict[str, Any]:
    """The last item of a conclusion that does not name every highlighted row. ``text`` and ``line`` are the sentence of 2026-12-25.13, by
    which the readers know the item. ``rows`` says which rows and why, and ``detail`` the same in words."""
    text, words = cfg["strings"]["abnormalNotRetained"], cfg["strings"].get("notListedRows")
    place = next(s for s in cfg["structures"] if s["id"] == "other")
    return {"structure": place["id"], "concept": NOT_LISTED, "source": "ai", "text": dict(text), "probability": None,
            "structureLabel": {"en": place["en"], "fr": place["fr"]}, "line": dict(text),
            **({"rows": [{key: row[key] for key in ("structure", "key", "reason")} for row in found],
                "detail": _named_rows(found, {row["key"]: row for row in rows}, words)} if words else {})}


def _named_rows(found: List[Mapping[str, Any]], rows: Mapping[str, Mapping[str, Any]], words: Mapping[str, Any]) -> Dict[str, str]:
    """The sentence that names the rows: a number with its value, else what the model found."""
    texts = {}
    for lang in ("en", "fr"):
        names = []
        for item in found:
            row = rows.get(item["key"]) or {}
            name = item["text"][lang] if item["text"] else row["label"][lang]
            if row.get("value") is not None:
                name = f"{row['label'][lang]} {row['display'].replace('.', ',') if lang == 'fr' else row['display']}"
            names.append(f"{name} ({words['reasons'][item['reason']][lang]})")
        more = [f"+{len(names) - words['names']}"] if len(names) > words["names"] else []
        texts[lang] = words[lang].replace("{rows}", (" ; " if lang == "fr" else "; ").join(names[:words["names"]] + more))
    return texts


# What a measured row stores of its measurement beside its site, name, value and unit (since thresholds 2026-12-25.11).
ROW_SOURCE = ("code", "method", "flowDirection", "cardiacPhase", "mode", "view", "summaryKeys")


def _measured_rows(measured: Optional[Mapping[str, Any]], cfg: Mapping[str, Any], earlier: bool = False) -> Dict[str, List[Dict[str, Any]]]:
    """The measured rows by section. Each has the number, unit and source of its measurement, so that a stored report can
    be checked against its own rows. ``earlier``: as up to 0.1.12, without the graded values that have no Finding
    Site; ``build_report`` takes the source away after its last check."""
    rows: Dict[str, List[Dict[str, Any]]] = {}
    if not isinstance(measured, Mapping):
        return rows
    entries = [entry for entry in measured.get("measurements") or [] if isinstance(entry, Mapping)]
    for entry in entries:
        section = route_sr_measurement(entry, cfg)
        if section is None and not earlier:
            homes = cfg["srRouting"]["withoutSite"]
            section = next((homes[key] for key in homes if key != "comment" and (
                key in entry.get("summaryKeys", ()) or key in cfg["metrics"] and not cfg["metrics"][key].get("summary")
                and _metric_from_measurements(cfg["metrics"][key], [entry]))), None)
        value = _finite(entry.get("value"))
        if section is None or value is None:
            continue
        unit = _unit_display(entry.get("unit"))
        rows.setdefault(section, []).append({
            "label": _measurement_label(entry), "site": entry.get("site"), "measurement": entry.get("measurement"),
            "value": value, "unit": unit, "display": format_value(value, unit, _digits_for(unit)),
            **{key: entry[key] for key in ROW_SOURCE if entry.get(key)},
        })
    metrics = measured_metrics(measured, cfg)
    area = _metric_from_measurements(cfg["metrics"]["bsa"], entries)
    for metric, structure_section in COMPUTED.items():
        item = metrics.get(metric)
        if item and item.get("derived"):
            rows.setdefault(structure_section, []).append(computed_row(
                item, None if earlier else {"value": area["value"], "unit": area.get("unit")}))
    return rows


COMPUTED = {"lavi": "atria", "lvedvi": "lv"}


def computed_row(item: Mapping[str, Any], area: Optional[Mapping[str, Any]]) -> Dict[str, Any]:
    return {
        "label": f"{item['label']['en']} (computed from the SR volume and BSA)",
        "labelFr": f"{item['label']['fr']} (calculé à partir du volume et de la SC du SR)",
        "value": item["value"], "unit": item["unit"], "derived": True,
        "display": format_value(item["value"], item["unit"], item["digits"]),
        **({"bodySurfaceArea": dict(area)} if area else {}),
    }


def earlier_config(cfg: Mapping[str, Any]) -> Dict[str, Any]:
    """The thresholds file with the texts of the reports of EchoAlign 0.1.12 and earlier."""
    return {**cfg, "strings": {**cfg["strings"], **{k: v for k, v in cfg["earlierWording"]["strings"].items() if k != "comment"}}}


def pointer_config(cfg: Mapping[str, Any]) -> Dict[str, Any]:
    """The thresholds file as 2026-12-25.13 (PanEcho 1.3.4, EchoAlign 0.1.14): a conclusion did not name the rows that it points to."""
    return {**cfg, "version": "2026-12-25.13", "strings": {key: text for key, text in cfg["strings"].items() if key != "notListedRows"}}


def before_config(cfg: Mapping[str, Any]) -> Dict[str, Any]:
    """The thresholds file with the ranges of 2026-12-25.12 (PanEcho 1.3.3, EchoAlign 0.1.13)."""
    ranges = {key: part for key, part in cfg["plausibleRanges"].items() if key != "aiMax"}
    quantities = {**ranges["quantities"], **{key: {**ranges["quantities"][key], **limits} for key, limits in ranges["before"]["quantities"].items()}}
    return {**cfg, "plausibleRanges": {**ranges, "sign": ranges["before"]["sign"], "quantities": quantities}}


def build_report(model: Optional[str], result: Optional[Mapping[str, Any]], measured: Optional[Mapping[str, Any]] = None,
                 sex: Any = None, cfg: Optional[Mapping[str, Any]] = None, earlier_wording: bool = False,
                 earlier_rows: bool = False) -> Dict[str, Any]:
    """The structured report (JSON) for one echo AI result and the study's measured SR values.

    ``earlier_wording``: draw a result stored before ``conclusionSources`` existed as the releases of that time did
    (EchoAlign). Refused for PanEcho: up to 1.3.1 the percentage of its graded findings was of all the abnormal classes,
    so its earlier reports can only be drawn as they are stored. A result that cannot be read in full never gets the
    earlier wording, which says "no abnormality" in every case.

    ``earlier_rows``: the measured rows and their texts as up to 0.1.12, with the sentences of today (a study that 0.1.11 or
    0.1.12 refused for its size: its result has no report).

    ``measured``: ``MEASURED_NOT_READ`` when there are measured values and they were not read.
    ``model`` is None for a report of the measured values alone; a model without a result is one that was not read.

    Built only from what ``read_inputs`` validated. "No abnormality" needs every input read in full and no abnormal
    result in any section; ``contradiction`` checks the finished report once more and raises.
    """
    cfg = cfg or load_config()
    family = model_family(model) or (model or "")
    if earlier_wording and family != MODEL_ECHOALIGN:
        raise ValueError("earlier_wording is for EchoAlign results only")
    earlier_rows = earlier_rows or earlier_wording
    if earlier_rows:
        cfg = earlier_config(cfg)
    reading = read_inputs(family, result, measured, cfg)
    sex_norm = normalize_sex(sex)
    findings, rows = measured_findings(reading.measured, sex_norm, cfg), _measured_rows(reading.measured, cfg, earlier_rows)
    report = assemble(family, reading, findings, rows, sex_norm, cfg, highlight=not earlier_wording)
    if earlier_wording and assessed(report) and "incompleteText" not in report:
        earlier = _with_earlier_wording(assemble(family, reading, findings, rows, sex_norm, cfg, overruled_is_normal=True), measured, cfg)
        # Its sentence for a study that was not run speaks of "the measured values" also when none was graded.
        report = earlier or report
    problem = contradiction(report, cfg, overruled_is_normal=earlier_wording)
    if problem:
        raise ValueError(problem)
    if earlier_rows:
        for row in (row for section in report["sections"] for row in section["measured"]):
            for key in ROW_SOURCE:
                row.pop(key, None)
    return report


def assemble(family: str, reading: Reading, m_findings: List[Dict[str, Any]], m_rows: Mapping[str, List[Dict[str, Any]]],
             sex_norm: Optional[str], cfg: Mapping[str, Any], overruled_is_normal: bool = False,
             highlight: bool = True, not_verifiable: Optional[Mapping[str, str]] = None, points: bool = True) -> Dict[str, Any]:
    """The report of what was read. ``highlight``: with ``aiHighlights``, which a report of an earlier version does not
    have. ``overruled_is_normal``: as before thresholds 2026-12-25.3, an abnormal AI result that
    the measured values overrule, or a stenosis grade that the classifier does not call, does not change the sentence. ``not_verifiable``: what a stored report
    says of measured values that it does not show (``stored_report``). ``points``: with the item ``NOT_LISTED`` and
    ``uncertainValues``, which a report before thresholds 2026-12-25.13 does not have."""
    result, measured, skip, ai_unread, measured_unread, impossible = reading
    a_findings = ai_findings(family, result, sex_norm, cfg) if family else []
    highlights = ai_highlights(family, result, cfg) if family and highlight and not overruled_is_normal else {}
    conclusion, notes = build_conclusion(m_findings, a_findings, cfg, [item["finding"] for item in highlights.values() if item["finding"]])
    a_rows = ai_rows(family, result, cfg) if family else []
    positive_ai = {f["key"] for f in a_findings if f["positive"]} | {key for key, item in highlights.items() if item["flagged"]}
    screening = as_screening(family, result, cfg) if family else None
    if screening and overruled_is_normal:
        screening.pop("flagged", None)
    if screening and _HEAD_VMAX in highlights:  # notAnEstimate: this output has its row in the screening
        screening.update(vmaxBand=None, vmaxDetail=highlights[_HEAD_VMAX]["detail"])
    grading = measured.get("asGrading") if isinstance(measured, Mapping) else None

    sections = []
    for section in cfg["sections"]:
        sid = section["id"]
        ai_section_rows = [dict(row, flagged=row["key"] in positive_ai,
                                **({k: v for k, v in highlights[row["key"]].items() if k not in ("finding", "flagged")} if row["key"] in highlights else {}))
                           for row in a_rows if row["section"] == sid]
        entry: Dict[str, Any] = {
            "id": sid, "title": {"en": section["en"], "fr": section["fr"]}, "group": section.get("group"),
            "measured": m_rows.get(sid, []), "ai": ai_section_rows,
            "notes": [n["text"] for n in notes if n["section"] == sid],
        }
        if sid == "av":
            if grading:
                entry["measuredGrade"] = {"en": grading["label"], "fr": grading["labelFr"], "grade": grading["grade"],
                                          "discordant": grading["discordant"], "basis": grading["basis"], "avaNote": grading["avaNote"]}
            if screening:
                entry["asScreening"] = screening
        if entry["measured"] or entry["ai"] or entry["notes"] or entry.get("measuredGrade") or entry.get("asScreening"):
            sections.append(entry)
    sources = {"measured": bool(m_findings), "ai": skip is None and bool(a_findings)}
    has_measured = bool(m_findings or m_rows or not_verifiable or any(s.get("measuredGrade") for s in sections))
    not_read = [cfg["strings"][key] for key, value in (
        ("measuredNotRead", measured_unread and not has_measured), ("measuredPartlyNotRead", measured_unread and has_measured),
        ("aiNotRead", ai_unread or family and skip is None and not a_findings)) if value]
    if not_verifiable:
        not_read.append(not_verifiable)
    if impossible:
        not_read.append(_named_values("impossible", impossible, cfg))
    uncertain = uncertain_values(m_rows, cfg) if points else []
    if uncertain:
        not_read.append(_named_values("uncertain", uncertain, cfg))
    shown = not overruled_is_normal and any(_abnormal(section, cfg) for section in sections)
    left_out = not_listed(conclusion, notes, m_findings, a_findings, highlights, screening, family, result, cfg) if (
        conclusion and points and not overruled_is_normal) else []
    if left_out:
        conclusion.append(_not_listed_item(left_out, a_rows, cfg))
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
    if impossible:
        report["impossibleValues"] = impossible
    if uncertain:
        report["uncertainValues"] = uncertain
    return report


def _named_values(text: str, values: List[Mapping[str, Any]], cfg: Mapping[str, Any]) -> Dict[str, str]:
    """The first three by name, with their value as it is stored, and how many more."""
    texts = {}
    for lang in ("en", "fr"):
        numbers = [f"{item['value']:.4g}".replace(".", "," if lang == "fr" else ".") for item in values[:3]]
        named = [f"{item['name'][lang]} {number} {item['unit']}".strip() for item, number in zip(values, numbers)]
        if lang == "fr" and "canBeNegative" in cfg["plausibleRanges"]["sign"]:  # 2026-12-25.12 changed the names and units too
            named = [part.replace(".", ",") for part in named]
        more = [f"+{len(values) - 3}"] if len(values) > 3 else []
        texts[lang] = cfg["strings"][text][lang].replace("{values}", ", ".join(named + more))
    return texts


def _abnormal(section: Mapping[str, Any], cfg: Mapping[str, Any]) -> bool:
    """Whether a section shows a result that this report, or the aortic stenosis screening in it, calls abnormal."""
    grade, screening = section.get("measuredGrade") or {}, section.get("asScreening") or {}
    called = next(rule for rule in cfg["aiRules"][MODEL_PANECHO] if rule["kind"] == "asCalibrated")["positiveLabels"]
    return bool(section["notes"] or any(row["flagged"] for row in section["ai"])
                or grade.get("grade") in ("mild", "moderate", "severe") or grade.get("discordant")
                or screening.get("calibratedLabel") in called or screening.get("moderateOrSevereCalled")
                or screening.get("grade") in ("moderate", "severe") or screening.get("flagged"))


def _overruled(section: Mapping[str, Any], noted: bool) -> bool:
    """Whether the abnormal results of a section are only those of ``assemble(overruled_is_normal=True)``. ``noted``: a
    section of the report has a note. It can be another one: pulmonary hypertension is shown with the right ventricle and
    its note is with the tricuspid valve."""
    grade, screening = section.get("measuredGrade") or {}, section.get("asScreening") or {}
    flagged = any(row["flagged"] for row in section["ai"]) or screening.get("moderateOrSevereCalled")
    return bool(noted or not flagged) and grade.get("grade") in (None, "none", "none_or_mild") and not grade.get("discordant")


# When the thresholds file cannot be read, the page that says so is still checked. The same words as in the file.
_REASSURING = ("no significant abnormal", "no abnormal", "aucune anomalie", "pas d'anomalie")


def reassures(value: Any, cfg: Optional[Mapping[str, Any]] = None) -> int:
    """How many times a text, or the texts of a report, say in any wording that there is no abnormality."""
    if isinstance(value, Mapping):
        return sum(reassures(item, cfg) for item in value.values())
    if isinstance(value, (list, tuple)):
        return sum(reassures(item, cfg) for item in value)
    if not isinstance(value, str):
        return 0
    text = " ".join(value.casefold().replace("’", "'").split())
    return sum(text.count(words) for words in (cfg["strings"]["reassuring"] if cfg else _REASSURING))


def contradiction(report: Mapping[str, Any], cfg: Optional[Mapping[str, Any]] = None, overruled_is_normal: bool = False) -> Optional[str]:
    """Why this finished report cannot say what it says about the absence of an abnormality, or None.
    ``overruled_is_normal``: a report worded as before thresholds 2026-12-25.3 (see ``assemble``)."""
    cfg = cfg or load_config()
    conclusion, skip, text = report["conclusion"], report.get("aiSkipped"), report.get("noAbnormalityText")
    sources, normal = report.get("conclusionSources"), report["noAbnormality"]
    if report["thresholdsVersion"] == cfg["version"] and "codes" in cfg["plausibleRanges"]["sign"]:  # else its rules had no such lists
        for row in (row for section in report["sections"] for row in section["measured"] if not row.get("derived")):
            if shown_impossible(row, cfg) or verdict(row, cfg) and not _is_graded(row, cfg) and impossible_value(
                    "measured", None, row["value"], row["unit"], cfg, row["measurement"], row) not in report.get("uncertainValues", []):
                return "a shown value that is neither possible nor named as not verified"
    if reassures({key: value for key, value in report.items() if key != "noAbnormalityText"}, cfg):
        return "words of a normal exam outside the conclusion"
    if sources is None:  # up to 0.1.10: the sentence is always there, and is drawn without a finding only
        if normal is not (not conclusion and skip is None):
            return "the sentence and noAbnormality disagree"
        if conclusion:
            return None
        sources = {"measured": report["hasMeasured"], "ai": skip is None}
        expected = cfg["strings"]["noAbnormality"] if normal else _no_abnormality_text(skip, sources, sources["measured"], [], False, cfg)
    elif conclusion:
        return "no abnormality beside a finding" if normal is not False or text is not None else None
    elif sources["measured"] and not report["hasMeasured"]:
        return "measured values contributed and there are none"
    else:
        expected = _no_abnormality_text(skip, sources, report["hasMeasured"], [], False, cfg)
    if not isinstance(text, Mapping):
        return "no sentence"
    if not reassures(text, cfg):
        return "the sentence and noAbnormality disagree" if normal is not False else None
    if report.get("incompleteText") is not None:
        return "no abnormality in an incomplete report"
    if text != expected:
        return "no abnormality from a source that did not contribute"
    if normal is not (skip is None):
        return "the sentence and noAbnormality disagree"
    noted = any(section["notes"] for section in report["sections"])
    if any(_abnormal(s, cfg) and not (overruled_is_normal and _overruled(s, noted)) for s in report["sections"]):
        return "no abnormality beside an abnormal result"
    return None


def checked_page(page: str, report: Optional[Mapping[str, Any]] = None) -> str:
    """The finished HTML page, or ValueError: a page has the words of a normal exam only where the checked sentence of its
    report says them (``report`` None: a page that says "not assessed")."""
    sentence = report["noAbnormalityText"] if report is not None and not report["conclusion"] else None
    if reassures(_html.unescape(page)) != reassures(sentence):
        raise ValueError("the page says 'no abnormality' and its report does not")
    if reassures(sentence) and (report.get("incompleteText") is not None or not report["noAbnormality"] and not report.get("aiSkipped")):
        raise ValueError("the page says 'no abnormality' and its report is not of a normal exam")
    return page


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
        if not any(sources.values()):
            return strings["notAssessed"]
        if not_read:
            return _with_reason(strings["notAssessedReason"], _joined(not_read))
        if shown:
            return strings["abnormalNotRetained"]
        if sources["measured"]:
            return strings["noAbnormality" if sources["ai"] else "noAbnormalityMeasuredOnly"]
        return strings["noAbnormalityAiOnly"]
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


def _with_earlier_wording(report: Dict[str, Any], measured: Any, cfg: Mapping[str, Any]) -> Optional[Dict[str, Any]]:
    """The report as thresholds ``earlierWording.version`` and before worded it: "(measured + AI)" in every case. None for
    a study that was not run and has measured values but none with a cut-off: they were called normal then."""
    strings, skip = cfg["strings"], report["aiSkipped"]
    has_measured = isinstance(measured, Mapping) and bool(measured.get("measurements") or measured.get("summary"))
    text = strings["noAbnormality"]
    if skip is not None:
        if has_measured and not report["conclusionSources"]["measured"]:
            return None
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


# The other outputs of EchoAlign (echoalign_private_heads.json, the same in every release): all are calls without a grade, and no
# part of the report uses them.
_NOT_USED = (
    "aortic_regurgitation", "av_leaflet_degeneration", "heart_failure", "la_enlargement", "lv_diastolic_dysfunction", "lv_enlargement",
    "lv_systolic_dysfunction", "lvh", "mitraclip", "mitral_calcification", "mitral_regurgitation_classification", "mitral_valve_thickening",
    "pericardial_fat_pad", "pulmonary_hypertension", "study_quality", "tricuspid_regurgitation_classification")


def foreign_outputs(family: str, result: Mapping[str, Any], cfg: Mapping[str, Any]) -> bool:
    """Whether a result has an output that this model does not have."""
    predictions = result.get("predictions")
    if family == MODEL_ECHOALIGN:
        parts = [predictions.get(key) for key in ("allHeads", "keyHeads")] if isinstance(predictions, Mapping) else [predictions]
        known = {*_head_specs(cfg), *_NOT_USED}
        summary = predictions.get("summary") if isinstance(predictions, Mapping) else None
        copies = {path for path, _key, _field in _SUMMARY_COPIES}
        if isinstance(summary, Mapping) and not {
                path for key, part in summary.items() for path in ([(key, name) for name in part] if isinstance(part, Mapping) and part else [(key,)])
                } <= copies | {path[:1] for path in copies}:
            return True
    else:
        parts = [predictions, result.get("binaryProbabilities"), _diagnosis_mapping(result.get("diagnosis"))]
        known = {spec["key"] for spec in [*cfg["aiRules"][family], *cfg["aiDisplay"][family]]} | set(cfg["plausibleRanges"]["ai"][family])
    return any(part is not None and not (isinstance(part, Mapping) and set(part) <= known) for part in parts)


def check_names(family: str, result: Mapping[str, Any], cfg: Mapping[str, Any]) -> None:
    """ValueError when a stored result is not of this model, or has a text that this model does not write: a list of its calls
    (``_flagged_without_thresholds``) shows them as they are."""
    if foreign_outputs(family, result, cfg):
        raise ValueError("an output that is not of the model")
    if family == MODEL_ECHOALIGN:
        specs, heads = _head_specs(cfg), _echoalign_heads(result)
        if not heads and _read_skip(family, result, cfg)[0] is None:
            raise ValueError("no output of the model")
        for key, head in heads.items():
            grade = head.get("grade") if isinstance(head, Mapping) else None
            if grade is not None and grade not in (specs.get(key, {}).get("grades") or ()):
                raise ValueError("an output that is not of the model")
        return
    predictions, labels = result.get("predictions"), _diagnosis_mapping(result.get("diagnosis"))
    rules = {rule["key"]: rule for rule in cfg["aiRules"][family]}
    if not isinstance(predictions, Mapping) or not predictions or not labels:
        raise ValueError("no output of the model")
    for key, label in labels.items():
        rule, words = rules.get(key) or {}, cfg["numberTexts"].get(key)
        named = _AS_TEXT.fullmatch(label) if isinstance(label, str) else None
        if key in (_VMAX, _VMAX_RAW):
            right = re.fullmatch(r"-?\d+\.\d m/s \((AI estimate, (MHI-calibrated; uncorrected -?\d+\.\d m/s|under-estimates severe AS)|Normal)\)", str(label))
        elif words:
            text = re.fullmatch(r"-?\d+\.\d(?: ([^()]+?))?(?: \((.+)\))?", str(label))
            right = text and text.group(1) in (None, words["unit"]) and text.group(2) in (None, *(word["word"] for word in words["words"]))
        elif rule.get("kind") == "asCalibrated":
            right = label in ("None", "Mild|Moderate", "Severe") or named and named["label"] in (None, NOT_SIGNIFICANT_AS, *rule["positiveLabels"])
        else:
            right = label in (rule.get("classes") or rule.get("labels") or ())
        if not right:
            raise ValueError("a label that is not of the model")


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


def _flagged_by_ai(model: str, result: Mapping[str, Any], sex: Optional[str], names_only: bool = False, earlier: bool = False
                   ) -> Tuple[List[Dict[str, str]], bool]:
    """(the positive AI results as text, whether all of them could be read). One rule at a time: an error in one does
    not lose the others. ``names_only``: as when ``ai_findings`` fails, without the numbers."""
    family = model_family(model) or model
    try:
        cfg = earlier_config(load_config()) if earlier else load_config()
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
        # Never the stored result instead: its labels may contradict its numbers.
        result, skip, complete = {}, None, False
    for rule in rules:
        text = None
        try:
            if names_only:
                raise ValueError("names only")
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


def not_assessed(model: str, result: Mapping[str, Any], sex: Any = None, earlier: bool = False) -> Dict[str, Any]:
    """What is stored and drawn in place of a report that could not be built. Never raises, needs no other part of
    the report code, and lists what the AI flagged. ``earlier``: with the texts of ``earlier_config``."""
    try:
        flagged, complete = _flagged_by_ai(model, result, normalize_sex(sex), earlier=earlier)
    except Exception as e:
        print(f"AI findings not read: {type(e).__name__}: {e}")
        flagged, complete = [], False
    return {"text": dict(NOT_ASSESSED), "aiFlagged": flagged, "complete": complete}


def conclusion_lines(report: Mapping[str, Any], lang: str = "en") -> List[str]:
    lines = [(item.get("detail") or item["line"])[lang] for item in report.get("conclusion", [])]
    if lines and report.get("incompleteText"):
        lines.append(report["incompleteText"][lang])
    return lines or [report["noAbnormalityText"][lang]]
