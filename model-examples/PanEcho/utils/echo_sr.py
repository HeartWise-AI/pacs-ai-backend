# Echo measurements from a DICOM SR (TID 5200) sent with the request.
#
# Copied from cardio-agent study-service ``src/services/echo_sr.py`` (pseudo-model
# ``echo-sr-measurements`` 1.0.0, same rules and result schema), without the Orthanc client.
# ``tags_from_dataset`` turns a pydicom dataset into the Orthanc ``tags?simplify`` shape the
# parser reads. Keep the two copies in sync.
"""Echo measurements from the sonographer's DICOM SR (pseudo-model ``echo-sr-measurements``).

Echo machines (GE Vivid, Philips EPIQ, ...) store the measurements taken during the exam
in an Adult Echocardiography Procedure Report (DICOM SR, TID 5200). This module reads
those reports deterministically: no model, no GPU. The result is stored like a model
result (one pipeline job, model name ``echo-sr-measurements``) so that latest-results,
/patients and /jobs/by-study return it with the other echo results.

Structure read (TID 5200): ``Findings`` containers carry a ``Finding Site`` modifier
(Aortic Valve, Mitral Valve, Left Ventricle, ...). Each NUM item may carry its own
``Finding Site`` (it then wins over the container's, e.g. LVOT inside Left Ventricle),
``Image Mode`` (2D, PW, CW, colour), ``Direction of Flow`` / ``Flow Direction``
(antegrade, regurgitant), ``Measurement Method`` (Teichholz, biplane, continuity...),
``Selection Status`` (the value the sonographer chose: user chosen, mean, most recent)
and ``Derivation`` (mean, measured).

Repeated values. A measurement key is (site, measurement, method, mode, flow direction,
cardiac phase, view). For each key the reported value is chosen as follows:
  1. Candidates are the values of that key in every SR of the study. When some of them
     carry a ``Selection Status`` (the value the sonographer chose on the machine), only
     those are kept: GE and Philips repeat each sample next to the chosen value.
  2. Peak velocities and gradients (peak and mean): the maximum of the candidates.
  3. Every other measurement: the candidates of the most recent SR that has the key
     (latest content date/time, then instance number); their mean when it has several.
The curated summary applies the same rule after picking the right site, flow direction
and mode (e.g. AV Vmax = Aortic Valve, antegrade flow, continuous-wave when present).

Units are normalised: velocities to m/s (tissue Doppler velocities to cm/s), lengths
to cm, areas to cm2, volumes to ml, flow rates to ml/s, pressures to mmHg.

Aortic stenosis grading (``asGrading``) follows the ASE/EACVI 2017 and ACC/AHA 2020
thresholds on the measured antegrade AV Doppler values: severe when Vmax >= 4.0 m/s or
mean gradient >= 40 mmHg; moderate when Vmax 3.0-3.9 m/s or mean gradient 20-39 mmHg;
mild when Vmax 2.6-2.9 m/s; none when Vmax < 2.6 m/s. AVA < 1.0 cm2 is noted, and
flagged as discordant when the gradients are not severe (possible low-flow,
low-gradient AS). It is derived from the measurements, not read by a clinician, and does
not account for prosthetic valves or flow state.
"""

from __future__ import annotations

import math
import re
from collections.abc import Iterable, Mapping
from dataclasses import dataclass, field
from typing import Any



ECHO_SR_MODEL_NAME = "echo-sr-measurements"
ECHO_SR_MODEL_VERSION = "1.0.0"
ECHO_SR_SCHEMA = "echo-sr-measurements/1"

# TID 5200 Adult Echocardiography Procedure Report. The document title is checked too,
# for writers that leave the Content Template Sequence out.
ADULT_ECHO_TEMPLATE_IDS = frozenset({"5200"})
ADULT_ECHO_TITLE_CODES = frozenset({"125200"})
ADULT_ECHO_TITLE_MEANING = "adult echocardiography procedure report"

FINDING_SITE = "G-C0E3"
IMAGE_MODE = "G-0373"
FLOW_DIRECTION = "G-C048"
MEASUREMENT_METHOD = "G-C036"
SELECTION_STATUS = "121404"
DERIVATION = "121401"
CARDIAC_PHASE = "R-4089A"
IMAGE_VIEW = "111031"



# --------------------------------------------------------------------------------------
# Units
# --------------------------------------------------------------------------------------

# UCUM code -> (dimension, factor to the canonical unit of that dimension)
_UNIT_TABLE: dict[str, tuple[str, float]] = {
    "m/s": ("velocity", 1.0),
    "cm/s": ("velocity", 0.01),
    "mm/s": ("velocity", 0.001),
    "m": ("length", 100.0),
    "cm": ("length", 1.0),
    "mm": ("length", 0.1),
    "m2": ("area", 10000.0),
    "cm2": ("area", 1.0),
    "mm2": ("area", 0.01),
    "l": ("volume", 1000.0),
    "ml": ("volume", 1.0),
    "mL": ("volume", 1.0),
    "cm3": ("volume", 1.0),
    "mm3": ("volume", 0.001),
    "ml/s": ("flow", 1.0),
    "mL/s": ("flow", 1.0),
    "cm3/s": ("flow", 1.0),
    "mm3/s": ("flow", 0.001),
    "l/s": ("flow", 1000.0),
    "mm[Hg]": ("pressure", 1.0),
    "mmHg": ("pressure", 1.0),
    "kPa": ("pressure", 7.50062),
    "s": ("time", 1000.0),
    "ms": ("time", 1.0),
}
_CANONICAL_UNIT = {
    "velocity": "m/s",
    "length": "cm",
    "area": "cm2",
    "volume": "ml",
    "flow": "ml/s",
    "pressure": "mmHg",
    "time": "ms",
}
_UNIT_DISPLAY = {"mm[Hg]": "mmHg", "1": "", "{ratio}": "", "%": "%"}

# Tissue Doppler velocities are read in cm/s (e', a', s').
_TISSUE_VELOCITY_RE = re.compile(r"tissue velocity|annulus e velocity|annulus .*velocity|s'|e'", re.I)


def normalize_value(value: float, unit_code: str, measurement: str) -> tuple[float, str]:
    """Return the value in the canonical unit of its dimension."""
    unit_code = (unit_code or "").strip()
    entry = _UNIT_TABLE.get(unit_code)
    if entry is None:
        return value, _UNIT_DISPLAY.get(unit_code, unit_code)
    dimension, factor = entry
    converted = value * factor
    unit = _CANONICAL_UNIT[dimension]
    if dimension == "velocity" and _TISSUE_VELOCITY_RE.search(measurement or ""):
        return converted * 100.0, "cm/s"
    return converted, unit


# --------------------------------------------------------------------------------------
# Parsing (Orthanc ``/instances/{id}/tags?simplify`` JSON)
# --------------------------------------------------------------------------------------


def _code(seq: Any) -> tuple[str, str, str]:
    """(code value, coding scheme, code meaning) of the first item of a code sequence."""
    if isinstance(seq, list) and seq and isinstance(seq[0], Mapping):
        item = seq[0]
        return (
            str(item.get("CodeValue") or item.get("LongCodeValue") or "").strip(),
            str(item.get("CodingSchemeDesignator") or "").strip(),
            str(item.get("CodeMeaning") or "").strip(),
        )
    return "", "", ""


def _modifier_name_key(name_code: tuple[str, str, str]) -> str:
    code, _scheme, meaning = name_code
    if code in {FINDING_SITE, IMAGE_MODE, FLOW_DIRECTION, MEASUREMENT_METHOD, SELECTION_STATUS,
                DERIVATION, CARDIAC_PHASE, IMAGE_VIEW}:
        return code
    lowered = meaning.casefold()
    by_meaning = {
        "finding site": FINDING_SITE,
        "image mode": IMAGE_MODE,
        "direction of flow": FLOW_DIRECTION,
        "flow direction": FLOW_DIRECTION,
        "measurement method": MEASUREMENT_METHOD,
        "selection status": SELECTION_STATUS,
        "derivation": DERIVATION,
        "cardiac cycle point": CARDIAC_PHASE,
        "image view": IMAGE_VIEW,
    }
    return by_meaning.get(lowered, "")


@dataclass(frozen=True)
class RawMeasurement:
    site: str
    measurement: str
    code: str
    scheme: str
    value: float
    unit_code: str
    mode: str | None = None
    flow: str | None = None
    method: str | None = None
    selection: str | None = None
    derivation: str | None = None
    phase: str | None = None
    view: str | None = None
    document: int = 0


@dataclass
class SRDocument:
    index: int
    manufacturer: str
    model: str
    template: str
    sort_key: tuple
    measurements: list[RawMeasurement] = field(default_factory=list)


def is_adult_echo_report(tags: Mapping[str, Any]) -> bool:
    templates = tags.get("ContentTemplateSequence")
    if isinstance(templates, list):
        for item in templates:
            if isinstance(item, Mapping) and str(item.get("TemplateIdentifier") or "").strip() in ADULT_ECHO_TEMPLATE_IDS:
                return True
    code, _scheme, meaning = _code(tags.get("ConceptNameCodeSequence"))
    return code in ADULT_ECHO_TITLE_CODES or meaning.casefold() == ADULT_ECHO_TITLE_MEANING


def _number(value: Any) -> float | None:
    try:
        number = float(str(value).strip())
    except (TypeError, ValueError):
        return None
    return number if math.isfinite(number) else None


def parse_sr_document(tags: Mapping[str, Any], index: int = 0) -> SRDocument:
    """Every NUM item of one SR with its site and modifiers."""
    template = ""
    templates = tags.get("ContentTemplateSequence")
    if isinstance(templates, list) and templates and isinstance(templates[0], Mapping):
        template = str(templates[0].get("TemplateIdentifier") or "").strip()
    document = SRDocument(
        index=index,
        manufacturer=str(tags.get("Manufacturer") or "").strip(),
        model=str(tags.get("ManufacturerModelName") or "").strip(),
        template=template,
        sort_key=(
            str(tags.get("ContentDate") or ""),
            str(tags.get("ContentTime") or ""),
            _number(tags.get("InstanceNumber")) or 0.0,
            index,
        ),
    )

    def walk(items: Any, site: str, path: tuple[str, ...]) -> None:
        if not isinstance(items, list):
            return
        for item in items:
            if not isinstance(item, Mapping):
                continue
            value_type = str(item.get("ValueType") or "")
            children = item.get("ContentSequence") if isinstance(item.get("ContentSequence"), list) else []
            modifiers: dict[str, str] = {}
            for child in children:
                if isinstance(child, Mapping) and child.get("ValueType") == "CODE":
                    key = _modifier_name_key(_code(child.get("ConceptNameCodeSequence")))
                    if key and key not in modifiers:
                        modifiers[key] = _code(child.get("ConceptCodeSequence"))[2]
            if value_type == "CONTAINER":
                walk(children, modifiers.get(FINDING_SITE) or site, path)
            elif value_type == "NUM":
                measured = item.get("MeasuredValueSequence")
                if not (isinstance(measured, list) and measured and isinstance(measured[0], Mapping)):
                    continue
                number = _number(measured[0].get("NumericValue"))
                if number is None:
                    continue
                code, scheme, meaning = _code(item.get("ConceptNameCodeSequence"))
                unit_code, _unit_scheme, _unit_meaning = _code(measured[0].get("MeasurementUnitsCodeSequence"))
                document.measurements.append(
                    RawMeasurement(
                        site=modifiers.get(FINDING_SITE) or site,
                        measurement=meaning or code,
                        code=code,
                        scheme=scheme,
                        value=number,
                        unit_code=unit_code,
                        mode=modifiers.get(IMAGE_MODE),
                        flow=modifiers.get(FLOW_DIRECTION),
                        method=modifiers.get(MEASUREMENT_METHOD),
                        selection=modifiers.get(SELECTION_STATUS),
                        derivation=modifiers.get(DERIVATION),
                        phase=modifiers.get(CARDIAC_PHASE),
                        view=modifiers.get(IMAGE_VIEW),
                        document=index,
                    )
                )

    walk(tags.get("ContentSequence"), "", ())
    return document


# --------------------------------------------------------------------------------------
# Aggregation
# --------------------------------------------------------------------------------------

_RECENCY = "_recency"
_MAX_RULE_RE = re.compile(r"peak velocity|peak gradient|mean gradient|peak systolic velocity", re.I)
# Machine-private generic items (GE "Velocity", "Percent", ...) without a site carry no meaning.
_GENERIC_PRIVATE_CODES = re.compile(r"^GEU-100[34]-")
_PATIENT_CODES = {"8277-6", "8302-2", "29463-7", "F-008EC", "F-008ED"}


def _uses_max_rule(measurement: str) -> bool:
    return bool(_MAX_RULE_RE.search(measurement))


@dataclass(frozen=True)
class Candidate:
    value: float
    unit: str
    chosen: bool
    document: int
    doc_sort: tuple


def _reduce(candidates: list[Candidate], measurement: str) -> tuple[float, str, int, str]:
    """Reported value, unit, number of samples and the rule applied (see module docstring)."""
    pool = [c for c in candidates if c.chosen] or candidates
    chosen = any(c.chosen for c in candidates)
    if _uses_max_rule(measurement):
        best = max(pool, key=lambda c: c.value)
        return best.value, best.unit, len(candidates), ("chosen, max" if chosen else "max")
    latest_doc = max(c.doc_sort for c in pool)
    latest = [c for c in pool if c.doc_sort == latest_doc]
    value = sum(c.value for c in latest) / len(latest)
    rule = "chosen" if chosen else "mean"
    if len(latest) == 1:
        rule = "chosen" if chosen else "single"
    return value, latest[0].unit, len(candidates), rule


def _round(value: float, unit: str) -> float:
    if unit in {"m/s"}:
        return round(value, 2)
    if unit in {"cm", "cm2"}:
        return round(value, 2)
    if unit in {"mmHg", "%", "ml", "ml/s", "ms", "cm/s"}:
        return round(value, 1)
    return round(value, 2)


def aggregate_measurements(documents: list[SRDocument]) -> list[dict[str, Any]]:
    """One entry per measurement key, in the order of first appearance."""
    order: list[tuple] = []
    groups: dict[tuple, list[Candidate]] = {}
    labels: dict[tuple, dict[str, Any]] = {}
    for document in documents:
        for raw in document.measurements:
            if not raw.site and (_GENERIC_PRIVATE_CODES.match(raw.code) or not raw.measurement):
                continue
            site = raw.site or ("Patient" if raw.code in _PATIENT_CODES else "Unspecified")
            value, unit = normalize_value(raw.value, raw.unit_code, raw.measurement)
            key = (site, raw.measurement, raw.method, raw.mode, raw.flow, raw.phase, raw.view)
            if key not in groups:
                order.append(key)
                groups[key] = []
                labels[key] = {
                    "site": site,
                    "measurement": raw.measurement,
                    "code": raw.code or None,
                    "method": raw.method,
                    "mode": raw.mode,
                    "flowDirection": raw.flow,
                    "cardiacPhase": raw.phase,
                    "view": raw.view,
                }
            groups[key].append(
                Candidate(value=value, unit=unit, chosen=bool(raw.selection), document=document.index,
                          doc_sort=document.sort_key)
            )
    entries: list[dict[str, Any]] = []
    for key in order:
        value, unit, samples, rule = _reduce(groups[key], key[1])
        entry = {**labels[key], "value": _round(value, unit), "unit": unit, "samples": samples, "rule": rule}
        entry = {k: v for k, v in entry.items() if v is not None}
        # Recency of the most recent SR holding this key (internal: picks among summary
        # candidates, removed from the stored result).
        entry[_RECENCY] = max(c.doc_sort for c in groups[key])
        entries.append(entry)
    return entries


# --------------------------------------------------------------------------------------
# Curated summary
# --------------------------------------------------------------------------------------


def _is(text: str | None, *needles: str) -> bool:
    lowered = (text or "").casefold()
    return any(needle in lowered for needle in needles)


def _regurgitant(entry: Mapping[str, Any]) -> bool:
    return _is(entry.get("flowDirection"), "regurg")


def _antegrade_or_unspecified(entry: Mapping[str, Any]) -> bool:
    return not _regurgitant(entry)


def _cw_first(entries: list[Mapping[str, Any]]) -> list[Mapping[str, Any]]:
    """Continuous-wave entries when there are any, else entries without a pulsed mode."""
    cw = [e for e in entries if _is(e.get("mode"), "continuous")]
    if cw:
        return cw
    not_pulsed = [e for e in entries if not _is(e.get("mode"), "pulsed")]
    return not_pulsed or entries


def _summary_item(entries: list[Mapping[str, Any]], *, prefer_max: bool) -> dict[str, Any] | None:
    """Max for velocities and gradients; otherwise the candidate of the most recent SR."""
    if not entries:
        return None
    if prefer_max:
        best = max(entries, key=lambda e: e["value"])
    else:
        # max() keeps the first of equals, so reverse to prefer the later entry of one SR.
        best = max(reversed(entries), key=lambda e: e.get(_RECENCY, ()))
    item = {"value": best["value"], "unit": best["unit"]}
    for key in ("method", "mode", "site", "rule"):
        if best.get(key):
            item[key] = best[key]
    return item


def _select(entries: list[Mapping[str, Any]], *, site: Iterable[str], measurement: Iterable[str],
            codes: Iterable[str] = ()) -> list[Mapping[str, Any]]:
    sites = [s.casefold() for s in site]
    names = [m.casefold() for m in measurement]
    code_set = set(codes)
    selected = []
    for entry in entries:
        entry_site = str(entry.get("site") or "").casefold()
        if sites and entry_site not in sites:
            continue
        name = str(entry.get("measurement") or "").casefold()
        if (code_set and entry.get("code") in code_set) or any(n == name for n in names):
            selected.append(entry)
    return selected


_LVEF_METHOD_PRIORITY = (
    ("biplane", "Biplane"),
    ("4d", "3D"),
    ("3d", "3D"),
    ("auto ef", "2D Auto EF"),
    ("single plane", "Single plane"),
    ("teichholz", "Teichholz"),
    ("cube", "Cube"),
)


def _lvef(entries: list[Mapping[str, Any]]) -> dict[str, Any] | None:
    efs = _select(entries, site=("Left Ventricle",), measurement=("Left Ventricular Ejection Fraction",),
                  codes=("18043-0",))
    if not efs:
        efs = _select(entries, site=(), measurement=("Left Ventricular Ejection Fraction",), codes=("18043-0",))
    if not efs:
        return None
    for needle, _label in _LVEF_METHOD_PRIORITY:
        matching = [e for e in efs if _is(e.get("method"), needle)]
        if matching:
            item = _summary_item(matching, prefer_max=False)
            break
    else:
        item = _summary_item(efs, prefer_max=False)
    if item is not None:
        others = sorted({str(e.get("method")) for e in efs if e.get("method")} - {str(item.get("method"))})
        if others:
            item["otherMethods"] = [
                {"method": m, "value": next(e["value"] for e in efs if e.get("method") == m)} for m in others
            ]
    return item


def build_summary(entries: list[Mapping[str, Any]]) -> dict[str, Any]:
    av = "Aortic Valve"
    lvot = ("Left Ventricle Outflow Tract", "Left Ventricular Outflow Tract")
    tv = "Tricuspid Valve"
    mv = "Mitral Valve"

    def av_doppler(name: str, code: str) -> list[Mapping[str, Any]]:
        return _cw_first([e for e in _select(entries, site=(av,), measurement=(name,), codes=(code,))
                          if _antegrade_or_unspecified(e)])

    av_areas = [e for e in _select(entries, site=(av,), measurement=("Cardiovascular Orifice Area", "Aortic Valve Area"),
                                   codes=("G-038E",)) if _antegrade_or_unspecified(e)]
    ava_vti = [e for e in av_areas if _is(e.get("method"), "velocity time integral", "vti")]
    ava_vmax = [e for e in av_areas if _is(e.get("method"), "peak velocity", "vmax")]
    ava_planimetry = [e for e in av_areas if _is(e.get("method"), "planimetry")]
    ava_other = [e for e in av_areas if e not in ava_vti + ava_vmax + ava_planimetry]

    def tricuspid_regurgitation(name: str, code: str) -> list[Mapping[str, Any]]:
        # The TR jet: regurgitant flow, or continuous-wave when the direction is not recorded.
        # Pulsed-wave inflow samples and PISA alias velocities are not the TR jet.
        found = [e for e in _select(entries, site=(tv,), measurement=(name,), codes=(code,))
                 if not _is(e.get("method"), "proximal isovelocity")]
        regurgitant = [e for e in found if _regurgitant(e) and not _is(e.get("mode"), "pulsed")]
        if regurgitant:
            return regurgitant
        return [e for e in found if not e.get("flowDirection") and _is(e.get("mode"), "continuous")]

    tr = tricuspid_regurgitation("Peak Gradient", "20247-3")
    tr_v = tricuspid_regurgitation("Peak Velocity", "11726-7")

    e_prime_medial = _select(entries, site=("Medial Mitral Annulus",), measurement=("Peak Tissue Velocity",), codes=("59133-9",))
    e_prime_lateral = _select(entries, site=("Lateral Mitral Annulus",), measurement=("Peak Tissue Velocity",), codes=("59133-9",))
    e_over_e_avg = _select(entries, site=(mv,), measurement=("E Velocity to Average Annulus E Velocity",), codes=("GEU-106-0032",))
    e_over_e_lat = _select(entries, site=("Lateral Mitral Annulus",), measurement=("E Velocity to Annulus E Velocity Ratio",), codes=("59111-5",))
    e_over_e_med = _select(entries, site=("Medial Mitral Annulus",), measurement=("E Velocity to Annulus E Velocity Ratio",), codes=("59111-5",))

    summary = {
        "avVmax": _summary_item(av_doppler("Peak Velocity", "11726-7"), prefer_max=True),
        "avMeanGradient": _summary_item(av_doppler("Mean Gradient", "20256-4"), prefer_max=True),
        "avPeakGradient": _summary_item(av_doppler("Peak Gradient", "20247-3"), prefer_max=True),
        "avVti": _summary_item(av_doppler("Velocity Time Integral", "20354-7"), prefer_max=False),
        "ava": _summary_item(ava_vti or ava_vmax or ava_planimetry or ava_other, prefer_max=False),
        "avaVti": _summary_item(ava_vti, prefer_max=False),
        "avaVmax": _summary_item(ava_vmax, prefer_max=False),
        "avaPlanimetry": _summary_item(ava_planimetry, prefer_max=False),
        "lvotDiameter": _summary_item(
            _select(entries, site=lvot, measurement=("Cardiovascular Orifice Diameter", "Diameter"), codes=("G-038F",)),
            prefer_max=False),
        "lvotVti": _summary_item(
            _select(entries, site=lvot, measurement=("Velocity Time Integral",), codes=("20354-7",)), prefer_max=False),
        "lvotVmax": _summary_item(
            _select(entries, site=lvot, measurement=("Peak Velocity",), codes=("11726-7",)), prefer_max=True),
        "lvef": _lvef(entries),
        "trPeakGradient": _summary_item(_cw_first(tr), prefer_max=True),
        "trVmax": _summary_item(_cw_first(tr_v), prefer_max=True),
        "mvE": _summary_item(_select(entries, site=(mv,), measurement=("Mitral Valve E-Wave Peak Velocity",), codes=("18037-2",)), prefer_max=False),
        "mvA": _summary_item(_select(entries, site=(mv,), measurement=("Mitral Valve A-Wave Peak Velocity",), codes=("17978-8",)), prefer_max=False),
        "mvEA": _summary_item(_select(entries, site=(mv,), measurement=("Mitral Valve E to A Ratio",), codes=("18038-0",)), prefer_max=False),
        "ePrimeSeptal": _summary_item(e_prime_medial, prefer_max=False),
        "ePrimeLateral": _summary_item(e_prime_lateral, prefer_max=False),
        "eOverEPrime": _summary_item(e_over_e_avg or e_over_e_lat or e_over_e_med, prefer_max=False),
        "tapse": _summary_item(_select(entries, site=(tv, "Right Ventricle"),
                                       measurement=("Tricuspid Annular Plane Systolic Excursion (TAPSE)",
                                                    "Tricuspid Annular Plane Systolic Excursion"),
                                       codes=("GEU-106-0030", "77913-2")), prefer_max=False),
    }
    if summary["eOverEPrime"] is not None and not e_over_e_avg:
        summary["eOverEPrime"]["site"] = (e_over_e_lat or e_over_e_med)[0].get("site")
    return {key: value for key, value in summary.items() if value is not None}


# --------------------------------------------------------------------------------------
# Aortic stenosis grading from the measured values
# --------------------------------------------------------------------------------------

AS_GRADE_LABELS = {
    "severe": ("Severe AS (measured)", "Sténose aortique sévère (mesurée)"),
    "moderate": ("Moderate AS (measured)", "Sténose aortique modérée (mesurée)"),
    "mild": ("Mild AS (measured)", "Sténose aortique légère (mesurée)"),
    "none": ("No AS by Doppler (measured)", "Pas de sténose aortique au Doppler (mesuré)"),
    "none_or_mild": ("No moderate or severe AS (measured)", "Pas de sténose aortique modérée ou sévère (mesuré)"),
}
_RANK = {"none": 0, "none_or_mild": 1, "mild": 2, "moderate": 3, "severe": 4}
AS_GRADING_GUIDELINE = "ASE/EACVI 2017; ACC/AHA 2020 (Vmax, mean gradient; AVA noted)"


def grade_aortic_stenosis(summary: Mapping[str, Any]) -> dict[str, Any] | None:
    vmax = (summary.get("avVmax") or {}).get("value")
    mean_gradient = (summary.get("avMeanGradient") or {}).get("value")
    ava = (summary.get("ava") or {}).get("value")
    if vmax is None and mean_gradient is None:
        return None
    basis: list[str] = []
    grades: list[str] = []
    if vmax is not None:
        grade_v = "severe" if vmax >= 4.0 else "moderate" if vmax >= 3.0 else "mild" if vmax >= 2.6 else "none"
        grades.append(grade_v)
        basis.append(f"AV Vmax {vmax:.2f} m/s")
    if mean_gradient is not None:
        grade_mg = "severe" if mean_gradient >= 40 else "moderate" if mean_gradient >= 20 else "none_or_mild"
        grades.append(grade_mg)
        basis.append(f"AV mean gradient {mean_gradient:.0f} mmHg")
    grade = max(grades, key=lambda g: _RANK[g])
    if grade == "none_or_mild" and vmax is not None:
        grade = "mild" if vmax >= 2.6 else "none"
    label_en, label_fr = AS_GRADE_LABELS[grade]
    result: dict[str, Any] = {
        "grade": grade,
        "label": label_en,
        "labelFr": label_fr,
        "basis": basis,
        "derivedFrom": "measurements",
        "guideline": AS_GRADING_GUIDELINE,
        "note": (
            "Derived from the sonographer's measured Doppler values in the echo SR by guideline thresholds; "
            "not a physician interpretation. Does not account for prosthetic valves or flow state."
        ),
    }
    if ava is not None:
        result["ava"] = {"value": ava, "unit": "cm2"}
        if ava < 1.0:
            note = f"AVA {ava:.2f} cm2 < 1.0 cm2"
            if grade != "severe":
                # AVA in the severe range with non-severe Vmax and gradient: the grade stays the
                # one of Vmax/gradient, and the discordance is said in the label.
                note += " with non-severe Vmax and mean gradient: discordant grading, consider low-flow, low-gradient AS"
                result["discordant"] = True
                result["label"] = label_en.replace(" (measured)", ", AVA < 1.0 cm2 (measured, discordant)")
                result["labelFr"] = re.sub(r" \(mesurée?\)$", ", surface < 1,0 cm2 (mesurée, discordante)", label_fr)
            result["avaNote"] = note
    return result


# --------------------------------------------------------------------------------------
# Result
# --------------------------------------------------------------------------------------


def _format(item: Mapping[str, Any] | None, digits: int = 2) -> str | None:
    if not item:
        return None
    unit = item.get("unit") or ""
    value = item["value"]
    text = f"{value:.{digits}f}" if isinstance(value, (int, float)) else str(value)
    if "." in text:
        text = text.rstrip("0").rstrip(".")
    return f"{text} {unit}".strip()


def _diagnosis(summary: Mapping[str, Any], grading: Mapping[str, Any] | None) -> dict[str, str]:
    """Display labels to values, in the shape the viewer's generic renderers already read."""
    rows: list[tuple[str, Any]] = [
        ("AV peak velocity (Vmax)", _format(summary.get("avVmax"))),
        ("AV mean gradient", _format(summary.get("avMeanGradient"), 0)),
        ("AV peak gradient", _format(summary.get("avPeakGradient"), 0)),
        ("Aortic valve area", _format(summary.get("ava"))),
        ("LVOT diameter", _format(summary.get("lvotDiameter"))),
        ("LVOT VTI", _format(summary.get("lvotVti"), 1)),
        ("LVEF", _format(summary.get("lvef"), 0)),
        ("TR peak gradient", _format(summary.get("trPeakGradient"), 0)),
        ("Mitral E/A", _format(summary.get("mvEA"))),
        ("E/e'", _format(summary.get("eOverEPrime"), 1)),
    ]
    out = {label: value for label, value in rows if value}
    if summary.get("ava") and summary["ava"].get("method"):
        out["Aortic valve area"] += f" ({summary['ava']['method']})"
    if summary.get("lvef") and summary["lvef"].get("method"):
        out["LVEF"] += f" ({summary['lvef']['method']})"
    if grading:
        out["Aortic stenosis (derived from measurements)"] = grading["label"]
    return out


def build_result(tag_documents: list[Mapping[str, Any]]) -> dict[str, Any] | None:
    """Result JSON for the adult echo SRs of one study, or ``None`` when there are none."""
    documents = [
        parse_sr_document(tags, index)
        for index, tags in enumerate(tag_documents)
        if is_adult_echo_report(tags)
    ]
    if not documents:
        return None
    measurements = aggregate_measurements(documents)
    summary = build_summary(measurements)
    grading = grade_aortic_stenosis(summary)
    measurements = [{k: v for k, v in entry.items() if k != _RECENCY} for entry in measurements]
    return {
        "schema": ECHO_SR_SCHEMA,
        "source": {
            "kind": "dicom-sr",
            "srCount": len(documents),
            "documents": [
                {"manufacturer": d.manufacturer, "model": d.model, "template": d.template or None,
                 "measurementCount": len(d.measurements)}
                for d in documents
            ],
        },
        "measurements": measurements,
        "summary": summary,
        "asGrading": grading,
        "diagnosis": _diagnosis(summary, grading),
        "rules": {
            "repeated": (
                "Values the sonographer chose on the machine (Selection Status) win over the individual samples. "
                "Peak velocities and gradients: maximum. Other measurements: most recent SR, mean of its values."
            ),
            "units": "velocity m/s (tissue Doppler cm/s), length cm, area cm2, volume ml, pressure mmHg",
            "asGrading": AS_GRADING_GUIDELINE,
        },
    }


# --------------------------------------------------------------------------------------



# --------------------------------------------------------------------------------------
# pydicom datasets (SR instances sent in the inference request)
# --------------------------------------------------------------------------------------


def tags_from_dataset(dataset: Any) -> dict[str, Any]:
    """Orthanc ``tags?simplify``-shaped dict (keyword -> str or list of dicts) of a pydicom dataset."""
    out: dict[str, Any] = {}
    for element in dataset:
        keyword = getattr(element, "keyword", "") or ""
        if not keyword or keyword == "PixelData":
            continue
        if getattr(element, "VR", "") == "SQ":
            out[keyword] = [tags_from_dataset(item) for item in element.value]
            continue
        value = element.value
        if isinstance(value, (bytes, bytearray)):
            continue
        if isinstance(value, (list, tuple)) or type(value).__name__ == "MultiValue":
            out[keyword] = "\\".join(str(v) for v in value)
        else:
            out[keyword] = "" if value is None else str(value)
    return out


def is_sr_dataset(dataset: Any) -> bool:
    return str(getattr(dataset, "Modality", "") or "").upper() == "SR"


def build_result_from_datasets(datasets: list[Any]) -> dict[str, Any] | None:
    """echo-sr-measurements/1 result for the SR datasets of a request, or None without an adult echo SR."""
    return build_result([tags_from_dataset(ds) for ds in datasets if is_sr_dataset(ds)])
