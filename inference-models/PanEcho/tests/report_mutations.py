"""Every way to damage one field of a stored result, at every depth. Same file in PanEcho and EchoAlign."""

import copy
import math
import random

MISSING = "<missing>"
PERCENTAGES = {"ejection_fraction", "Left ventricular (LV) ejection fraction", "lvef"}


def paths(value, at=()):
    """Every field: the containers, what is in them, and so on."""
    children = value.items() if isinstance(value, dict) else enumerate(value) if isinstance(value, list) else ()
    for key, child in children:
        yield (*at, key), child
        yield from paths(child, (*at, key))


def _bounded(path, value):
    """The upper limit of a number that has one: 1 for a probability, 100 for a percentage."""
    if path[-1] == "value" and path[-2] in PERCENTAGES or path[-1] in PERCENTAGES:
        return 100
    names = {"probability", "threshold", "probabilities", "binaryProbabilities", "pAny", "pSevere", "pMildModerate", "pNone"}
    return 1 if names & set(map(str, path[-2:])) or isinstance(path[-1], int) and path[0] == "predictions" else None


def damages(path, value):
    """Wrong type, null, NaN, infinite, out of range, empty, missing, unknown name."""
    others = [None, math.nan, math.inf, -math.inf, "", [], {}, ["x"], {"x": 1}, MISSING]
    if isinstance(value, bool):
        others += ["true", 1]
    elif isinstance(value, (int, float)):
        others += ["x", str(value), True, 10 ** 400]
        limit = _bounded(path, value)
        if limit:
            others += [-0.5, limit * 1.5]
    else:
        others += ["x", 7, True]
    return [other for other in others if other != value or type(other) is not type(value)]


def damaged(value, path, other):
    value = copy.deepcopy(value)
    holder = value
    for key in path[:-1]:
        holder = holder[key]
    if isinstance(other, str) and other == MISSING:
        del holder[path[-1]]
    else:
        holder[path[-1]] = copy.deepcopy(other)
    return value


def every_damage(value):
    for path, old in list(paths(value)):
        for other in damages(path, old):
            yield path, other, damaged(value, path, other)


def some_damages(value, count, seed):
    """Two or three fields damaged together, drawn with a fixed seed."""
    draw = random.Random(seed)
    every = [(path, other) for path, old in paths(value) for other in damages(path, old)]
    while count:
        chosen = draw.sample(every, draw.choice([2, 3]))
        result = value
        try:
            for path, other in chosen:
                result = damaged(result, path, other)
        except (KeyError, IndexError, TypeError):  # the second field was in the first
            continue
        count -= 1
        yield chosen, result


def measured_values(**changed):
    """An invented echo-sr-measurements/1 result as echo_sr.py writes it: normal unless changed."""
    v = {"lvef": 62.0, "lvidd": 4.8, "ivsd": 0.9, "ivc": 1.6, "sPrime": 12.0, "tapse": 2.2, "eOverEPrime": 8.0, "tr": 25.0,
         "vmax": 1.3, "mg": 4.0, "ava": 2.4, "bsa": 20000.0, "laVolume": 50.0, "ascending": 3.3, **changed}

    def entry(site, measurement, value, unit, **more):
        return {"site": site, "measurement": measurement, "code": "00000-0", **more, "value": value, "unit": unit,
                "samples": 1, "rule": "mean"}

    cw = {"mode": "Doppler Continuous Wave"}
    measurements = [
        entry("Patient", "Body Surface Area", v["bsa"], "cm2"),
        entry("Left Ventricle", "Left Ventricle Internal End Diastolic Dimension", v["lvidd"], "cm"),
        entry("Left Ventricle", "Interventricular Septum Diastolic Thickness", v["ivsd"], "cm"),
        entry("Left Ventricle", "Left Ventricular Ejection Fraction", v["lvef"], "%", method="Method of Disks, Biplane"),
        entry("Mitral Valve", "E Velocity to Average Annulus E Velocity", v["eOverEPrime"], ""),
        entry("Tricuspid Valve", "Tricuspid Annular Plane Systolic Excursion (TAPSE)", v["tapse"], "cm"),
        entry("Right Ventricle", "Peak Tissue Velocity", v["sPrime"], "cm/s", cardiacPhase="Systole"),
        entry("Left Atrium", "Left Atrium Systolic Volume", v["laVolume"], "ml", method="Method of Disks, Biplane"),
        entry("Vena Cava", "Inferior Vena Cava Diameter", v["ivc"], "cm"),
        entry("Tricuspid Valve", "Peak Gradient", v["tr"], "mmHg", flowDirection="Regurgitant Flow", **cw),
        entry("Aortic Valve", "Peak Velocity", v["vmax"], "m/s", **cw),
        entry("Aortic Valve", "Mean Gradient", v["mg"], "mmHg", **cw),
        entry("Aortic Valve", "Cardiovascular Orifice Area", v["ava"], "cm2"),
        entry("Left Ventricle Outflow Tract", "Cardiovascular Orifice Diameter", 2.1, "cm"),
        entry("Aorta", "Ascending Aortic Diameter", v["ascending"], "cm"),
    ]
    summary = {"avVmax": {"value": v["vmax"], "unit": "m/s", "rule": "max", **cw}, "avMeanGradient": {"value": v["mg"], "unit": "mmHg", **cw},
               "ava": {"value": v["ava"], "unit": "cm2"}, "lvotDiameter": {"value": 2.1, "unit": "cm"},
               "lvef": {"value": v["lvef"], "unit": "%", "method": "Method of Disks, Biplane",
                        "otherMethods": [{"method": "Teichholz", "value": 60.0}]},
               "trPeakGradient": {"value": v["tr"], "unit": "mmHg"}, "eOverEPrime": {"value": v["eOverEPrime"], "unit": ""},
               "tapse": {"value": v["tapse"], "unit": "cm"}}
    severe = v["vmax"] >= 4.0
    grading = {"grade": "severe" if severe else "none", "label": "Severe AS (measured)" if severe else "No AS by Doppler (measured)",
               "labelFr": "Sténose aortique sévère (mesurée)" if severe else "Pas de sténose aortique au Doppler (mesuré)",
               "basis": [f"AV Vmax {v['vmax']:.2f} m/s"], "derivedFrom": "measurements", "guideline": "x", "note": "x",
               "ava": {"value": v["ava"], "unit": "cm2"}}
    return {"schema": "echo-sr-measurements/1", "source": {"kind": "dicom-sr", "srCount": 1}, "measurements": measurements,
            "summary": summary, "asGrading": grading, "diagnosis": {"LVEF": "62 %"}, "rules": {"units": "x"}}


ABNORMAL = {"lvef": 32.0, "lvidd": 6.6, "ivsd": 1.8, "ivc": 2.6, "sPrime": 6.0, "tapse": 1.2, "eOverEPrime": 19.0, "tr": 60.0,
            "vmax": 4.6, "mg": 55.0, "ava": 0.7, "laVolume": 110.0, "ascending": 5.2}
UNGRADED = ("lvotDiameter",)
GRADED_IN_SUMMARY = (3, 4, 5, 9, 10, 11, 12)  # positions in ``measurements`` that are graded from the summary
TEXTS = ("site", "measurement", "method", "flowDirection", "cardiacPhase", "mode")


def measured_irrelevant(path, other):
    """The fields of the measurements that the conclusion does not rest on. The tests prove it for each one: neither
    the normal nor the abnormal conclusion changes."""
    top, last = path[0], path[-1]
    is_text = isinstance(other, str)  # another text, an empty one, or none at all
    return (top in ("source", "diagnosis", "rules")
            or last in ("code", "samples") or top != "asGrading" and last == "rule"
            or top == "summary" and len(path) > 1 and (path[1] in UNGRADED and is_text and (last == "unit" or len(path) == 2 and other == MISSING)
                                     or "otherMethods" in path or last == "mode"
                                     or last == "unit" and path[1] == "eOverEPrime" and (is_text or other is None)
                                     or path[1] in UNGRADED and last == "unit" and other is None)
            or top == "asGrading" and len(path) > 1 and (last in ("derivedFrom", "guideline", "note") or "ava" in path)
            or top == "measurements" and last == "unit" and len(path) == 3 and path[1] in (*GRADED_IN_SUMMARY, 13) and (is_text or other is None))


def measured_undetectable(path, other):
    """An SR has no fixed list of measurements. When one is taken out whole, or gets another name, what is left is a
    complete SR of other measurements: nothing in the result shows it. The basis of the grade and the method of the LVEF are free text."""
    if path[0] == "measurements" and len(path) == 2:
        return isinstance(other, str) and other == MISSING
    if path[0] == "measurements" and len(path) == 3 and path[2] in TEXTS:
        return isinstance(other, str) and (path[2], other) != ("measurement", MISSING) or other is None and path[2] != "measurement"
    if path[:2] == ("asGrading", "basis"):
        return isinstance(other, str) and len(path) == 3 or isinstance(other, list)
    return path == ("summary", "lvef", "method") and (isinstance(other, str) or other is None)
