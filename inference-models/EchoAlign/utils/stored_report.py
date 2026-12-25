"""A stored EchoAlign report, built again from the numbers it was made of.

``POST /inference/render-report`` gets the stored result without the SR it was made with: the measured values are only in
the rows of its report. ``rebuilt`` reads the outputs of the model (``echo_report.read_inputs``) and the measured rows,
builds the report again with the wording of its version, and draws it only when it is equal to the stored one. So no
sentence, flag or percentage of a stored report is drawn because it is stored."""

import json
import re
from typing import Any, Dict, List, Mapping, Optional, Tuple

from utils import echo_report as er

# Thresholds versions of 0.1.11 and 0.1.12: "no abnormality" was also said beside an AI result that the measured values
# overrule. Their other sentences and their rows are those of today.
EARLIER = ("2026-12-24.1", "2026-12-25.1")
_NOT_METHOD = re.compile(r"flow|systol|diastol|doppler|mode|apical|parasternal|view", re.IGNORECASE)


def _measurement(row: Mapping[str, Any]) -> Dict[str, Any]:
    """The measurement of a row of the report. Its label ends with the method, the flow, the phase and the mode as one
    text: each is recognised by its words, and ``methods`` lists what the method can be."""
    if not all(isinstance(row.get(key), str) for key in ("label", "site", "measurement", "unit")) or er._number(row.get("value")) is None:
        raise ValueError("a measured row")
    entry = {"site": row["site"], "measurement": row["measurement"], "value": row["value"], "unit": row["unit"]}
    base = er._measurement_label(entry)
    text = row["label"][len(base):]
    if not row["label"].startswith(base) or text and not (text.startswith(" (") and text.endswith(")")):
        raise ValueError("the label of a measured row")
    words = text[2:-1].split(", ") if text else []
    count = next((i for i, word in enumerate(words) if _NOT_METHOD.search(word)), len(words))
    orders = [count, *(i for i in range(len(words) + 1) if i != count)]
    phase = next((word for word in words if re.search("systol|diastol", word, re.IGNORECASE)), None)
    return {**entry, "label": row["label"], "methods": [", ".join(words[:i]) or None for i in orders],
            "method": text[2:-1], "mode": text[2:-1], "cardiacPhase": phase,
            "flowDirection": next((word for word in words if "flow" in word.casefold()), None)}


def _said(spec: Mapping[str, Any], entry: Mapping[str, Any], said: str) -> Optional[Dict[str, Any]]:
    """The entry with the method that the stored lines name beside this value, or None when they do not name it."""
    value = float(entry["value"]) * float(spec.get("scale", 1.0))
    metric = {"value": abs(value) if spec.get("abs") else value, "unit": spec.get("unit", ""), "label": spec["label"],
              "digits": spec.get("digits", 1)}
    texts = [(er._metric_text({**metric, "method": method}, "en"), method) for method in entry["methods"]]
    found = [pair for pair in texts if pair[0] in said]
    return {**entry, "method": max(found, key=lambda pair: len(pair[0]))[1]} if found else None


def _measured(report: Mapping[str, Any], sex: Optional[str], cfg: Mapping[str, Any]
              ) -> Tuple[Optional[Dict[str, Any]], List[Dict[str, Any]], Dict[str, List[Dict[str, Any]]]]:
    """(measurements, summary and grade; findings; rows) of the measured values of a stored report."""
    entries: List[Dict[str, Any]] = []
    rows: Dict[str, List[Dict[str, Any]]] = {}
    computed: Dict[str, Dict[str, Any]] = {}
    for section in report["sections"]:
        for row in section["measured"]:
            if row.get("derived"):
                name = next(name for name in ("lavi", "lvedvi") if row["label"].startswith(cfg["derivedMetrics"][name]["label"]["en"] + " ("))
                spec, home = cfg["derivedMetrics"][name], {"lavi": "atria", "lvedvi": "lv"}[name]
                if er._number(row.get("value")) is None or name in computed:
                    raise ValueError("a computed value")
                computed[name] = {"value": row["value"], "unit": spec["unit"], "label": spec["label"], "digits": spec["digits"],
                                  "method": None, "derived": True}
                drawn = {"label": f"{spec['label']['en']} (computed from the SR volume and BSA)",
                         "labelFr": f"{spec['label']['fr']} (calculé à partir du volume et de la SC du SR)",
                         "value": row["value"], "unit": spec["unit"], "derived": True,
                         "display": er.format_value(row["value"], spec["unit"], spec["digits"])}
            else:
                entry = _measurement(row)
                entries.append(entry)
                home = er.route_sr_measurement(entry, cfg)
                drawn = {**{key: entry[key] for key in ("label", "site", "measurement", "value", "unit")},
                         "display": er.format_value(entry["value"], entry["unit"], er._digits_for(entry["unit"]))}
            rows.setdefault(home, []).append(drawn)
    grade = next((section.get("measuredGrade") for section in report["sections"] if section["id"] == "av"), None)
    said = " ".join([item["text"]["en"] for item in report["conclusion"] if item["source"] == "measured"]
                    + [note["en"] for section in report["sections"] for note in section["notes"]])
    summary: Dict[str, Any] = {}
    specs = {spec["summary"]: spec for spec in cfg["metrics"].values() if isinstance(spec, Mapping) and spec.get("summary")}
    for key, spec in specs.items():
        found, pool = er.summary_candidates(cfg["summarySources"][key], entries)
        if not pool:
            continue
        # The SR of a measurement is not stored: of several, the one that the lines name, else one that is normal.
        named = next(filter(None, (_said(spec, entry, said) for entry in [*found, *pool])), None)
        summary[key] = named or next((e for e in found if not _abnormal(key, spec, e, sex, cfg)), found[0] if found else pool[0])
    values = {}
    for key in ("avVmax", "avMeanGradient"):
        found, _pool = er.summary_candidates(cfg["summarySources"][key], entries)
        values[key] = found[0]["value"] if found else None
    areas = [e["value"] for e in er.summary_candidates(cfg["summarySources"]["ava"], entries)[0]] or [None]
    grades = [er.grade_stenosis(values["avVmax"], values["avMeanGradient"], area, cfg) for area in areas]
    same = [i for i, g in enumerate(grades) if g and grade and grade.get("en") == g["label"] and grade.get("avaNote") == g["avaNote"]]
    stenosis_text = [i for i in same if areas[i] is not None and f"AVA {areas[i]:.2f} cm²" in said]
    index = (stenosis_text or same or [0])[0]
    for key, value in (*values.items(), ("ava", areas[index])):
        if value is not None:
            summary[key] = {"value": value}
    measured = {"measurements": [], "summary": summary, "asGrading": grades[index]}
    for entry in entries:
        named = next(filter(None, (_said(spec, entry, said) for spec in cfg["metrics"].values()
                                   if isinstance(spec, Mapping) and not spec.get("summary") and er._metric_from_measurements(spec, [entry]))), None)
        measured["measurements"].append(named or entry)
    metrics = er.measured_metrics(measured, cfg)
    metrics.update(computed)
    # A measurement without a site has no row, only its line.
    for name, spec in cfg["metrics"].items():
        if name != "comment" and name not in metrics:
            text = re.search(rf"(?<!\w){re.escape(spec['label']['en'])} (-?\d+(?:\.\d+)?)(?: {re.escape(spec['unit'])})?(?: \(([^;]+?)\))?(?=[;)]|$)", said)
            if text:
                metrics[name] = {"value": float(text.group(1)), "unit": spec["unit"], "label": spec["label"], "digits": spec["digits"],
                                 "method": text.group(2)}
    if "lavi" not in metrics and "laviReported" in metrics:
        metrics["lavi"] = {**metrics["laviReported"], "label": cfg["derivedMetrics"]["lavi"]["label"]}
    return measured, er.measured_findings(measured, sex, cfg, metrics), rows


def _abnormal(key: str, spec: Mapping[str, Any], entry: Mapping[str, Any], sex: Optional[str], cfg: Mapping[str, Any]) -> bool:
    metric = next(name for name, other in cfg["metrics"].items() if other is spec)
    return any(er.grade_value(rule, float(entry["value"]), sex, spec.get("digits")) for rule in cfg["measuredRules"] if rule["metric"] == metric)


def rebuilt(result: Mapping[str, Any], report: Mapping[str, Any]) -> Dict[str, Any]:
    """The report of ``result``, equal to the stored one, or ValueError."""
    cfg = er.load_config()
    version, sex = report.get("thresholdsVersion"), report.get("sex")
    if version not in (*EARLIER, cfg["version"]) or sex not in (None, "male", "female"):
        raise ValueError("its version or the sex is unknown")
    read, skip, ai_unread = er._read_ai(er.MODEL_ECHOALIGN, {key: result[key] for key in ("predictions", "diagnosis") if key in result}, cfg)
    measured, findings, rows = _measured(report, sex, cfg)
    # What could not be read then is not stored, only that it was so.
    missing = f"{(report.get('incompleteText') or {}).get('en')}"
    lost = [key for key in ("measuredNotRead", "measuredPartlyNotRead") if cfg["strings"][key]["en"] in missing]
    earlier = version in EARLIER
    again = er.assemble(er.MODEL_ECHOALIGN, er.Reading(read, measured, skip, ai_unread, lost), findings, rows, sex, cfg,
                        overruled_is_normal=earlier)
    again = {**json.loads(json.dumps(again)), "thresholdsVersion": version}
    if again != report:
        parts = sorted(key for key in {*again, *report} if again.get(key) != report.get(key))
        raise ValueError(f"{', '.join(parts)} differ from its numbers")
    problem = er.contradiction(again, cfg, overruled_is_normal=earlier)
    if problem:
        raise ValueError(problem)
    return again


def rebuilt_not_assessed(result: Mapping[str, Any], failed: Any) -> Dict[str, Any]:
    """The same for a report that could not be built: the sentence and what the AI flagged then. 0.1.11 and 0.1.12 did not
    list the values of a regression, a list made without the thresholds file has the names of the model, and one made when
    the numbers could not be written has none."""
    if not isinstance(failed, Mapping) or failed.get("text") != er.NOT_ASSESSED or not isinstance(failed.get("complete"), bool):
        raise ValueError("its sentence")
    value = {key: result[key] for key in ("predictions", "diagnosis") if key in result}
    lists = [er.not_assessed(er.MODEL_ECHOALIGN, value, sex) for sex in (None, "male", "female")]
    if failed["complete"] and not lists[0]["complete"]:
        raise ValueError("it says that all AI results were read")
    options = [found["aiFlagged"] for found in lists]
    options.append([item for item in options[0] if " ± " not in item["en"]])
    if not failed["complete"]:
        options.append(er._flagged_without_thresholds(er.MODEL_ECHOALIGN, value))
        options.extend(er._flagged_by_ai(er.MODEL_ECHOALIGN, value, sex, names_only=True)[0] for sex in (None, "male", "female"))
    if failed.get("aiFlagged") not in options:
        raise ValueError("what it lists differs from the AI results")
    return {"text": dict(er.NOT_ASSESSED), "aiFlagged": failed["aiFlagged"], "complete": failed["complete"]}
