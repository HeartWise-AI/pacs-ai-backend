"""Damage to one, two or three fields of a stored result, at every depth, and what is still true of the measurements after
it. Same file in PanEcho and EchoAlign."""

import copy
import itertools
import json
import math
import random

from utils import echo_sr

MISSING = "<missing>"
REASSURING = ("no significant abnormal", "no abnormal", "aucune anomalie", "pas d'anomalie")


def reassuring(text):
    return any(words in text.casefold() for words in REASSURING)


def paths(value, at=()):
    """Every field: the containers, what is in them, and so on."""
    children = value.items() if isinstance(value, dict) else enumerate(value) if isinstance(value, list) else ()
    for key, child in children:
        yield (*at, key), child
        yield from paths(child, (*at, key))


def damages(value, twin=MISSING):
    """Wrong type, null, NaN, infinite, out of range, empty, missing, unknown name, and values that another exam can have:
    ``twin``, the same field of the abnormal exam, and numbers in the range."""
    others = [None, math.nan, math.inf, -math.inf, "", [], {}, ["x"], {"x": 1}, MISSING, twin, "No significant abnormality detected"]
    if isinstance(value, bool):
        others += ["true", 1, 0, not value]
    elif isinstance(value, (int, float)):
        others += ["x", str(value), True, 10 ** 400, -0.5, 0, 0.5, 1, 1.5, 3, 45, 150]
    elif isinstance(value, dict) and len(value) > 1 and all(isinstance(v, (int, float)) for v in value.values()):
        others += ["x", 7, True, dict(zip(value, reversed(list(value.values()))))]  # the probabilities of other classes
    elif isinstance(value, list) and len(value) > 1:
        others += ["x", 7, True, value[::-1]]
    else:
        others += ["x", 7, True]
    return [other for other in others if other != value or type(other) is not type(value)]


def at(value, path):
    for key in path:
        try:
            value = value[key]
        except (KeyError, IndexError, TypeError):
            return MISSING
    return value


def damaged(value, *changes):
    """A copy with ``changes``: (path, other) each. KeyError and the like when one was inside another."""
    value = copy.copy(value)
    for path, other in changes:
        holder = value
        for key in path[:-1]:  # only what is on the way to the field is copied
            holder[key] = copy.copy(holder[key])
            holder = holder[key]
        if isinstance(other, str) and other == MISSING:
            del holder[path[-1]]
        else:
            holder[path[-1]] = copy.deepcopy(other)
    return value


def every_damage(value, twin):
    for path, old in list(paths(value)):
        for other in damages(old, at(twin, path)):
            yield [(path, other)], damaged(value, (path, other))


def some_damages(value, twin, count, seed):
    """Two or three fields damaged together, drawn with a fixed seed from all of them. Half of the draws take values of the
    abnormal exam only: each field is then right in itself."""
    draw = random.Random(seed)
    every = [(path, other) for path, old in paths(value) for other in damages(old, at(twin, path))]
    plausible = [(path, at(twin, path)) for path, old in paths(value) if at(twin, path) not in (MISSING, old)]
    while count:
        chosen = draw.sample(plausible if count % 2 and len(plausible) > 3 else every, draw.choice([2, 3]))
        try:
            result = damaged(value, *chosen)
        except (KeyError, IndexError, TypeError):  # the second field was in the first
            continue
        count -= 1
        yield chosen, result


def mixed(value, twin, fields):
    """Every way to have one, two or three of ``fields``, which all say the same thing, from the other exam."""
    for size in (1, 2, 3):
        for chosen in itertools.combinations([path for path in fields if at(value, path) != at(twin, path)], size):
            changes = [(path, at(twin, path)) for path in chosen]
            yield changes, damaged(value, *changes)


def as_earlier(stored, version):
    """A stored EchoAlign answer without a highlight as 0.1.11 or 0.1.12 wrote it: a measured row did not have the source of
    its measurement, the outputs of ``notAnEstimate`` had an error band and no note, and the French texts had no space before the colon of a value."""
    known = {"label", "labelFr", "site", "measurement", "value", "unit", "display", "derived"}
    bands = {"rvsp": 26.5, "pa_pressure": None, "aortic_root_dimension": 0.57}
    report = stored["structuredReport"]
    sections = [{**section, "measured": [{key: part for key, part in row.items() if key in known} for row in section["measured"]],
                 "ai": [{**{key: part for key, part in row.items() if key != "detail"}, "band": bands[row["key"]]} if row["key"] in bands else row
                        for row in section["ai"]]}
                for section in report["sections"]]
    for section in sections:
        if "vmaxDetail" in section.get("asScreening", {}):
            section["asScreening"] = {**{key: part for key, part in section["asScreening"].items() if key != "vmaxDetail"}, "vmaxBand": 1.14}
    lines = [item for item in report["conclusion"] if item["concept"] != "abnormalNotRetained"]  # since 0.1.14
    stored = {**stored, "structuredReport": {**report, "thresholdsVersion": version, "sections": sections, "conclusion": lines}}
    return json.loads(json.dumps(stored, ensure_ascii=False).replace("estimation IA : ", "estimation IA: ").replace("(mesuré : ", "(mesuré: "))


def leaves_agree(stored, rebuilt):
    """Whether every field of ``stored`` that ``rebuilt`` has is equal there (a copy that is absent says nothing)."""
    if isinstance(rebuilt, dict):
        return isinstance(stored, dict) and all(leaves_agree(stored[key], rebuilt[key]) for key in rebuilt if key in stored)
    return stored == rebuilt and isinstance(stored, bool) == isinstance(rebuilt, bool)


# --------------------------------------------------------------------------------------------- measurements


def sr_result(measurements):
    """What echo_sr.py stores for these measurements."""
    summary = echo_sr.build_summary(measurements)
    grading = echo_sr.grade_aortic_stenosis(summary)
    return copy.deepcopy({"schema": "echo-sr-measurements/1", "source": {"kind": "dicom-sr", "srCount": 1}, "measurements": measurements,
                          "summary": summary, "asGrading": grading, "diagnosis": echo_sr._diagnosis(summary, grading), "rules": {"units": "x"}})


ABNORMAL = {"lvef": 32.0, "lvidd": 6.6, "ivsd": 1.8, "ivc": 2.6, "sPrime": 6.0, "tapse": 1.2, "eOverEPrime": 19.0, "tr": 60.0,
            "vmax": 4.6, "mg": 55.0, "ava": 0.7, "laVolume": 110.0, "ascending": 5.2}


def measured_values(**changed):
    """An invented echo-sr-measurements/1 result: normal unless changed."""
    v = {"lvef": 62.0, "lvidd": 4.8, "ivsd": 0.9, "ivc": 1.6, "sPrime": 12.0, "tapse": 2.2, "eOverEPrime": 8.0, "tr": 25.0,
         "vmax": 1.3, "mg": 4.0, "ava": 2.4, "bsa": 20000.0, "laVolume": 50.0, "ascending": 3.3, **changed}

    def entry(site, measurement, value, unit, code="00000-0", **more):
        return {"site": site, "measurement": measurement, "code": code, **more, "value": value, "unit": unit, "samples": 1, "rule": "mean"}

    cw = {"mode": "Doppler Continuous Wave"}
    return sr_result([
        entry("Patient", "Body Surface Area", v["bsa"], "cm2"),
        entry("Left Ventricle", "Left Ventricle Internal End Diastolic Dimension", v["lvidd"], "cm"),
        entry("Left Ventricle", "Interventricular Septum Diastolic Thickness", v["ivsd"], "cm"),
        entry("Left Ventricle", "Left Ventricular Ejection Fraction", v["lvef"], "%", "18043-0", method="Method of Disks, Biplane"),
        entry("Mitral Valve", "E Velocity to Average Annulus E Velocity", v["eOverEPrime"], "", "GEU-106-0032"),
        entry("Tricuspid Valve", "Tricuspid Annular Plane Systolic Excursion (TAPSE)", v["tapse"], "cm", "GEU-106-0030"),
        entry("Right Ventricle", "Peak Tissue Velocity", v["sPrime"], "cm/s", cardiacPhase="Systole"),
        entry("Left Atrium", "Left Atrium Systolic Volume", v["laVolume"], "ml", method="Method of Disks, Biplane"),
        entry("Vena Cava", "Inferior Vena Cava Diameter", v["ivc"], "cm"),
        entry("Tricuspid Valve", "Peak Gradient", v["tr"], "mmHg", "20247-3", flowDirection="Regurgitant Flow", **cw),
        entry("Aortic Valve", "Peak Velocity", v["vmax"], "m/s", "11726-7", **cw),
        entry("Aortic Valve", "Mean Gradient", v["mg"], "mmHg", "20256-4", **cw),
        entry("Aortic Valve", "Cardiovascular Orifice Area", v["ava"], "cm2", "G-038E"),
        entry("Left Ventricle Outflow Tract", "Cardiovascular Orifice Diameter", 2.1, "cm", "G-038F"),
        entry("Aorta", "Ascending Aortic Diameter", v["ascending"], "cm"),
    ])


CW, JET = {"mode": "Doppler Continuous Wave"}, {"mode": "Doppler Continuous Wave", "flowDirection": "Regurgitant Flow"}
LVOT, TISSUE = "Left Ventricle Outflow Tract", "Peak Tissue Velocity"
# Every measured value that the report uses, as the SR has it, and the lowest and highest value that can be true. Written
# here again so that the tests do not take them from the file they test.
BOUNDS = {
    "lvef": ("Left Ventricle", "Left Ventricular Ejection Fraction", "%", {}, 1, 100),
    "gls": ("Left Ventricle", "Global Peak Longitudinal Strain", "%", {}, 0.1, 50),
    "lvidd": ("Left Ventricle", "Left Ventricle Internal End Diastolic Dimension", "cm", {}, 1, 15),
    "lvedv": ("Left Ventricle", "Left Ventricular End Diastolic Volume", "ml", {}, 10, 1500),
    "ivsd": ("Left Ventricle", "Interventricular Septum Diastolic Thickness", "cm", {}, 0.2, 6),
    "lvpwd": ("Left Ventricle", "Left Ventricle Posterior Wall Diastolic Thickness", "cm", {}, 0.2, 6),
    "wmsi": ("Left Ventricle", "LV Wall Motion Score Index", "", {}, 1, 5),
    "lvotPeakGradient": (LVOT, "Peak Gradient", "mmHg", {}, 0.1, 400),
    "lvotDiameter": (LVOT, "Cardiovascular Orifice Diameter", "cm", {}, 0.5, 5),
    "lvotVti": (LVOT, "Velocity Time Integral", "cm", {}, 1, 150),
    "lvotVmax": (LVOT, "Peak Velocity", "m/s", {}, 0.05, 12),
    "eOverEPrime": ("Mitral Valve", "E Velocity to Average Annulus E Velocity", "", {}, 0.5, 150),
    "ePrimeSeptal": ("Medial Mitral Annulus", TISSUE, "cm/s", {}, 0.3, 60),
    "ePrimeLateral": ("Lateral Mitral Annulus", TISSUE, "cm/s", {}, 0.3, 60),
    "mvE": ("Mitral Valve", "Mitral Valve E-Wave Peak Velocity", "m/s", {}, 0.05, 6),
    "mvA": ("Mitral Valve", "Mitral Valve A-Wave Peak Velocity", "m/s", {}, 0.05, 6),
    "mvEA": ("Mitral Valve", "Mitral Valve E to A Ratio", "", {}, 0.05, 30),
    "mvMeanGradient": ("Mitral Valve", "Mean Gradient", "mmHg", {}, 0.1, 100),
    "tapse": ("Tricuspid Valve", "Tricuspid Annular Plane Systolic Excursion (TAPSE)", "cm", {}, 0.1, 6),
    "rvSPrime": ("Right Ventricle", TISSUE, "cm/s", {"cardiacPhase": "Systole"}, 0.5, 60),
    "rvBasal": ("Right Ventricle", "Right Ventricular Base Minor Axis Diastolic Dimension", "cm", {}, 0.5, 15),
    "laVolume": ("Left Atrium", "Left Atrium Systolic Volume", "ml", {}, 2, 3000),
    "laviReported": ("Left Atrium", "Left Atrial End Systolic Volume Index", "ml/m2", {}, 1, 1500),
    "raArea": ("Right Atrium", "Right Atrium Systolic Area", "cm2", {}, 1, 300),
    "ivc": ("Vena Cava", "Inferior Vena Cava Diameter", "cm", {}, 0, 6),
    "avVmax": ("Aortic Valve", "Peak Velocity", "m/s", CW, 0.1, 12),
    "avMeanGradient": ("Aortic Valve", "Mean Gradient", "mmHg", CW, 0.1, 250),
    "avPeakGradient": ("Aortic Valve", "Peak Gradient", "mmHg", CW, 0.1, 400),
    "avVti": ("Aortic Valve", "Velocity Time Integral", "cm", CW, 1, 300),
    "ava": ("Aortic Valve", "Cardiovascular Orifice Area", "cm2", {}, 0.05, 15),
    "avaVti": ("Aortic Valve", "Cardiovascular Orifice Area", "cm2", {"method": "Continuity Equation by Velocity Time Integral"}, 0.05, 15),
    "avaVmax": ("Aortic Valve", "Cardiovascular Orifice Area", "cm2", {"method": "Continuity Equation by Peak Velocity"}, 0.05, 15),
    "avaPlanimetry": ("Aortic Valve", "Cardiovascular Orifice Area", "cm2", {"method": "Planimetry"}, 0.05, 15),
    "avPht": ("Aortic Valve", "Pressure Half-Time", "ms", {"flowDirection": "Regurgitant Flow"}, 10, 5000),
    "trPeakGradient": ("Tricuspid Valve", "Peak Gradient", "mmHg", JET, 0.5, 250),
    "trVmax": ("Tricuspid Valve", "Peak Velocity", "m/s", JET, 0.1, 8),
    "pvPeakGradient": ("Pulmonic Valve", "Peak Gradient", "mmHg", {}, 0.1, 300),
    "aorticRoot": ("Aortic Root", "Aortic Root Diameter", "cm", {}, 0.5, 20),
    "ascendingAorta": ("Aorta", "Ascending Aortic Diameter", "cm", {}, 0.5, 20),
    "bsa": ("Patient", "Body Surface Area", "cm2", {}, 3000, 50000),
}


def with_measurement(key, value, base=None):
    """The normal SR in which this measurement has this value, alone of its kind."""
    site, name, unit, more, _low, _high = BOUNDS[key]
    entry = {"site": site, "measurement": name, "code": "00000-0", **more, "value": value, "unit": unit, "samples": 1, "rule": "mean"}
    others = [e for e in (base or measured_values())["measurements"] if (e["site"], e["measurement"]) != (site, name)]
    return sr_result([*others, entry])


# Quantities that only the models estimate.
AI_BOUNDS = {"lvids": (0.5, 15), "lvesv": (2, 1500), "lvsv": (2, 500), "rvsp": (1, 250), "paPressure": (1, 250), "laDimension": (0.5, 20), "raLength": (0.5, 25)}
# The highest estimate of a model, where it is lower than the highest measured value.
AI_MAX = {"lvidd": 12, "lvids": 12, "rvBasal": 12, "laDimension": 12, "raLength": 12, "aorticRoot": 8, "avVmax": 8, "rvsp": 200,
          "paPressure": 200, "trPeakGradient": 200, "avMeanGradient": 200, "avPeakGradient": 256}


def possible(quantity, value):
    """Whether a model can estimate this."""
    low, high = AI_BOUNDS.get(quantity) or BOUNDS[quantity][-2:]
    return low <= value <= min(high, AI_MAX.get(quantity, high))


# What a number of ``measured_values`` can be changed to without a finding: its site, its unit, the lowest and the highest
# value. A list to compare with and no rule: a number that is not in it has to change the page.
UNCHANGED = {
    "body surface area": ("patient", "cm2", 3000, 50000), "left ventricle internal end diastolic dimension": ("left ventricle", "cm", 1, 5.84),
    "interventricular septum diastolic thickness": ("left ventricle", "cm", 0.2, 1.04), "left ventricular ejection fraction": (None, "%", 49.5, 100),
    "e velocity to average annulus e velocity": ("mitral valve", "", 0.5, 14.04), "tricuspid annular plane systolic excursion (tapse)": ("tricuspid valve", "cm", 1.65, 6),
    "peak tissue velocity": ("right ventricle", "cm/s", 9.45, 60), "left atrium systolic volume": ("left atrium", "ml", 2, 3000),
    "inferior vena cava diameter": ("vena cava", "cm", 0, 2.14), "peak gradient": ("tricuspid valve", "mmHg", 0.5, 35.49),
    "peak velocity": ("aortic valve", "m/s", 0.1, 2.594), "mean gradient": ("aortic valve", "mmHg", 0.1, 19.99),
    "cardiovascular orifice area": ("aortic valve", "cm2", 1.0, 15), "cardiovascular orifice diameter": ("left ventricle outflow tract", "cm", 0.5, 5),
    "ascending aortic diameter": ("aorta", "cm", 0.5, 3.94),
}


def still_the_normal_sr(measured):
    """Whether the damage changed nothing that the report reads, or gave another complete SR without a finding: everything
    stored beside the measurements is what echo_sr.py gives for them, and each number is in ``UNCHANGED``. A measurement
    that is absent, or has a name or a site that the report does not know, says nothing."""
    try:
        entries = [{**e, "unit": e.get("unit") or ""} for e in measured["measurements"]]  # without a unit: "" or nothing
        for e in entries:
            if (isinstance(e["value"], bool) or not isinstance(e["value"], (int, float)) or not math.isfinite(e["value"])
                    or not all(isinstance(e[key], str) and e[key] or key == "unit" and e[key] == "" for key in ("measurement", "site", "unit"))):
                return False
            site, unit, low, high = UNCHANGED.get(e["measurement"].casefold(), (None, None, None, None))
            if unit is None or site not in (None, e["site"].casefold()) or site == "right ventricle" and e.get("cardiacPhase") not in (None, "Systole"):
                continue
            if e["unit"] != unit or not low <= e["value"] <= high:
                return False
        if not entries:
            return False
        value = {e["measurement"].casefold(): e["value"] for e in entries if UNCHANGED.get(e["measurement"].casefold(), " ")[0] == e["site"].casefold()}
        volume, area = value.get("left atrium systolic volume"), value.get("body surface area")
        if None not in (volume, area) and not 0.1 <= volume / area * 1e4 < 34.5:
            return False
        whole = sr_result(entries)
        for part in ("derivedFrom", "guideline", "note"):  # texts that no page shows
            (whole["asGrading"] or {}).pop(part, None)
        summary = {key: {**item, "unit": item.get("unit") or "" if item.get("unit") in (None, "") else item["unit"]} for key, item in measured["summary"].items()}
        return (measured["schema"] == whole["schema"] and set(summary) == set(whole["summary"]) and leaves_agree(summary, whole["summary"])
                and (leaves_agree(measured["asGrading"], whole["asGrading"]) if whole["asGrading"] else measured.get("asGrading") is None)
                and leaves_agree(measured.get("diagnosis", {}), whole["diagnosis"]))
    except (KeyError, TypeError, ValueError, AttributeError, OverflowError):
        return False
