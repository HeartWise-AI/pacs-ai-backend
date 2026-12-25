"""Damage to one, two or three fields of a stored result, at every depth, and what is still true of the measurements after
it. Same file in PanEcho and EchoAlign."""

import copy
import itertools
import math
import random

from utils import echo_sr

MISSING = "<missing>"
REASSURING = ("no significant abnormal", "no abnormal", "aucune anomalie")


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


# The normal range of each measurement above, male, and the unit it is in.
_NORMAL = {
    "left ventricle internal end diastolic dimension": ("cm", lambda x: x <= 5.8), "interventricular septum diastolic thickness": ("cm", lambda x: x <= 1.0),
    "peak tissue velocity": ("cm/s", lambda x: x >= 9.5), "inferior vena cava diameter": ("cm", lambda x: x <= 2.1),
    "ascending aortic diameter": ("cm", lambda x: x < 4.0),
}


def sr_is_normal(measured):
    """Whether the measurements, read by echo_sr.py itself, are complete, agree with everything stored beside them, and are
    normal. A measurement that is absent or has another name is another complete SR: nothing in it says otherwise."""
    try:
        entries = measured["measurements"]
        if not entries or not all(isinstance(e["value"], (int, float)) and not isinstance(e["value"], bool) and math.isfinite(e["value"])
                                  and isinstance(e["measurement"], str) and e["measurement"] and isinstance(e["site"], str) for e in entries):
            return False
        entries = [{**e, "unit": e.get("unit") or ""} for e in entries]  # a number without a unit has "" or nothing
        if any(not isinstance(e["unit"], str) for e in entries):
            return False
        whole = sr_result(entries)
        for part in ("derivedFrom", "guideline", "note"):  # texts that no page shows
            (whole["asGrading"] or {}).pop(part, None)
        summary, grading = whole["summary"], whole["asGrading"]
        units = {key: {**item, "unit": item.get("unit") or "" if item.get("unit") in (None, "") else item["unit"]} for key, item in measured["summary"].items()}
        measured = {**measured, "summary": units}
        same = (measured["schema"] == whole["schema"] and leaves_agree(measured["summary"], summary) and set(measured["summary"]) == set(summary)
                and (leaves_agree(measured["asGrading"], grading) if grading else measured.get("asGrading") is None)
                and leaves_agree(measured.get("diagnosis", {}), whole["diagnosis"]))
        value = {key: item["value"] for key, item in summary.items()}
        volumes = [e["value"] for e in entries if e["measurement"].casefold() == "left atrium systolic volume" and e["site"].casefold() == "left atrium"]
        areas = [e["value"] / 1e4 for e in entries if e["measurement"].casefold() == "body surface area" and e["site"].casefold() == "patient"]
        normal = (50 <= value.get("lvef", 60) <= 100 and value.get("tapse", 2) >= 1.65 and value.get("eOverEPrime", 8) < 14.05
                  and value.get("trPeakGradient", 20) < 35.5 and (grading or {}).get("grade") in (None, "none", "none_or_mild")
                  and not (grading or {}).get("discordant")
                  and not (volumes and areas and areas[0] > 0 and volumes[0] / areas[0] >= 34.5))
        for e in entries:
            unit, fine = _NORMAL.get(e["measurement"].casefold(), (None, None))
            normal = normal and (fine is None or e["unit"] == unit and (fine(round(e["value"], 1)) or e["site"].casefold() not in (
                "left ventricle", "right ventricle", "vena cava", "inferior vena cava", "aorta", "ascending aorta")
                or e.get("cardiacPhase") not in (None, "Systole")))
        return bool(same and normal)
    except (KeyError, TypeError, ValueError, AttributeError, OverflowError):
        return False
