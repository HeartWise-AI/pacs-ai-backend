"""Count how stored PanEcho and EchoAlign results open with the code of this tree. Prints counts only.

Standard input: one JSON object per line, {"model": "PanEcho"|"EchoAlign", "version": "...", "result": {...}}, where
``result`` is the data object of a JSON-mode prediction as it is stored.

Two paths:
  stored page   EchoAlign: what POST /inference/render-report does (main._render_stored_result). PanEcho has no such
                endpoint: its stored report drawn by the shared HTML code, with its last check.
  rebuilt       the report made again from the stored result with the rules of today (echo_report.build_report), as a reader
                that calculates it does. The SR is not in the result: the measured values are those of the stored rows.

Privacy: nothing of the input is printed. Every printed word is written in this file, a class name of an exception, or a
version of the form 0.1.12. What the libraries print goes to /dev/null. No file is written, no network is used.

PYTHONPATH has the folders of the two models, EchoAlign first. EchoAlign's main.py is imported (the model is not loaded), so
this runs in the EchoAlign image:

  docker run --rm -i --name echocount --network none --read-only --tmpfs /tmp --cpus 4 -v "$REPO":/repo:ro \\
    -w /repo/inference-models/EchoAlign -e PYTHONDONTWRITEBYTECODE=1 \\
    -e PYTHONPATH=/repo/inference-models/EchoAlign:/repo/inference-models/PanEcho \\
    --entrypoint python "$ECHOALIGN_IMAGE" /repo/scripts/count_stored_echo.py < results.jsonl
"""

import collections
import copy
import html
import json
import os
import re
import sys

MODELS = ("PanEcho", "EchoAlign")
FIELDS = ("aiSkipped", "conclusion", "conclusionSources", "hasMeasured", "impossibleValues", "incompleteText", "model", "noAbnormality",
          "noAbnormalityText", "schema", "sections", "sex", "sexUnknown", "thresholdsVersion")
# (words of the error, the reason that is printed); the first that fits.
REASONS = (
    ("differ from its numbers", "fields differ from its numbers"), ("its version or the sex is unknown", "unknown thresholds version or sex"),
    ("its measured rows", "a measured row cannot be read"), ("a measured row", "a measured row is malformed"),
    ("the label of a measured row", "a measured row is malformed"), ("a measured value that cannot be true", "an impossible measured value"),
    ("a value that it calls impossible", "an impossible value that is possible"), ("two rows for one value", "two rows for one value"),
    ("the body surface area", "body surface area of a computed value"), ("a computed value", "a computed value without its volume"),
    ("there is a reportNotAssessed too", "a report and a reportNotAssessed"), ("result.structuredReport is damaged", "damaged structuredReport"),
    ("result.reportNotAssessed is damaged", "damaged reportNotAssessed"), ("with summary and keyHeads is required", "no summary or keyHeads"),
    ("no abnormality", "the page contradicts its report"), ("noAbnormality disagree", "the page contradicts its report"),
    ("words of a normal exam", "the page contradicts its report"))


def reason(error):
    text = str(error)
    if "differ from its numbers" in text:  # which fields: names of this file only
        named = [field for field in FIELDS if re.search(rf"\b{field}\b", text.replace("result.structuredReport", ""))]
        return "fields differ from its numbers: " + (", ".join(named) or "other")
    return next((said for words, said in REASONS if words in text), "other")


def page_lines(page):
    """The texts of the conclusion of a page."""
    part = page[page.index('id="conclusion"'):]
    return [html.unescape(text) for text in re.findall(r"<li>(.*?)</li>", part, re.DOTALL)], html.unescape(part)


def stored_lines(report):
    items = report.get("conclusion") or []
    texts = [item["line"] for item in items] or [report["noAbnormalityText"]]
    return [text["en"] for text in texts] + [text["fr"] for text in texts]


def places(report):
    return collections.Counter((item.get("structure"), item.get("concept")) for item in report.get("conclusion") or [])


def causes(report, cfg, more):
    """Why this report does not call the exam normal, by the rules of today."""
    marks = cfg["aiHighlights"]
    flagged = {row["key"] for section in report["sections"] for row in section["ai"] if row["flagged"]}
    said = json.dumps(report.get("incompleteText") or report.get("noAbnormalityText") or {}, ensure_ascii=False)
    strings, found = cfg["strings"], []
    if flagged & set(marks["rvPressureBand"]["outputs"].get(report["model"], [])):
        found.append("rvPressureBand")
    if report["model"] == "PanEcho" and flagged & set(marks["doubtfulNormal"]["outputs"]):
        found.append("doubtfulNormal")
    if report.get("impossibleValues"):
        found.append("impossible value")
    if strings["aiNotRead"]["en"] in said:
        found.append("contradiction or missing AI result")
    if any(strings[key]["en"] in said for key in ("measuredNotVerifiable", "measuredNotRead", "measuredPartlyNotRead")):
        found.append("measured not verifiable")
    if any(section["notes"] for section in report["sections"]):
        found.append("AI result overruled by a measured value")
    if any((section.get("asScreening") or {}).get("flagged") for section in report["sections"]):
        found.append("stenosis grade without a call")
    if more:
        found.append("a finding line that the stored conclusion does not have")
    elif report.get("aiSkipped") and not found:
        found.append("model not run and no graded measured value")
    return " + ".join(found) or "other"


def compared(stored, drawn, report, cfg, er):
    """The category of a page whose conclusion is ``drawn``. ``report``: what it was made of, when that is known."""
    before = stored_lines(stored)
    if drawn == before and not (report and report.get("incompleteText") and not stored.get("incompleteText")):
        return "same conclusion"
    normal = er.reassures(before) > 0
    if normal and er.reassures(drawn) > 0:
        return "other wording, still no abnormality"
    old, new = places(stored), places(report or {})
    why = causes(report, cfg, new - old) if report else "not known"
    if normal:
        return f"lost 'no abnormality': {why}"
    if er.reassures(drawn) > 0:
        return "NEW 'no abnormality'"
    if report and (report.get("incompleteText") and not stored.get("incompleteText")):
        return f"now incomplete: {why}" + (", a stored finding line is gone" if old - new else "")
    if report:
        if old == new:
            return "same findings, other wording"
        return "findings: " + " and ".join(name for name, some in (("fewer", old - new), ("more", new - old)) if some)
    return "different conclusion"


class Reader:
    def __init__(self):
        import main  # EchoAlign's
        from utils import echo_report, html_parser, stored_report
        self.main, self.er, self.html, self.stored = main, echo_report, html_parser, stored_report
        self.cfg = echo_report.load_config()

    def echoalign_page(self, result):
        made = {}
        real = self.er.checked_page

        def checked(page, report=None):
            made["report"] = report
            return real(page, report)

        self.er.checked_page = checked
        try:
            page = self.main._render_stored_result({"result": copy.deepcopy(result)})
        finally:
            self.er.checked_page = real
        return page, made.get("report")

    def panecho_page(self, result):
        report = result["structuredReport"]
        return self.html.render_report(report, model_label="PanEcho"), report

    def measured_of(self, stored, sex):
        """(measurements, findings, rows) of the stored rows; None without measured values; MEASURED_NOT_READ when the stored
        report rests on more than its rows."""
        if not isinstance(stored, dict) or not stored.get("hasMeasured"):
            return None
        er, helper = self.er, self.stored
        if stored.get("thresholdsVersion") == self.cfg["version"]:
            measured = helper._measured(stored, self.cfg)[0]
            return measured, er.measured_findings(measured, sex, self.cfg), er._measured_rows(measured, self.cfg)
        cfg = er.earlier_config(self.cfg)
        lines = [str(item["text"]["en"]) for item in stored["conclusion"] if item["source"] == "measured"]
        for names in helper._codes_with_another_name(stored, cfg):
            measured, findings, rows = helper._earlier_measured(stored, sex, cfg, names)
            values = {finding["values"]["en"] for finding in findings if finding["positive"]}
            values_said = [text for section in stored["sections"] for note in section["notes"]
                           for text in re.findall(r"measured values are normal \((.*)\): discordant", str(note["en"]))]
            known = {finding["values"]["en"] for finding in findings}
            if not all(any(value in text for value in known) for text in values_said):
                continue
            graded = findings or not (stored.get("conclusionSources") or {}).get("measured")
            if graded and all(any(value in line for value in values) for line in lines):
                return measured, findings, rows
        return er.MEASURED_NOT_READ

    def rebuilt(self, model, result):
        """The report with the rules of today, from the outputs of the model and the measured rows."""
        er, stored, impossible = self.er, result.get("structuredReport"), []
        sex = stored.get("sex") if isinstance(stored, dict) else None
        try:
            measured = self.measured_of(stored, sex)
        except (ValueError, KeyError, TypeError, AttributeError, StopIteration):
            measured = er.MEASURED_NOT_READ
        if not isinstance(measured, tuple):
            return er.build_report(model, result, measured, sex)
        read, skip, unread = er._read_ai(model, result, self.cfg, impossible)
        report = er.assemble(model, er.Reading(read, measured[0], skip, unread, [], impossible), *measured[1:], sex, self.cfg)
        problem = er.contradiction(report, self.cfg)
        if problem:
            raise ValueError(problem)
        return report

    def categories(self, model, result):
        """(path, category) of one result."""
        stored = result.get("structuredReport") if isinstance(result, dict) else None
        draw = self.echoalign_page if model == "EchoAlign" else self.panecho_page
        has_report = isinstance(stored, dict)
        if model == "PanEcho" and not has_report:
            yield "stored page", "no stored report"
        else:
            yield "stored page", self.guarded(lambda: self.page_category(draw, result, stored if has_report else None))
        yield "rebuilt", self.guarded(lambda: self.rebuilt_category(model, result, stored if has_report else None))

    def page_category(self, draw, result, stored):
        page, report = draw(result)
        lines, part = page_lines(page)
        if report is None:
            return "opens: page that says 'not assessed'"
        if stored is None:
            return "opens: no stored report to compare with"
        return "opens: " + compared(stored, lines, report, self.cfg, self.er)

    def rebuilt_category(self, model, result, stored):
        report = self.rebuilt(model, result)
        if not self.er.assessed(report):
            return "nothing could be read"
        if stored is None:
            return "no stored report to compare with"
        return compared(stored, stored_lines(report), report, self.cfg, self.er)

    def guarded(self, category):
        try:
            return category()
        except self.main.ResultError as error:
            return f"refused (422): {reason(error)}"
        except ValueError as error:
            said = reason(error)
            return f"refused: {said}" if said != "other" else f"exception: {type(error).__name__}"
        except Exception as error:
            return f"exception: {type(error).__name__}"


def main():
    out = os.fdopen(os.dup(1), "w", encoding="utf-8")
    quiet = os.open(os.devnull, os.O_WRONLY)
    os.dup2(quiet, 1)
    os.dup2(quiet, 2)
    sys.dont_write_bytecode = True
    counts, totals, unread = collections.Counter(), collections.Counter(), 0
    try:
        reader = Reader()
    except Exception as error:
        out.write(f"the code of the models cannot be imported: {type(error).__name__}\n")
        out.flush()
        return 2
    for line in sys.stdin.buffer:
        if not line.strip():
            continue
        try:
            item = json.loads(line)
            model, version, result = item["model"], str(item.get("version")), item["result"]
        except (ValueError, KeyError, TypeError, AttributeError, RecursionError):
            unread += 1
            continue
        if model not in MODELS:
            unread += 1
            continue
        version = version if re.fullmatch(r"[0-9]\.[0-9]{1,2}\.[0-9]{1,2}", version, re.ASCII) else "other version"
        totals[model, version] += 1
        try:
            for path, category in reader.categories(model, result):
                counts[model, version, path, category] += 1
        except Exception as error:
            counts[model, version, "script", f"exception: {type(error).__name__}"] += 1
    for (model, version), total in sorted(totals.items()):
        out.write(f"{model} {version}: total {total}\n")
        for path in ("stored page", "rebuilt", "script"):
            for (_m, _v, _p, category), count in sorted(counts.items(), key=lambda pair: (-pair[1], pair[0])):
                if (_m, _v, _p) == (model, version, path):
                    out.write(f"  {path:12} {count:7}  {category}\n")
    out.write(f"lines that are not such an object: {unread}\n")
    out.flush()
    return 0


if __name__ == "__main__":
    sys.exit(main())
