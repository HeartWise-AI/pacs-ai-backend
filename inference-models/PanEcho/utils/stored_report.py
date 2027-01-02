"""A stored report of EchoAlign or PanEcho, built again from the numbers it was made of. Same file in both models.

``POST /inference/render-report`` gets the stored result without the SR it was made with: the measured values are only in
the rows of its report. ``rebuilt`` reads the outputs of the model (``echo_report.read_inputs``) and the measured rows,
builds the report again with the wording of its version, and draws it only when it is equal to the stored one. So no
sentence, flag or percentage of a stored report is drawn because it is stored.

A measured value comes from a measured row with its number, unit and source, never from a sentence. Up to 0.1.12 an ejection
fraction or LAVI without a site was graded and had no row. When that is all that a report of that time has more than its
numbers give, it is drawn without that value and says so (``_without_row``); it is never drawn as normal. Every other report
that rests on a value that it does not show is not drawn.

A report of 0.1.14 or of PanEcho 1.3.4 (``BEFORE_NAMES``) is drawn as it is, without the names of the rows that its conclusion points to.
A report of 0.1.13 or of PanEcho 1.3.3 (``BEFORE_POINTER``) is compared with what the rules of its time give, and drawn as it is.
A report up to that version can show a value that no patient can have: a number of the model above ``plausibleRanges.aiMax``, or a
measurement that is only shown (``plausibleRanges.sign``). It is compared with its numbers in the same way, and then drawn with the
rules of today and their version: without the value, which it names, and never as normal. The same for a value of which nothing says
whether a patient can have it (``echo_report.uncertain_values``): it is shown, named, and the report is not drawn as normal.

PanEcho: from 1.3.3. The percentages of its earlier reports cannot be calculated again, so they are not drawn."""

import itertools
import json
import re
from typing import Any, Dict, Iterable, List, Mapping, Optional, Tuple

from utils import echo_report as er

# Thresholds versions of 0.1.11 and 0.1.12: "no abnormality" was also said beside an AI result that the measured values
# overrule. Their other sentences and their rows are those of today.
EARLIER = ("2026-12-24.1", "2026-12-25.1")
# Thresholds version of 0.1.13 and of PanEcho 1.3.3: a conclusion with findings did not point to the highlighted rows it leaves out.
BEFORE_POINTER = "2026-12-25.12"
# Thresholds version of 0.1.14 and of PanEcho 1.3.4: that sentence did not name the rows. Every other rule is the one of today.
BEFORE_NAMES = "2026-12-25.13"
# The parts of a stored result that the report was made of.
OUTPUTS = {er.MODEL_ECHOALIGN: ("predictions", "diagnosis"),
           er.MODEL_PANECHO: ("predictions", "diagnosis", "binaryProbabilities", "asScreening", "viewSelection")}


def _is_row(row: Any) -> bool:
    return (isinstance(row, Mapping) and all(isinstance(row.get(key), str) for key in ("label", "site", "measurement", "unit"))
            and er._number(row.get("value")) is not None)


def _sections_rows(report: Mapping[str, Any]) -> Tuple[List[Mapping[str, Any]], List[Mapping[str, Any]]]:
    """(the measured rows, the computed ones)."""
    rows = [row for section in report["sections"] for row in section["measured"]]
    plain = [row for row in rows if not row.get("derived")]
    if not all(_is_row(row) for row in plain):
        raise ValueError("a measured row")
    return plain, [row for row in rows if row.get("derived")]


# --------------------------------------------------------------------------- since thresholds 2026-12-25.11


def _measured(report: Mapping[str, Any], cfg: Mapping[str, Any]) -> Tuple[Optional[Dict[str, Any]], List[Dict[str, Any]]]:
    """(measurements, summary and grade; the values that could not be true). The rows have the source of their measurement,
    so they are read as the SR was (``echo_report._read_measured``)."""
    plain, computed = _sections_rows(report)
    entries = [{key: row[key] for key in ("site", "measurement", "value", "unit", *er.ROW_SOURCE) if key in row and key != "summaryKeys"} for row in plain]
    summary: Dict[str, Any] = {}
    for row, entry in zip(plain, entries):
        for key in row.get("summaryKeys", []):
            if key in summary:
                raise ValueError("two rows for one value")
            summary[key] = entry
    areas = [row.get("bodySurfaceArea") for row in computed]
    if areas:
        if any(area != areas[0] or not isinstance(area, Mapping) for area in areas):
            raise ValueError("the body surface area of a computed value")
        entries.append({"site": "Patient", "measurement": "Body Surface Area", "value": areas[0].get("value"), "unit": areas[0].get("unit")})
    unread: List[str] = []
    grading = er.grade_stenosis(*((summary.get(key) or {}).get("value") for key in er._STENOSIS_VALUES), cfg)
    impossible: List[Dict[str, Any]] = []
    measured = er._read_measured({"schema": "echo-sr-measurements/1", "measurements": entries, "summary": summary, "asGrading": grading},
                                 cfg, unread, impossible)
    if unread or impossible:
        raise ValueError(f"its measured rows ({', '.join(unread)})")
    return measured if entries else None, _impossible(report, cfg)


def _impossible(report: Mapping[str, Any], cfg: Mapping[str, Any]) -> List[Dict[str, Any]]:
    """The measured values that were left out because they cannot be true, when that is so of the numbers stored for them."""
    found = []
    for item in report.get("impossibleValues") or []:
        if item["source"] != "measured":
            continue  # those of the model are read from its outputs again
        quantity, value, unit = item["quantity"], er._number(item["value"]), item["unit"]
        if quantity is None:
            entry = {"measurement": item["name"]["en"], "unit": unit, "value": value, **{key: item[key] for key in er.VALUE_SOURCE if key in item}}
            wrong = (er._is_name(item["name"]["en"]) and isinstance(unit, str) and er.cannot_be_true(entry, cfg)
                     and all(er._is_name(item[key]) for key in er.VALUE_SOURCE if key in item))
            if "canBeNegative" not in cfg["plausibleRanges"]["sign"]:  # until 2026-12-25.12 the site was not stored
                wrong = wrong and "site" in item and (er.route_sr_measurement(entry, cfg) is not None or er._is_graded(entry, cfg))
        else:
            wrong = not er._possible(quantity, value * float((cfg["metrics"].get(quantity) or {}).get("scale", 1.0)), cfg)
        if not wrong:
            raise ValueError("a value that it calls impossible")
        found.append(er.impossible_value("measured", quantity, value, unit, cfg, item["name"]["en"], entry if quantity is None else {}))
    return found


# --------------------------------------------------------------------------- thresholds 2026-12-24.1 and 2026-12-25.1

_FLOW = re.compile(r"flow|regurg|antegrad|retrograd", re.IGNORECASE)
_DIRECTION = re.compile(r"regurg|antegrad|retrograd", re.IGNORECASE)
_NOT_METHOD = re.compile(_FLOW.pattern + r"|systol|diastol|doppler|mode|apical|parasternal|view", re.IGNORECASE)
# The rows of that time do not have the code by which echo-sr-measurements finds a measurement. A device can give the
# measurement of a code its own name: (code, unit, how its name reads), for the values that are graded.
_BY_CODE = (
    ("18043-0", "%", r"\bl?v?ef\b|ejection"),
    ("11726-7", "m/s", r"v ?max|max|peak|\bvel"),
    ("20256-4", "mmHg", r"mean|\bmg\b|avg|average"),
    ("20247-3", "mmHg", r"max|peak|\bpg\b"),
    ("G-038E", "cm²", r"\bava\b|area|orifice"),
    ("GEU-106-0032", "", r"\be\b.*\be\b"),
    ("59111-5", "", r"\be\b.*\be\b"),
    ("GEU-106-0030", "cm", r"tapse|annular|excursion"),
)


def _earlier_entry(row: Mapping[str, Any]) -> Dict[str, Any]:
    """The measurement of a row. Its label ends with the method, the flow, the phase, the mode and the view as one text:
    each is recognised by its words, and ``methods`` lists what the method can be. This only serves to make the stored report
    again and compare it. It never says whether a value can be: ``without_impossible`` looks at the row as it is stored."""
    entry = {"site": row["site"], "measurement": row["measurement"], "value": row["value"], "unit": row["unit"]}
    base = er._measurement_label(entry)
    text = row["label"][len(base):]
    if not row["label"].startswith(base) or text and not (text.startswith(" (") and text.endswith(")")):
        raise ValueError("the label of a measured row")
    words = text[2:-1].split(", ") if text else []
    count = next((i for i, word in enumerate(words) if _NOT_METHOD.search(word)), len(words))
    orders = [count, *(i for i in range(len(words) + 1) if i != count)]
    flows = [word for word in words if _FLOW.search(word)]
    return {**entry, "label": row["label"], "methods": [", ".join(words[:i]) or None for i in orders],
            "method": text[2:-1], "mode": text[2:-1],
            "cardiacPhase": next((word for word in words if re.search("systol|diastol", word, re.IGNORECASE)), None),
            # The direction is a short text of its own; the name of a method can speak of the flow too.
            "flowDirection": min(flows, key=lambda word: (not _DIRECTION.search(word), len(word.split()))) if flows else None}


def _named(spec: Mapping[str, Any], entry: Mapping[str, Any], lines: str) -> Optional[Dict[str, Any]]:
    """The entry with its method, when the lines of the report name it. They only choose between rows."""
    value = float(entry["value"]) * float(spec.get("scale", 1.0))
    metric = {"value": abs(value) if spec.get("abs") else value, "unit": spec.get("unit", ""), "label": spec["label"],
              "digits": spec.get("digits", 1)}
    texts = [(er._metric_text({**metric, "method": method}, "en"), method) for method in entry["methods"]]
    found = [pair for pair in texts if pair[0] in lines]
    return {**entry, "method": max(found, key=lambda pair: len(pair[0]))[1]} if found else None


def _computed(rows: List[Mapping[str, Any]], metrics: Mapping[str, Any], cfg: Mapping[str, Any]) -> Dict[str, Dict[str, Any]]:
    """The computed rows, each with the row of its volume. The body surface area is not stored: it is what the two give."""
    computed: Dict[str, Dict[str, Any]] = {}
    areas = []
    for row in rows:
        name = next(name for name in er.COMPUTED if row["label"].startswith(cfg["derivedMetrics"][name]["label"]["en"] + " ("))
        spec, value = cfg["derivedMetrics"][name], er._number(row.get("value"))
        volume = metrics.get(spec["numerator"])
        if name in computed or volume is None or value is None or value <= 0 or not er._possible("bsa", volume["value"] / value, cfg):
            raise ValueError("a computed value")
        areas.append(volume["value"] / value)
        computed[name] = {"value": value, "unit": spec["unit"], "label": spec["label"], "digits": spec["digits"], "method": None, "derived": True}
    if areas and max(areas) - min(areas) > 1e-6:
        raise ValueError("the body surface area of the computed values")
    return computed


def _earlier_measured(report: Mapping[str, Any], sex: Optional[str], cfg: Mapping[str, Any], by_code: Iterable[str],
                      without_row: Iterable[Mapping[str, Any]] = ()) -> Tuple[Dict[str, Any], List[Dict[str, Any]], Dict[str, List[Dict[str, Any]]]]:
    """(measurements, summary and grade; findings; rows). ``by_code``: the codes whose measurements have another name here.
    ``without_row``: the measurements to suppose beside the rows."""
    plain, derived = _sections_rows(report)
    entries = [_earlier_entry(row) for row in plain]
    for entry in entries:
        entry.update({"code": code for code in _possible_codes(entry, cfg) if code in by_code})
    entries += [dict(entry) for entry in without_row]
    impossible: List[Dict[str, Any]] = []
    # A row in a unit that is not known is drawn as it was, and ``rebuilt`` leaves out one that is only shown and cannot be true.
    if er._sort_out(entries, cfg, impossible, [])[1] or any(item["quantity"] for item in impossible):
        raise ValueError("a measured value that cannot be true")
    lines = " ".join([item["text"]["en"] for item in report["conclusion"] if item["source"] == "measured"]
                     + [note["en"] for section in report["sections"] for note in section["notes"]])
    summary: Dict[str, Any] = {}
    specs = {spec["summary"]: spec for spec in cfg["metrics"].values() if isinstance(spec, Mapping) and spec.get("summary")}
    for key, spec in specs.items():
        found, pool = er.summary_candidates(cfg["summarySources"][key], entries)
        if not pool:
            continue
        # The SR of a measurement is not stored: of several, the one that the lines name, else one that is normal.
        named = next(filter(None, (_named(spec, entry, lines) for entry in [*found, *pool])), None)
        summary[key] = named or next((e for e in found if not _abnormal(key, spec, e, sex, cfg)), found[0] if found else pool[0])
    values = {}
    for key in ("avVmax", "avMeanGradient"):
        found, _pool = er.summary_candidates(cfg["summarySources"][key], entries)
        values[key] = found[0]["value"] if found else None
    areas = [e["value"] for e in er.summary_candidates(cfg["summarySources"]["ava"], entries)[0]] or [None]
    grades = [er.grade_stenosis(values["avVmax"], values["avMeanGradient"], area, cfg) for area in areas]
    grade = next((section.get("measuredGrade") for section in report["sections"] if section["id"] == "av"), None)
    same = [i for i, g in enumerate(grades) if g and grade and grade.get("en") == g["label"] and grade.get("avaNote") == g["avaNote"]]
    index = ([i for i in same if areas[i] is not None and f"AVA {areas[i]:.2f} cm²" in lines] or same or [0])[0]
    for key, value in (*values.items(), ("ava", areas[index])):
        if value is not None:
            summary[key] = {"value": value}
    measured = {"measurements": [], "summary": summary, "asGrading": grades[index]}
    for entry in entries:
        named = next(filter(None, (_named(spec, entry, lines) for spec in cfg["metrics"].values()
                                   if isinstance(spec, Mapping) and not spec.get("summary") and er._metric_from_measurements(spec, [entry]))), None)
        measured["measurements"].append(named or entry)
    metrics = er.measured_metrics(measured, cfg)
    metrics.update(_computed(derived, metrics, cfg))
    rows: Dict[str, List[Dict[str, Any]]] = {}
    for entry in entries[:len(plain)]:
        rows.setdefault(er.route_sr_measurement(entry, cfg), []).append({
            **{key: entry[key] for key in ("label", "site", "measurement", "value", "unit")},
            "display": er.format_value(entry["value"], entry["unit"], er._digits_for(entry["unit"]))})
    for name, section in er.COMPUTED.items():
        if (metrics.get(name) or {}).get("derived"):
            rows.setdefault(section, []).append(er.computed_row(metrics[name], None))
    return measured, er.measured_findings(measured, sex, cfg, metrics), rows


def _abnormal(key: str, spec: Mapping[str, Any], entry: Mapping[str, Any], sex: Optional[str], cfg: Mapping[str, Any]) -> bool:
    metric = next(name for name, other in cfg["metrics"].items() if other is spec)
    return any(er.grade_value(rule, float(entry["value"]), sex, spec.get("digits")) for rule in cfg["measuredRules"] if rule["metric"] == metric)


def _possible_codes(row: Mapping[str, Any], cfg: Mapping[str, Any]) -> List[str]:
    """The code by which a row was found, when its name is not the usual one of the measurement at this site."""
    sources = [source for key, spec in cfg["summarySources"].items() if key != "comment" for source in spec["from"]]
    here = [source for source in sources if not source.get("site") or row["site"].casefold() in source["site"]]
    if any(row["measurement"].casefold() in source["measurement"] for source in here):
        return []
    return [code for code, unit, name in _BY_CODE if row["unit"] == unit and any(code in source["codes"] for source in here)
            and re.search(name, row["measurement"], re.IGNORECASE)][:1]


def _codes_with_another_name(report: Mapping[str, Any], cfg: Mapping[str, Any]) -> List[Tuple[str, ...]]:
    """Which codes the rows can have been found by: all that a row can be, none, then each part of them."""
    possible = sorted({code for row in _sections_rows(report)[0] for code in _possible_codes(row, cfg)})
    parts = [part for size in range(1, len(possible)) for part in itertools.combinations(possible, size)]
    return list(dict.fromkeys([tuple(possible), (), *parts]))


# The graded values that the reports of that time had no row for when the SR gave no site: (metric, name, unit, a normal value).
_NO_ROW = (("lvef", "Left Ventricular Ejection Fraction", "%", 60.0), ("laviReported", "Left Atrial End Systolic Volume Index", "mL/m²", 20.0))


# A real report has far fewer; a damaged one must not keep the service busy or fill its memory. Over a limit it is not drawn.
_TRIES = 200
_VALUES = 8  # different numbers that the lines name for one value
_WORK = 25000  # readings of the report times its rows, for each of the two searches of ``rebuilt``
_ROWS, _ROW_TEXT, _LINES_TEXT = 1000, 1000, 50000  # measured rows, characters of one of them, characters of all lines and notes


def _bounded(report: Mapping[str, Any]) -> None:
    rows = _sections_rows(report)[0]
    lines = [text for item in report["conclusion"] for text in item["text"].values()]
    lines += [text for section in report["sections"] for note in section["notes"] for text in note.values()]
    if (len(rows) > _ROWS or any(sum(len(row[key]) for key in ("label", "site", "measurement", "unit")) > _ROW_TEXT for row in rows)
            or len(lines) > _ROWS or sum(map(len, lines)) > _LINES_TEXT):
        raise ValueError("more rows or text than a report has")


def _without_row(report: Mapping[str, Any], sex: Optional[str], cfg: Mapping[str, Any]) -> Iterable[Tuple[List[Dict[str, Any]], List[Dict[str, str]]]]:
    """What the measurements without a row can have been, the fewest first: (them, how the page names them). The numbers are
    those that the lines name, else a normal one, which no line names. They only serve to see whether the rest of the
    report is right: no page shows them."""
    texts = [item["text"]["en"] for item in report["conclusion"] if item["source"] == "measured"]
    texts += [note["en"] for section in report["sections"] for note in section["notes"]]
    options = []
    for name, measurement, unit, normal in _NO_ROW:
        spec = cfg["metrics"][name]
        found = {match.groups() for text in texts for match in re.finditer(
            rf"(?<![\w-]){re.escape(spec['label']['en'])} (\d+(?:\.\d+)?) {re.escape(unit)}(?: \(([^()]*)\))?", text)}
        if len(found) > _VALUES:
            raise ValueError("more values in its lines than a report has")
        each: List[Any] = [None]
        for value, method in [(None, None), *sorted(found, key=str)]:
            number = normal if value is None else float(value)
            entry = {"site": "Unspecified", "measurement": measurement, "value": number, "unit": unit, "label": measurement,
                     "methods": [method, None] if method else [None], "method": method or "", "mode": "", "cardiacPhase": None, "flowDirection": None}
            rule = next(rule for rule in cfg["measuredRules"] if rule["metric"] in (name, "lavi" if name == "laviReported" else name))
            abnormal = er.grade_value(rule, number, sex, spec.get("digits")) > 0
            named = None if value is None else {lang: spec["label"][lang] + (f" ({cfg['strings']['storedAbnormal'][lang]})" if abnormal else "")
                                                for lang in ("en", "fr")}
            each.append((entry, named))
        options.append(each)
    for chosen in sorted(itertools.product(*options), key=lambda pair: sum(part is not None for part in pair)):
        supposed = [part for part in chosen if part is not None]
        if supposed:
            yield [entry for entry, _name in supposed], [name for _entry, name in supposed if name]


def _not_verifiable(names: List[Mapping[str, str]], strings: Mapping[str, Any]) -> Dict[str, str]:
    return {lang: strings["measuredNotVerifiable"][lang] + (strings["valueColon"][lang] + ", ".join(name[lang] for name in names) if names else "")
            for lang in ("en", "fr")}


# ---------------------------------------------------------------------------


def config_of(version: str, cfg: Mapping[str, Any]) -> Mapping[str, Any]:
    """The thresholds file that a report of this version is compared with."""
    if version == BEFORE_NAMES:
        return er.pointer_config(cfg)
    if version == BEFORE_POINTER:
        return er.before_config(cfg)
    if version in EARLIER:
        return er.earlier_config({**cfg, "plausibleRanges": {key: part for key, part in cfg["plausibleRanges"].items() if key != "aiMax"}})
    return cfg


def rebuilt(result: Mapping[str, Any], report: Mapping[str, Any], family: str = er.MODEL_ECHOALIGN) -> Dict[str, Any]:
    """The report of ``result``, or ValueError: equal to the stored one, or for a report up to 0.1.12 that rests on a value
    that had no row, the one without it."""
    cfg = er.load_config()
    version, sex = report.get("thresholdsVersion"), report.get("sex")
    known = (BEFORE_POINTER, BEFORE_NAMES, cfg["version"]) + (EARLIER if family == er.MODEL_ECHOALIGN else ())
    if version not in known or sex not in (None, "male", "female"):
        raise ValueError("its version or the sex is unknown")
    _bounded(report)
    impossible: List[Dict[str, Any]] = []
    outputs = {key: result[key] for key in OUTPUTS[family] if key in result}
    before, today = version not in (BEFORE_NAMES, cfg["version"]), cfg
    if er.foreign_outputs(family, outputs, today):
        raise ValueError("an output that is not of the model")
    cfg = config_of(version, cfg)
    read, skip, ai_unread = er._read_ai(family, outputs, cfg, impossible)
    # What could not be read then is not stored, only that it was so.
    missing = f"{(report.get('incompleteText') or {}).get('en')}"
    lost = [key for key in ("measuredNotRead", "measuredPartlyNotRead") if cfg["strings"][key]["en"] in missing]
    earlier = version in EARLIER
    strings = today["strings"]

    def made(measured, findings, rows, **more) -> Dict[str, Any]:
        again = er.assemble(family, er.Reading(read, measured, skip, ai_unread, lost, impossible), findings, rows, sex, cfg,
                            **{"overruled_is_normal": earlier, "points": not before, **more})
        return {**json.loads(json.dumps(again)), "thresholdsVersion": version}

    more: Dict[str, Any] = {}

    codes: List[Tuple[str, ...]] = []
    if earlier:
        codes = _codes_with_another_name(report, cfg)
        most = _WORK // (len(_sections_rows(report)[0]) + 1)
        found = (_earlier_measured(report, sex, cfg, names) for names in codes[:most])
    else:
        measured, left_out = _measured(report, cfg)
        impossible = [*left_out, *impossible]
        found = iter([(measured, er.measured_findings(measured, sex, cfg), er._measured_rows(measured, cfg))])
    parts: List[str] = []
    for values in found:
        again = made(*values)
        if again == report:
            break
        parts = parts or sorted(key for key in {*again, *report} if again.get(key) != report.get(key))
    else:
        tries = itertools.islice(((names, *more) for names in codes for more in _without_row(report, sex, cfg)), min(_TRIES, most) if earlier else 0)
        names, said = next(((names, said) for names, supposed, said in tries if _is_with(report, made, sex, cfg, names, supposed)), (None, None))
        if names is None:
            raise ValueError(f"{', '.join(parts)} differ from its numbers")
        values, more = _earlier_measured(report, sex, cfg, names), {"not_verifiable": _not_verifiable(said, strings)}
        again = made(*values, **more)
    if not er.assessed(again):  # no release stores such a report: reportNotAssessed takes its place
        raise ValueError("a report of nothing")
    if before:
        beyond: List[Dict[str, Any]] = []
        now = er._read_ai(family, outputs, today, beyond)
        rows, wrong = without_impossible(values[2], today, version)
        if wrong or er.uncertain_values(rows, today) or len(beyond) > sum(item["source"] == "ai" for item in impossible):
            # Right for its time, but it shows a value that no patient can have, or does not say that nothing explains one.
            read, skip, ai_unread = now
            impossible = [item for item in impossible if item["source"] == "measured"] + wrong + beyond
            if wrong and not lost:
                lost = ["measuredPartlyNotRead"]
            cfg, version, earlier = today, today["version"], False
            again = made(*values[:2], rows, points=True, **more)
    problem = er.contradiction(again, cfg, overruled_is_normal=earlier)
    if problem:
        raise ValueError(problem)
    return again


def without_impossible(rows: Mapping[str, List[Dict[str, Any]]], cfg: Mapping[str, Any], version: Any
                       ) -> Tuple[Dict[str, List[Dict[str, Any]]], List[Dict[str, Any]]]:
    """(the measured rows of an earlier report without the values that no patient can have, these values). ``version``:
    the thresholds version of the report; before that of 0.1.13 the rows have no code, flow, method or mode (``sourceNotStored``)."""
    if version not in (BEFORE_POINTER, BEFORE_NAMES, cfg["version"]):
        rows = {section: [{**row, "sourceNotStored": True} for row in some] for section, some in rows.items()}
    wrong = [row for section in rows.values() for row in section if not row.get("derived") and er.shown_impossible(row, cfg)]
    kept = {section: [row for row in some if not any(row is other for other in wrong)] for section, some in rows.items()}
    return ({section: some for section, some in kept.items() if some},
            [er.impossible_value("measured", None, row["value"], row["unit"], cfg, row["measurement"], row) for row in wrong])


def _is_computed(row: Mapping[str, Any], cfg: Mapping[str, Any]) -> bool:
    """Whether a computed row is one that a report has, with a value that a patient can have."""
    spec = next((cfg["derivedMetrics"][name] for name in er.COMPUTED if str(row.get("label")).startswith(cfg["derivedMetrics"][name]["label"]["en"] + " (")), None)
    value = er._number(row.get("value"))
    return spec is not None and value is not None and row.get("unit") == spec["unit"] and er._possible("laviReported", value, cfg)


def shows_unexplained(report: Any, cfg: Mapping[str, Any]) -> bool:
    """Whether the rows of a report up to 0.1.10, whose page does not have them, hold a value that cannot be, that nothing
    explains, or that cannot be read. The version that the report gives and what else a row has are not looked at."""
    try:
        plain, derived = _sections_rows(report) if report else ([], [])
        rows = [{key: row[key] for key in ("site", "measurement", "value", "unit")} for row in plain]
        kept, wrong = without_impossible({cfg["sections"][0]["id"]: rows}, cfg, None)
        if wrong or er.uncertain_values(kept, cfg) or not all(_is_computed(row, cfg) for row in derived):
            return True
        # The graded values, by the name alone and by what the label says too: the label can only add one that is wrong.
        for entries in (rows, [_earlier_entry(row) for row in plain]):
            impossible: List[Dict[str, Any]] = []
            if er._sort_out(entries, cfg, impossible, [])[1] or any(item["quantity"] for item in impossible):
                return True
        return False
    except Exception:  # damaged data can fail anywhere
        return True


def _is_with(report: Mapping[str, Any], made: Any, sex: Optional[str], cfg: Mapping[str, Any], names: Iterable[str],
             supposed: List[Dict[str, Any]]) -> bool:
    """Whether the stored report is right with these measurements beside its rows."""
    try:
        return made(*_earlier_measured(report, sex, cfg, names, supposed)) == report
    except ValueError:
        return False


def rebuilt_not_assessed(result: Mapping[str, Any], failed: Any, family: str = er.MODEL_ECHOALIGN) -> Dict[str, Any]:
    """The same for a report that could not be built: the sentence and what the AI flagged then. 0.1.11 and 0.1.12 did not
    list the values of a regression, a list made without the thresholds file has the names of the model, and one made when
    the numbers could not be written has none. The French texts of that time are those of ``earlier_config``."""
    if not isinstance(failed, Mapping) or failed.get("text") != er.NOT_ASSESSED or not isinstance(failed.get("complete"), bool):
        raise ValueError("its sentence")
    value = {key: result[key] for key in OUTPUTS[family] if key in result}
    er.check_names(family, value, er.load_config())
    echoalign = family == er.MODEL_ECHOALIGN  # PanEcho has no earlier wording, and always listed the values of a regression
    lists = [er.not_assessed(family, value, sex, earlier) for earlier in ((False, True) if echoalign else (False,)) for sex in (None, "male", "female")]
    if failed["complete"] and not lists[0]["complete"]:
        raise ValueError("it says that all AI results were read")
    options = [found["aiFlagged"] for found in lists]
    if echoalign:
        options.append([item for item in options[0] if " ± " not in item["en"]])
    if not failed["complete"]:
        options.append(er._flagged_without_thresholds(family, value))
        options.extend(er._flagged_by_ai(family, value, sex, names_only=True)[0] for sex in (None, "male", "female"))
    if failed.get("aiFlagged") not in options:
        raise ValueError("what it lists differs from the AI results")
    return {"text": dict(er.NOT_ASSESSED), "aiFlagged": failed["aiFlagged"], "complete": failed["complete"]}
