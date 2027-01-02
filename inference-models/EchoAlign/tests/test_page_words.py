"""The HTML page says the grade of an AI output in words, in English and in French, as the viewer does, and the note that a highlighted
row has no line is not drawn as a finding. Only the page: the report keeps the grade of the model. Invented values only, no patient data."""

import html
import re

import pytest

from invented_heads import CALLS, CFG, GRADES, UNITS, classification, every_head, ordinal, predictions_of
from logic import CustomPredictionService
from page_words import decimal_points, french_texts
from report_mutations import ABNORMAL, measured_values
from utils import echo_report as er

NOTE = CFG["strings"]["abnormalNotRetained"]
STENOSIS = "aortic_stenosis_grade"
LABELS = {spec["key"]: spec for spec in CFG["aiDisplay"]["EchoAlign"]}


def drawn(**changed):
    predictions = predictions_of(every_head(True, **changed))
    return CustomPredictionService.structured_report(predictions, None), CustomPredictionService.render_html(predictions)


def texts(cell):
    english, _, french = cell.partition('<span lang="fr">')
    return html.unescape(re.sub(r"<br>$| · $", "", english)), html.unescape(french.replace("</span>", ""))


def rows(page):
    """{English label: (French label, English value, French value, highlighted)} of every AI table."""
    found = {}
    for table in re.findall(r'<div class="block ai">.*?<table>(.*?)</table>', page, re.DOTALL):
        for flag, label, value in re.findall(r'<tr( class="flag")?><td>(.*?)</td><td class="num(?: wrap)?">(.*?)</td></tr>', table, re.DOTALL):
            (en, fr), shown = texts(label), texts(value)
            found[en] = (fr or en, *shown, bool(flag))
    return found


@pytest.mark.parametrize("key,index", [(key, i) for key, grades in GRADES.items() for i in range(len(grades))])
def test_every_grade_is_said_in_words_and_in_both_languages(key, index):
    report, page = drawn(**{key: ordinal(key, index)})
    shown = rows(page)
    for row in (row for section in report["sections"] for row in section["ai"]):
        french_label, en, fr, flagged = shown[row["label"]["en"]]
        assert french_label == row["label"]["fr"] and flagged == bool(row["flagged"])
        if row["key"] in UNITS:
            assert en.startswith(row["display"]) and fr.startswith(row["display"].replace(".", ",")), (en, fr)
        elif row["key"] in GRADES:
            for text in (en, fr):
                assert re.match(r"[A-ZÉ]", text) and "_" not in text and not text.lower().startswith(("mac", "no mitral")), (row["key"], en, fr)
            assert en != fr and "trace" not in fr.lower() and "mild" not in fr.lower(), (en, fr)
        else:
            assert re.fullmatch(r"(Not f|F)lagged \(P .+, threshold .+\)", en) and re.fullmatch(r"(Non s|S)ignalé \(P .+, seuil .+\)", fr), (en, fr)
    grade = "AS grade (released grade cuts)" if key == STENOSIS else LABELS[key]["en"]
    assert shown[grade][1][0].isupper() and shown[grade][2][0].isupper()


@pytest.mark.parametrize("key,index,en,fr", [
    ("lv_enlargement_grade", 2, "Moderate enlargement", "Dilatation modérée"), ("lv_diastolic_dysfunction_grade", 1, "Grade I", "Dysfonction de grade I"),
    ("la_enlargement_grade", 0, "Normal", "Normale"), ("la_enlargement_grade", 1, "Mild enlargement", "Dilatation légère"),
    ("la_enlargement_grade", 2, "Moderate enlargement", "Dilatation modérée"), ("la_enlargement_grade", 3, "Severe enlargement", "Dilatation sévère"), ("mitral_regurgitation_grade", 0, "None", "Aucune"), ("lvh_grade", 1, "Borderline", "Limite"),
    ("mitral_calcification_grade", 0, "None", "Aucune"), ("mitral_calcification_grade", 1, "Mild", "Légère"),
])
def test_the_words_are_those_of_the_viewer(key, index, en, fr):
    assert rows(drawn(**{key: ordinal(key, index)})[1])[LABELS[key]["en"]][1:3] == (en, fr)


AS_GRADE, AS_CLASSIFIER = "AS grade (released grade cuts)", "P(moderate or severe AS), released classifier"


@pytest.mark.parametrize("index,en,fr,flagged", [(0, "None", "Aucune", False), (1, "Mild", "Légère", False), (2, "Moderate", "Modérée", True), (3, "Severe", "Sévère", True)])
def test_the_grade_of_the_stenosis_screening(index, en, fr, flagged):
    """Without a stenosis: the words of the other findings, not a "normal stenosis"."""
    shown = rows(drawn(**{STENOSIS: ordinal(STENOSIS, index)})[1])
    assert shown[AS_GRADE] == ("Grade de sténose aortique (seuils publiés)", en, fr, flagged)
    assert not any(flag for label, (_, _en, _fr, flag) in shown.items() if label != AS_GRADE)


@pytest.mark.parametrize("called,en,fr", [(False, "Not flagged", "Non signalé"), (True, "Flagged", "Signalé")])
def test_the_released_classifier_of_the_stenosis_screening(called, en, fr):
    label, shown_en, shown_fr, _ = rows(drawn(aortic_stenosis_classification=classification("aortic_stenosis_classification", called))[1])[AS_CLASSIFIER]
    assert label == "P(SA modérée ou sévère), classificateur publié"
    assert re.fullmatch(rf"<?\d+ % \({en}, threshold 2 %\)", shown_en) and re.fullmatch(rf"<?\d+ % \({fr}, seuil 2 %\)", shown_fr), (shown_en, shown_fr)


@pytest.mark.parametrize("called", [False, True])
@pytest.mark.parametrize("key", [key for key in CALLS if key in LABELS])
def test_a_yes_or_no_output_is_flagged_or_not_and_only_its_row_is_highlighted(key, called):
    """An output without a rule (a pacemaker, a valve prosthesis) is only shown: called, its row is not highlighted."""
    marked = called and key in {rule["key"] for rule in CFG["aiRules"]["EchoAlign"]}
    head = classification(key, called)
    label, en, fr, flagged = (shown := rows(drawn(**{key: head})[1]))[LABELS[key]["en"]]
    p, threshold = er.format_percent(head["probability"]), er.format_percent(head["threshold"])
    assert label == LABELS[key]["fr"] and flagged is marked
    assert en == f"{'Flagged' if called else 'Not flagged'} (P {p}, threshold {threshold})"
    assert fr == f"{'Signalé' if called else 'Non signalé'} (P {p}, seuil {threshold})"
    assert [name for name, row in shown.items() if row[3]] == ([LABELS[key]["en"]] if marked else [])


@pytest.mark.parametrize("normal", [True, False])
@pytest.mark.parametrize("measured", [None, measured_values(), measured_values(**ABNORMAL)], ids=["no SR", "normal SR", "abnormal SR"])
def test_no_french_text_has_a_decimal_point_and_no_row_says_called(normal, measured):
    predictions = predictions_of(every_head(normal))
    report = CustomPredictionService.structured_report(predictions, measured)
    page = CustomPredictionService.render_html(predictions, measured)
    assert len(french_texts(page)) > 40 and decimal_points(page) == []
    assert not any(re.search(r"\bcalled\b", en) for _, en, _fr, _flag in rows(page).values())
    for row in (row for section in report["sections"] for row in section["ai"] if row.get("value") is not None):
        assert html.escape(row["display"].replace(".", ",")) in page


def test_the_note_is_under_the_list_in_each_language_and_is_no_finding():
    grade = {STENOSIS: ordinal(STENOSIS, 3)}
    report, page = drawn(mitral_stenosis=classification("mitral_stenosis", True), **grade)
    assert [item["concept"] for item in report["conclusion"]] == ["ms", er.NOT_LISTED]
    part = page[page.index('id="conclusion"'):]
    expected = [f"<ul{lang}><li>{html.escape(report['conclusion'][0]['line'][key])}</li></ul><p{lang}><em>{html.escape(report['conclusion'][-1]['detail'][key])}</em></p>"
                for key, lang in (("en", ""), ("fr", ' lang="fr"'))]
    assert "\n".join(expected) in part and part.count("<li>") == 2
    alone, page = drawn(**grade)
    assert alone["conclusion"] == [] and "<li>" not in page[page.index('id="conclusion"'):]
    assert all(f"<em>{html.escape(text)}</em>" in page for text in NOTE.values())
