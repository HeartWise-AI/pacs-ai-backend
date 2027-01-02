"""The HTML page says the class of an AI output in words, in English and in French, as the viewer does, and the note that a highlighted
row has no line is not drawn as a finding. Only the page: the report keeps the class of the model. Invented values only, no patient data."""

import html
import re
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path[:0] = [str(ROOT), str(ROOT / "tests")]

from invented_result import CFG, CLASSES, STENOSIS, numbers_of, stored_result  # noqa: E402
from page_words import decimal_points, french_texts  # noqa: E402
from report_mutations import ABNORMAL, measured_values  # noqa: E402
from utils import echo_report as er  # noqa: E402
from utils.html_parser import HTMLParser  # noqa: E402

NOTE = CFG["strings"]["abnormalNotRetained"]
NUMBERS = {spec["key"] for spec in CFG["aiDisplay"]["PanEcho"] if spec.get("unit") is not None}
LABELS = {spec["key"]: spec for spec in CFG["aiDisplay"]["PanEcho"]}
RVSP = "Right ventricular (RV) systolic pressure"


def drawn(result):
    report = er.build_report("PanEcho", result, None, None)
    return report, HTMLParser.generate_detection_results({"report": report})


def texts(cell):
    """The English and the French text of a cell."""
    english, _, french = cell.partition('<span lang="fr">')
    return html.unescape(re.sub(r"<br>$| · $", "", english)), html.unescape(french.replace("</span>", ""))


def rows(page):
    """{English label: (French label, English value, French value, highlighted)} of the AI tables, without the stenosis screening."""
    found = {}
    for table in re.findall(r"Estimation IA</span></div><table>(.*?)</table>", page, re.DOTALL):
        for flag, label, value in re.findall(r'<tr( class="flag")?><td>(.*?)</td><td class="num(?: wrap)?">(.*?)</td></tr>', table, re.DOTALL):
            (en, fr), (value_en, value_fr) = texts(label), texts(value)
            found[en] = (fr or en, value_en, value_fr, bool(flag))
    return found


def value_of(page, key):
    return rows(page)[LABELS[key]["en"]][1:3]


@pytest.mark.parametrize("key,label", [(key, label) for key, labels in CLASSES.items() if key != STENOSIS for label in labels.values()])
def test_every_class_is_said_in_words_and_in_both_languages(key, label):
    report, page = drawn(stored_result(**numbers_of(**{key: label})))
    shown = rows(page)
    stored = [row for section in report["sections"] for row in section["ai"]]
    assert len(shown) == len(stored) == len(LABELS) and key in {row["key"] for row in stored}
    for row in stored:
        french_label, en, fr, flagged = shown[row["label"]["en"]]
        assert french_label == row["label"]["fr"] and flagged == bool(row["flagged"])
        if row["key"] in NUMBERS:
            assert en.startswith(row["display"]) and fr == en.replace(".", ",").replace("; ", " ; ") or row.get("detail"), (en, fr)
            continue
        for text in (en, fr):
            assert re.match(r"[A-ZÉ]", text) and not re.search(r"[|_]|\d\.\d", text.split(";")[0]), (row["key"], en, fr)
        assert en != fr and not re.search(r"\b(None|Mild|Mildly|Moderate|Moderately|Decreased|Increased|Dilated|Trace|Present|Severe|Flagged)\b", fr), (en, fr)
    assert next(row for row in stored if row["key"] == key)["display"] == label.replace("|", " / ").replace("_", " ")


@pytest.mark.parametrize("key,label,en,fr", [
    ("Elevated RA pressure", "1.0", "Flagged", "Signalé"), ("Elevated RA pressure", "0.0", "Not flagged", "Non signalé"),
    ("Elevated LV outflow tract pressure", "0.0", "Not flagged", "Non signalé"),
    ("Pericardial effusion", "none_trace", "None / trace", "Aucun / minime"),
    ("Pericardial effusion", "mild_mod_severe", "Mild / moderate / severe", "Léger / modéré / sévère"),
    ("Bicuspid aortic valve", "Normal", "Not detected", "Non détectée"),
    ("Aortic valve regurgitation", "None|Trace", "None / Trace", "Aucune / minime"),
    ("Left atrial (LA) size", "Mildly Dilated", "Mildly Dilated", "Légèrement dilatée"),
])
def test_the_words_are_those_of_the_viewer(key, label, en, fr):
    assert value_of(drawn(stored_result(**numbers_of(**{key: label})))[1], key) == (en, fr)


def test_the_margin_of_error_is_rounded_as_in_the_viewer():
    shown = rows(drawn(stored_result())[1])
    cells = {spec["key"]: shown[spec["en"]][1:3] for spec in LABELS.values()}
    assert cells["LV stroke volume"][0].endswith(" ± 11.7 mL") and cells["LV stroke volume"][1].endswith(" ± 11,7 mL")
    assert cells["LA volume"][0].endswith(" ± 16.7 mL") and cells["LA internal diameter at systole"][1].endswith(" ± 0,4 cm")
    assert cells["Left ventricular (LV) ejection fraction"] == ("61.0 % ± 9.7 %", "61,0 % ± 9,7 %")
    for spec in LABELS.values():
        if spec.get("band") is not None:
            assert float(cells[spec["key"]][0].split(" ± ")[1].split()[0]) == spec["band"]


@pytest.mark.parametrize("normal", [True, False])
@pytest.mark.parametrize("measured", [None, measured_values(), measured_values(**ABNORMAL)], ids=["no SR", "normal SR", "abnormal SR"])
def test_no_french_text_has_a_decimal_point(normal, measured):
    for changed in ({}, {RVSP: 55.6, "RV size": [0.306, 0.223, 0.471]}, {"LV stroke volume": 1.0}):
        report = er.build_report("PanEcho", stored_result(normal, **changed), measured, None)
        page = HTMLParser.generate_detection_results({"report": report})
        assert len(french_texts(page)) > 40 and decimal_points(page) == []
        for row in (row for section in report["sections"] for row in section["ai"] if row.get("value") is not None):
            assert html.escape(row["display"].replace(".", ",")) in page


def test_a_bicuspid_valve_above_the_cut_off_that_the_model_names_normal_is_flagged():
    report, page = drawn(stored_result(**{"Bicuspid aortic valve": 0.93}))
    row = next(row for section in report["sections"] for row in section["ai"] if row["key"] == "Bicuspid aortic valve")
    assert row["flagged"] and row["display"] == "Normal"
    assert value_of(page, row["key"]) == ("Flagged", "Signalé")


@pytest.mark.parametrize("key,probabilities,en,fr", [
    ("LV systolic function", [0.306, 0.223, 0.471], "Normal / Hyperdynamic", "Normale / hyperdynamique"), ("LV size", [0.306, 0.223, 0.471], "Normal", "Normale"),
    ("RV size", [0.306, 0.223, 0.471], "Normal", "Normale"), ("Left atrial (LA) size", [0.306, 0.223, 0.471], "Normal", "Normale"),
])
def test_a_doubtful_normal_class_has_the_same_french_words_as_any_other(key, probabilities, en, fr):
    assert {spec for spec in CFG["aiHighlights"]["doubtfulNormal"]["outputs"]} == {"LV systolic function", "LV size", "RV size", "Left atrial (LA) size"}
    report, page = drawn(stored_result(**{key: probabilities}))
    row = next(row for section in report["sections"] for row in section["ai"] if row["key"] == key)
    assert row["flagged"] and row["detail"] and row["display"] == en
    shown = value_of(page, key)
    assert (shown[0].split("; ")[0], shown[1].split(" ; ")[0]) == (en, fr)
    assert rows(page)[LABELS[key]["en"]][3] is True


def test_a_class_that_the_page_does_not_know_is_shown_as_it_is():
    report, _ = drawn(stored_result())
    row = next(row for section in report["sections"] for row in section["ai"] if row["key"] == "RV size")
    row["display"] = "New <class>"
    page = HTMLParser.generate_detection_results({"report": report})
    assert "New &lt;class&gt;" in page and "New <class>" not in page
    row["displayFr"] = "Nouvelle"  # the report's own French words, when the page has none
    assert value_of(HTMLParser.generate_detection_results({"report": report}), "RV size") == ("New <class>", "Nouvelle")


def conclusion(page):
    return page[page.index('id="conclusion"'):]


def test_the_note_is_under_the_list_in_each_language_and_is_no_finding():
    report, page = drawn(stored_result(**{RVSP: 55.6, "Mitral valve regurgitation": [0.05, 0.05, 0.9], "Elevated RA pressure": 0.99}))
    assert report["conclusion"][-1]["concept"] == er.NOT_LISTED and len(report["conclusion"]) > 1
    part = conclusion(page)
    lists = [(f"<ul{lang}>" + "".join(f"<li>{html.escape(item['line'][key])}</li>" for item in report["conclusion"][:-1]) + "</ul>"
              f"<p{lang}><em>{html.escape(report['conclusion'][-1]['detail'][key])}</em></p>") for key, lang in (("en", ""), ("fr", ' lang="fr"'))]
    assert "\n".join(lists) in part
    assert all(part.count(html.escape(text)) == 1 for text in report["conclusion"][-1]["detail"].values())


def test_the_note_alone_is_no_list_item_either():
    report, page = drawn(stored_result(**{RVSP: 55.6}))
    assert report["conclusion"] == [] and report["noAbnormalityText"] == NOTE
    part = conclusion(page)
    assert "<li>" not in part and "<ul" not in part
    assert f"<p><em>{html.escape(NOTE['en'])}</em></p>\n<p lang=\"fr\"><em>{html.escape(NOTE['fr'])}</em></p>" in part


def test_the_calibrated_label_of_the_screening_is_in_both_languages():
    page = drawn(stored_result(**{STENOSIS: [0.2, 0.05, 0.75]}))[1]
    assert 'Significant AS likely · <span lang="fr">SA significative probable</span>' in page
