"""Echocardiographic HTML report: a complete structured echo report.

Sections in standard echo order (left ventricle, right ventricle, atria, valves: aortic, mitral,
tricuspid, pulmonic; aorta; pericardium and other). In each section the values measured by the
sonographer (DICOM SR) come first, then the AI estimates with their error bands. The aortic valve is
one subsection: the measured AS grade is its first line, then the AI screening scores. The report
ends with the conclusion: positive, actionable findings only, grouped by structure.

The content comes from ``utils.echo_report.build_report`` (shared with EchoAlign, the viewer and
CardioAgent); this module only renders it. Section titles and the conclusion are given in English
and French.
"""
import html as _html
from typing import Any, Dict, List, Mapping, Optional

try:  # package import inside the model container (utils/), plain import in tests
    from utils import echo_report
except ImportError:  # pragma: no cover
    import echo_report  # type: ignore


def _e(value: Any) -> str:
    return _html.escape("" if value is None else str(value))


def _pct(p: Optional[float]) -> str:
    return echo_report.format_percent(p) or "—"


def _band(row: Mapping[str, Any]) -> str:
    band = row.get("band")
    if band is None:
        return ""
    unit = row.get("unit") or ""
    digits = 2 if band < 1 else 1 if band < 10 else 0
    return f" ± {band:.{digits}f}{(' ' + unit) if unit else ''}"


def _measured_table(rows: List[Mapping[str, Any]]) -> str:
    if not rows:
        return ""
    body = "".join(
        f"<tr><td>{_e(row['label'])}</td><td class=\"num\">{_e(row['display'])}</td></tr>" for row in rows
    )
    return (
        '<div class="block measured"><div class="block-title">Measured (SR) · <span lang="fr">Mesuré (SR)</span></div>'
        f'<table>{body}</table></div>'
    )


def _ai_table(rows: List[Mapping[str, Any]]) -> str:
    if not rows:
        return ""
    out = []
    for row in rows:
        detail = row["display"]
        if row.get("value") is not None:
            detail += _band(row)
        if row.get("probability") is not None:
            detail += f" (P {_pct(row['probability'])}"
            if row.get("threshold") is not None:
                detail += f", threshold {_pct(row['threshold'])}"
            detail += ")"
        text = _e(detail)
        if row.get("detail"):
            french = detail.replace(".", ",") if row.get("value") is not None else row.get("displayFr") or detail
            text = f'{_e(detail + "; " + row["detail"]["en"])}<br><span lang="fr">{_e(french + " ; " + row["detail"]["fr"])}</span>'
        flag = ' class="flag"' if row.get("flagged") else ""
        cell = "num wrap" if row.get("detail") else "num"
        out.append(f"<tr{flag}><td>{_e(row['label']['en'])}</td><td class=\"{cell}\">{text}</td></tr>")
    return (
        '<div class="block ai"><div class="block-title">AI estimate · <span lang="fr">Estimation IA</span></div>'
        f'<table>{"".join(out)}</table></div>'
    )


def _as_block(section: Mapping[str, Any]) -> str:
    parts = []
    grade = section.get("measuredGrade")
    if grade:
        cls = "grade severe" if grade.get("grade") == "severe" else "grade"
        basis = " · ".join(grade.get("basis") or [])
        parts.append(
            f'<div class="{cls}"><strong>{_e(grade["en"])}</strong> · <span lang="fr">{_e(grade["fr"])}</span>'
            f'<div class="small">Measured, guideline thresholds (ASE/EACVI 2017, ACC/AHA 2020){": " + _e(basis) if basis else ""}'
            f'{"<br>" + _e(grade["avaNote"]) if grade.get("avaNote") else ""}</div></div>'
        )
    screening = section.get("asScreening")
    if screening:
        rows, detail = [], None
        if screening.get("calibratedLabel"):
            rows.append(("Aortic stenosis, MHI-calibrated screening label", screening["calibratedLabel"]))
        if screening.get("grade"):
            rows.append(("AS grade (released grade cuts)", str(screening["grade"]).replace("_", " ")))
        rows.append(("P(severe AS)", _pct(screening.get("pSevere"))))
        rows.append(("P(any AS)", _pct(screening.get("pAny"))))
        if screening.get("pModerateOrSevere") is not None:
            called = "called" if screening.get("moderateOrSevereCalled") else "not called"
            rows.append(("P(moderate or severe AS), released classifier",
                         f"{_pct(screening['pModerateOrSevere'])} ({called}, threshold {_pct(screening.get('threshold'))})"))
        if screening.get("vmax") is not None:
            band = screening.get("vmaxBand")
            text = f"{screening['vmax']:.1f} m/s" + (f" ± {band:.2f}" if band is not None else "")
            rows.append(("AV peak velocity (AI estimate)", text))
            detail = screening.get("vmaxDetail")
        if screening.get("vmaxUncorrected") is not None:
            rows.append(("AV peak velocity (uncorrected model output)", f"{screening['vmaxUncorrected']:.1f} m/s"))
        # The line that the conclusion points to when it has no line of its own for the screening.
        marked = "AS grade (released grade cuts)" if screening.get("grade") else "P(any AS)"
        flags = [' class="flag"' if screening.get("flagged") and k == marked else "" for k, _v in rows]
        cells = [("num", _e(v)) for _k, v in rows]
        if detail:
            place = [k for k, _v in rows].index("AV peak velocity (AI estimate)")
            text = rows[place][1]
            cells[place] = ("num wrap", f'{_e(text + "; " + detail["en"])}<br><span lang="fr">'
                                        f'{_e(text.replace(".", ",") + " ; " + detail["fr"])}</span>')
        body = "".join(f"<tr{flag}><td>{_e(k)}</td><td class=\"{cell}\">{text}</td></tr>" for flag, (k, _v), (cell, text) in zip(flags, rows, cells))
        note = screening.get("note") or {}
        note_html = ""
        if note.get("en"):
            note_html = f'<div class="note">{_e(note["en"])}<br><span lang="fr">{_e(note.get("fr", ""))}</span></div>'
        parts.append(
            '<div class="block ai"><div class="block-title">AI aortic stenosis screening (not a diagnosis) · '
            '<span lang="fr">Dépistage IA de la sténose aortique (pas un diagnostic)</span></div>'
            f'<table>{body}</table>{note_html}</div>'
        )
    return "".join(parts)


def render_report(report: Mapping[str, Any], banner: Optional[str] = None, model_label: str = "",
                  extra_note: Optional[str] = None) -> str:
    sections_html = []
    current_group = None
    for section in report.get("sections", []):
        group = section.get("group")
        if group == "valves" and current_group != "valves":
            sections_html.append('<h2 class="group">Valves · <span lang="fr">Valves</span></h2>')
        current_group = group
        level = "h3" if group == "valves" else "h2"
        inner = ""
        if section["id"] == "av":
            grade_block = _as_block({"measuredGrade": section.get("measuredGrade")})
            inner += grade_block + _measured_table(section.get("measured", []))
            inner += _as_block({"asScreening": section.get("asScreening")})
        else:
            inner += _measured_table(section.get("measured", []))
        inner += _ai_table(section.get("ai", []))
        for note in section.get("notes", []):
            inner += f'<div class="note discordant">{_e(note["en"])}<br><span lang="fr">{_e(note["fr"])}</span></div>'
        sections_html.append(
            f'<section class="section" id="section-{_e(section["id"])}"><{level}>{_e(section["title"]["en"])} · '
            f'<span lang="fr">{_e(section["title"]["fr"])}</span></{level}>{inner}</section>'
        )
    if report.get("conclusion"):
        en = "".join(f"<li>{_e(item['line']['en'])}</li>" for item in report["conclusion"])
        fr = "".join(f"<li>{_e(item['line']['fr'])}</li>" for item in report["conclusion"])
    else:
        en = f"<li>{_e(report['noAbnormalityText']['en'])}</li>"
        fr = f"<li>{_e(report['noAbnormalityText']['fr'])}</li>"
    incomplete_html = ""
    if report.get("conclusion") and report.get("incompleteText"):  # without a finding the sentence says it
        incomplete_html = (f'<p class="note"><strong>{_e(report["incompleteText"]["en"])}</strong><br>'
                           f'<strong lang="fr">{_e(report["incompleteText"]["fr"])}</strong></p>\n')
    sex_note = ""
    if report.get("sexUnknown"):
        sex_note = '<p class="small">Patient sex unknown: male cut-offs used for sex-specific thresholds.</p>'
    measured_note = (
        "Measured values come from the sonographer's DICOM SR, graded by guideline cut-offs (not a physician "
        "interpretation). AI estimates come from the 2D clips; ± is the mean absolute error against measured values at MHI."
        if report.get("hasMeasured") else
        "No echo SR measurements were available to this report: AI estimates only (± is the mean absolute error against "
        "measured values at MHI). The viewer and CardioAgent show the measured SR values next to these estimates."
    )
    banner_html = f'<div class="research-banner" role="note">{_e(banner)}</div>' if banner else ""
    extra = f'<p class="small">{_e(extra_note)}</p>' if extra_note else ""
    # Only on a page that has such a row: the other pages stay as they were.
    wrap = "  td.wrap { white-space: normal; }\n" if 'class="num wrap"' in "".join(sections_html) else ""
    page = f"""<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>Echocardiography report</title>
<style>
  body {{ font-family: 'Segoe UI', Tahoma, Geneva, Verdana, sans-serif; margin: 0; padding: 16px; background: #f8f9fa; color: #2c3e50; line-height: 1.5; }}
  .report {{ max-width: 1000px; margin: 0 auto; background: #fff; border: 1px solid #e9ecef; border-radius: 10px; padding: 24px; }}
  .research-banner {{ background: #b00020; color: #fff; font-weight: 700; padding: 10px 14px; border-radius: 6px; margin-bottom: 16px; }}
  h1 {{ color: #2c6fbb; margin: 0 0 4px 0; font-size: 26px; }}
  h2 {{ color: #2c6fbb; font-size: 20px; margin: 0 0 10px 0; }}
  h2.group {{ margin: 22px 0 0 0; }}
  h3 {{ color: #2c6fbb; font-size: 17px; margin: 0 0 8px 0; }}
  .section {{ border: 1px solid #e9ecef; border-radius: 8px; padding: 14px 16px; margin: 14px 0; }}
  .block {{ margin: 8px 0; }}
  .block-title {{ font-size: 12px; font-weight: 700; text-transform: uppercase; letter-spacing: .04em; color: #5a6b7b; margin-bottom: 4px; }}
  .block.measured .block-title {{ color: #1f7a4d; }}
  table {{ width: 100%; border-collapse: collapse; font-size: 14px; }}
  td {{ padding: 4px 6px; border-bottom: 1px solid #f0f2f4; vertical-align: top; }}
  td.num {{ text-align: right; white-space: nowrap; font-variant-numeric: tabular-nums; }}
{wrap}  tr.flag td {{ background: #fff4e5; font-weight: 600; }}
  .grade {{ background: #eef6ff; border-left: 4px solid #2c6fbb; padding: 8px 10px; border-radius: 4px; margin: 6px 0; }}
  .grade.severe {{ background: #fdecea; border-left-color: #c0392b; }}
  .note {{ font-size: 13px; background: #fff8e1; border-left: 4px solid #f0b429; padding: 6px 10px; margin: 6px 0; border-radius: 4px; }}
  .note.discordant {{ background: #f3e8ff; border-left-color: #7e57c2; }}
  .small {{ font-size: 12px; color: #5a6b7b; }}
  .conclusion {{ border: 2px solid #2c6fbb; border-radius: 8px; padding: 14px 16px; margin-top: 20px; }}
  .conclusion ul {{ margin: 6px 0 12px 18px; padding: 0; }}
</style>
</head>
<body>
<div class="report">
{banner_html}
<h1>Echocardiography report{(' — ' + _e(model_label)) if model_label else ''}</h1>
<p class="small">{_e(measured_note)}</p>{sex_note}{extra}
{''.join(sections_html)}
<section class="conclusion" id="conclusion">
<h2>Conclusion / Relevant findings · <span lang="fr">Conclusion / Résultats pertinents</span></h2>
<ul>{en}</ul>
<ul lang="fr">{fr}</ul>
{incomplete_html}<p class="small">Thresholds {_e(report.get('thresholdsVersion'))}: ASE/EACVI chamber quantification 2015, ASE/EACVI valve guidelines (see the model README).</p>
</section>
</div>
</body>
</html>
"""
    return echo_report.checked_page(page, report)


def render_not_assessed(failed: Mapping[str, Any], model_label: str = "", extra_note: Optional[str] = None) -> str:
    """The page of ``echo_report.not_assessed``: the sentence, then what the AI flagged."""
    lists = ""
    if failed["aiFlagged"]:
        for lang, title in (("en", "Flagged by the AI, not interpreted by this report"),
                            ("fr", "Signalé par l'IA, non interprété par ce rapport")):
            items = "".join(f"<li>{_e(item[lang])}</li>" for item in failed["aiFlagged"])
            lists += f'<h3 lang="{lang}">{_e(title)}</h3><ul lang="{lang}">{items}</ul>'
    if not failed["complete"]:
        lists += ('<p>Some AI results could not be read: what the AI flagged may be incomplete here.<br><span lang="fr">'
                  "Des résultats de l&#x27;IA n&#x27;ont pas pu être lus : la liste de ce que l&#x27;IA a signalé peut être "
                  "incomplète.</span></p>")
    extra = f'<p class="small">{_e(extra_note)}</p>' if extra_note else ""
    page = f"""<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="UTF-8">
<meta name="viewport" content="width=device-width, initial-scale=1.0">
<title>Echocardiography report</title>
<style>
  body {{ font-family: 'Segoe UI', Tahoma, Geneva, Verdana, sans-serif; margin: 0; padding: 16px; background: #f8f9fa; color: #2c3e50; line-height: 1.5; }}
  .report {{ max-width: 1000px; margin: 0 auto; background: #fff; border: 1px solid #e9ecef; border-radius: 10px; padding: 24px; }}
  h1 {{ color: #2c6fbb; margin: 0 0 4px 0; font-size: 26px; }}
  h3 {{ font-size: 17px; margin: 14px 0 6px 0; }}
  .small {{ font-size: 12px; color: #5a6b7b; }}
  .conclusion {{ background: #fff8e1; border: 2px solid #f0b429; border-radius: 8px; padding: 14px 16px; margin-top: 20px; }}
</style>
</head>
<body>
<div class="report">
<h1>Echocardiography report{(' — ' + _e(model_label)) if model_label else ''}</h1>{extra}
<section class="conclusion" id="conclusion">
<p><strong>{_e(failed['text']['en'])}</strong><br><strong lang="fr">{_e(failed['text']['fr'])}</strong></p>
{lists}
</section>
</div>
</body>
</html>
"""
    return echo_report.checked_page(page)


class HTMLParser:
    @staticmethod
    def generate_detection_results(results: Dict[str, Any]) -> str:
        """HTML of a structured report. ``results['report']`` is an ``echo_report.build_report`` dict;
        without it the report is built from a PanEcho-shaped result (diagnosis/probability/asScreening)."""
        if results.get("notAssessed") is not None:
            return render_not_assessed(results["notAssessed"], results.get("modelLabel", ""), results.get("extraNote"))
        report = results.get("report")
        if report is None:
            report = echo_report.build_report(
                results.get("model") or echo_report.MODEL_PANECHO,
                {
                    "diagnosis": results.get("diagnosis"),
                    "predictions": results.get("probability") or {},
                    "asScreening": results.get("asScreening"),
                    "binaryProbabilities": results.get("binaryProbabilities"),
                },
                results.get("measured"),
                results.get("sex"),
            )
        return render_report(report, banner=results.get("banner"), model_label=results.get("modelLabel", ""),
                             extra_note=results.get("extraNote"))

    @staticmethod
    def page_or_not_assessed(results: Dict[str, Any]) -> str:
        """The page of a prediction. When it cannot be drawn, or the last check refuses it: the page that says "not
        assessed", never an error in place of a page."""
        try:
            return HTMLParser.generate_detection_results(results)
        except Exception as e:
            print(f"HTML report failed: {type(e).__name__}: {e}")
            return not_assessed_page(results.get("modelLabel", ""), results.get("extraNote"))


def not_assessed_page(model_label: str = "", extra_note: Optional[str] = None) -> str:
    """The page that says only that nothing was assessed."""
    extra = None if echo_report.reassures(extra_note) else extra_note
    return render_not_assessed({"text": echo_report.NOT_ASSESSED, "aiFlagged": [], "complete": False}, model_label, extra)
