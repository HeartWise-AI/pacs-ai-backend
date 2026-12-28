"""DeepCoro_CLIP generic 1.2.4 (words only, final reading rules fr9, those of DeepCORO-JEPA 2.2.14): the word follows the shown %, a
segment the model flags but shows below 70% reads like any other (owner's decision, 2026-12-28), and never "possible significant
lesion" (2026-12-24). A flagged segment without a % has no word of its own and still reads "flagged by the model, to verify". Results stored
by 1.2.1 or earlier are drawn as they were. See also test_no_flag_words.py. Invented values."""
from __future__ import annotations

import copy
import json
import re
from html import unescape
from pathlib import Path

import pytest

import coronary_report
import report_html
from logic import CustomPredictionService
from report_input import NO_VIDEO_RESULT, UNREAD_RESULT
from test_render_report import CLASS_MAPPING, DISEASED, client, html_of, post, raw_outputs, reading, stored, table_row  # noqa: F401

FIXTURES = Path(__file__).parent / "fixtures"
OLD = re.compile(r"possible significant|significative possible|possible lesion|lésion possible|moderate to severe|modérée à sévère|"
                 r"\bintermediate\b|intermédiaire", re.I)


def page(result: dict, lang: str | None) -> str:
    """The page without its style sheet, one space between words."""
    return " ".join(unescape(CustomPredictionService.report_html(result, lang).split("</style>")[1]).replace("\u00a0", " ").split())


# estimate, probability as a multiple of the threshold, words in English and in French
SCALE = [
    (5.0, 2.0, "mild ~10%", "légère ~10 %"),
    (29.9, 2.0, "mild ~25%", "légère ~25 %"),
    (30.0, 2.0, "mild to moderate ~30%", "légère à modérée ~30 %"),
    (49.9, 2.0, "mild to moderate ~45%", "légère à modérée ~45 %"),
    (50.0, 2.0, "moderate ~50%", "modérée ~50 %"),
    (69.9, 2.0, "moderate ~65%", "modérée ~65 %"),
    (70.0, 2.0, "severe ~70%", "sévère ~70 %"), (89.9, 2.0, "severe ~85%", "sévère ~85 %"),
    (90.0, 2.0, "critical ~90%", "critique ~90 %"), (99.9, 2.0, "critical ~95%", "critique ~95 %"),
    (100.0, 2.0, "occluded", "occluse"),
    # the word follows the estimate as the page prints it, with one decimal: 69.96 is printed 70.0% (1.2.3)
    (4.95, 2.0, "mild ~10%", "légère ~10 %"), (4.9999, 2.0, "mild ~10%", "légère ~10 %"),
    (29.96, 2.0, "mild to moderate ~30%", "légère à modérée ~30 %"),
    (49.96, 2.0, "moderate ~50%", "modérée ~50 %"),
    (69.94, 2.0, "moderate ~65%", "modérée ~65 %"), (69.96, 2.0, "severe ~70%", "sévère ~70 %"),
    (69.9999, 2.0, "severe ~70%", "sévère ~70 %"), (89.96, 2.0, "critical ~90%", "critique ~90 %"),
    (99.94, 2.0, "critical ~95%", "critique ~95 %"), (99.96, 2.0, "occluded", "occluse"), (99.9999, 2.0, "occluded", "occluse"),
    (49.96, 0.4, "moderate ~50%", "modérée ~50 %"), (69.96, 0.4, "moderate ~65%", "modérée ~65 %"),
    (99.96, 0.4, "moderate ~65%", "modérée ~65 %"),
    (30.0, 0.4, "mild to moderate ~30%", "légère à modérée ~30 %"), (50.0, 0.4, "moderate ~50%", "modérée ~50 %"),
    (88.0, 0.4, "moderate ~65%", "modérée ~65 %"), (100.0, 0.4, "moderate ~65%", "modérée ~65 %"),
]


@pytest.mark.parametrize("estimate, factor, words, french", SCALE)
def test_the_word_follows_the_shown_percentage(estimate, factor, words, french):
    result = stored(mid_lad_stenosis=estimate, mid_lad_stenosis_binary=factor)
    assert reading(CustomPredictionService.report_html(result, "en"))[1] == f"mid LAD {words}."
    assert reading(CustomPredictionService.report_html(result, "fr"))[1] == f"IVA moyenne {french}."
    word = words.split(" ~")[0]
    assert f">{word[0].upper()}{word[1:]}</span></td>" in table_row(CustomPredictionService.report_html(result, "en"), "Mid LAD")


@pytest.mark.parametrize("factor", [0.4, 2.0])
@pytest.mark.parametrize("lang", ["en", "fr"])
def test_every_printed_estimate_agrees_with_what_is_shown(factor, lang):
    """At the last hundredths of every percent: the shown %, the state and the occlusion are those of the estimate the hover
    text and the stored diagnosis print."""
    for whole in range(0, 100):
        for part in (0.0, 0.04, 0.5, 0.94, 0.9499, 0.9501, 0.96, 0.9999):
            estimate = whole + part
            result = stored(mid_lad_stenosis=estimate, mid_lad_stenosis_binary=factor)
            printed = float(f"{estimate:.1f}")
            if factor > 1:
                assert f"Mid LAD - stenosis: blocked ({printed:.1f}%)" in result["diagnosis"]
            v = report_html.segments_of(result["predictions"], CLASS_MAPPING)["mid_lad"]
            shown = None if printed < 5 else min(int(printed), 100 if factor > 1 else 69)
            assert v["display_pct"] == shown, estimate
            assert v["display_state"] == ("not_flagged" if factor < 1 else "severe" if printed >= 70 else "possible"), estimate
            if part in (0.9499, 0.96):
                html = page(result, lang)
                number = f"{printed:.1f}%" if lang == "en" else f"{printed:.1f} %".replace(".", ",")
                assert ("model estimate " if lang == "en" else "estimation du modèle ") + number in html, estimate
                assert ("band-red\"><title>" in html) == (factor > 1 and printed >= 70), estimate
                assert ("cto-mark\" x1=\"8" in html) == (factor > 1 and printed == 100), estimate


NUMBER = r"(\d+(?:[.,]\d+)?)\s?%"


def printed_estimates(result: dict, lang: str) -> dict:
    """{segment name of the diagnosis: every estimate printed for it, as text}: the stored diagnosis, the hover texts of the schema and of the
    table, the segment detail with its hover text, and the line of the posterior LV branch."""
    html, found = page(result, lang), {}
    names = report_html.segment_names(CLASS_MAPPING)
    for g, name in names.items():
        shown_as = {**(coronary_report.SEGMENT_NAMES_FR if lang == "fr" else coronary_report.SEGMENT_NAMES)}[g]
        texts = re.findall(rf"{re.escape(name)} - stenosis: blocked \({NUMBER}\)", result["diagnosis"])
        if g == "lvp":
            line = re.search(r"(?:Posterior LV branch, not shown|Branche ventriculaire gauche postérieure, absente)[^<]*", html).group(0)
            texts += re.findall(rf"est\. {NUMBER}", line)
        else:
            estimate = "estimation du modèle" if lang == "fr" else "model estimate"
            tip = re.search(rf"<title>{re.escape(shown_as)} ?: [^<]*</title>", html).group(0)
            row = re.search(rf'<tr title="([^"]*)"><td>{re.escape(shown_as)}<', html).group(1)
            detail = re.search(rf'<li class="seg[^"]*"><span class="sname">{re.escape(shown_as)}<.*?</li>', html).group(0)
            for text in (tip, row, detail):
                hit = re.findall(rf"{estimate} {NUMBER}", text, re.I)
                assert hit, (g, text)
                texts += hit
            texts += re.findall(rf"est\. {NUMBER}", detail)
        found[g] = [t.replace(",", ".") for t in texts]
    return found


@pytest.mark.parametrize("factor, lang", [(2.0, "en"), (0.4, "fr")])
def test_every_text_of_a_segment_prints_the_same_estimate(factor, lang):
    """0 to 100 by 0.01, on each of the 18 segments (each page has another estimate per segment). 1.2.3 before its review printed the
    posterior LV branch without a decimal: "est. 5%" next to "blocked (4.7%)"."""
    names = report_html.segment_names(CLASS_MAPPING)
    keys, count = list(names), 10001
    for start in range(0, count, len(keys)):
        for turn in range(len(keys)):
            estimates = {g: min(start + (i + turn) % len(keys), count - 1) / 100 for i, g in enumerate(keys)}
            if turn and start % (len(keys) * 9):
                break  # every estimate on some segment; every ninth block on every segment
            result = stored(**{f"{g}_stenosis": x for g, x in estimates.items()}, **{f"{g}_stenosis_binary": factor for g in keys})
            for g, texts in printed_estimates(result, lang).items():
                assert set(texts) == {f"{estimates[g]:.1f}"}, (g, estimates[g], texts)


def test_the_shown_percentage_of_a_result_of_1_2_1_or_earlier_is_the_one_it_had():
    for estimate, shown, line in ((4.96, None, "mid LAD possible significant lesion."), (69.96, 69, "mid LAD moderate to severe ~65%."),
                                  (99.96, 99, "mid LAD critical ~90%.")):
        result = stored(mid_lad_stenosis=estimate, mid_lad_stenosis_binary=2.0)
        assert report_html.segments_of(result["predictions"], CLASS_MAPPING, "fr3")["mid_lad"]["display_pct"] == shown
        result.pop("final_reading")
        assert reading(CustomPredictionService.report_html(result, "en"))[1] == line


@pytest.mark.parametrize("lang", [None, "en", "fr"])
@pytest.mark.parametrize("outputs", [
    DISEASED, {}, dict(mid_lad_stenosis=66.0, mid_lad_stenosis_binary=2.0), dict(D1_stenosis=85.0, D1_stenosis_binary=2.0),
    dict(left_main_stenosis=47.0, left_main_stenosis_binary=2.0), dict(prox_rca_stenosis=38.0)])
def test_the_old_words_are_nowhere(outputs, lang):
    assert OLD.findall(page(stored(**outputs), lang)) == []


@pytest.mark.parametrize("lang, legend", [
    ("en", "Dashed outline: stenosis shown below 70%, or without a %, with P(significant) above its threshold"),
    ("fr", "Contour en tirets : sténose affichée sous 70 %, ou sans %, avec P(significative) au-dessus de son seuil"),
    (None, "Dashed outline: stenosis shown below 70%, or without a %, with P(significant) above its threshold · "
           "Contour en tirets : sténose affichée sous 70 %, ou sans %, avec P(significative) au-dessus de son seuil")])
def test_the_legend(lang, legend):
    assert f'<i class="sw band-possible"></i>{legend}</span>' in page(stored(), lang)


@pytest.mark.parametrize("lang", [None, "en", "fr"])
def test_the_hover_texts_and_the_detail_row(lang):
    html = page(stored(mid_lad_stenosis=48.3, mid_lad_stenosis_binary=2.0), lang)
    if lang == "fr":
        words, name, value = "légère à modérée", "IVA moyenne", "sténose affichée 48 % (Légère à modérée)"
        below = "(sténose affichée sous 70 %)"
    else:
        words, name, value = "mild to moderate", "Mid LAD", "shown 48% (Mild to moderate)"
        below = "(stenosis shown below 70%)"
    upper = words[0].upper() + words[1:]
    label = next(t for t in re.findall(r"<title>(.*?)</title>", html) if t.startswith(name) and "%" in t)
    assert value in label and below in label
    row = re.search(rf'<tr title="([^"]*)"><td>{name}(.*?)</tr>', html)
    assert row.group(1).startswith(("Model estimate", "Estimation du modèle")) and "chip warn" not in row.group(2)
    assert 'cat-chip yellow possible"' in row.group(2)
    note = re.search(r'<span class="possible-note">(.*?)</span>', html).group(1)
    cell = re.search(rf'<span class="sname">{name}.*?</span><span class="pct [^"]*" title="([^"]*)"', html).group(1)
    assert cell.startswith(upper)
    assert note == ("Mild to moderate · Légère à modérée" if lang is None else upper)


@pytest.mark.parametrize("segment, name, en, french", [
    ("left_main", "Left main", "left main flagged by the model, to verify.", "tronc commun signalé par le modèle, à vérifier."),
    ("bx", "Ramus (bisector)", "ramus flagged by the model, to verify.", "ramus signalé par le modèle, à vérifier."),
    ("om1", "First obtuse marginal", "OM1 flagged by the model, to verify.", "OM1 signalée par le modèle, à vérifier.")])
@pytest.mark.parametrize("estimate", [0.4, 47.0, 85.0, 100.0])
def test_a_flagged_segment_without_a_percentage_reads_the_flag_alone(segment, name, en, french, estimate):
    """The model gives no usable % there, so there is no word for the stenosis, whatever the estimate."""
    result = stored(**{f"{segment}_stenosis": estimate, f"{segment}_stenosis_binary": 2.0})
    html, page_fr = (CustomPredictionService.report_html(result, lang) for lang in ("en", "fr"))
    assert en in reading(html) and french in reading(page_fr)
    row = table_row(html, name)
    assert '<td class="num">–</td>' in row and '<span class="cat-chip yellow possible">Flagged</span>' in row
    assert 'title="Flagged by the model, to verify; no % shown' in row
    assert '<span class="possible-note">Flagged by the model, to verify</span>' in html
    assert '<span class="possible-note">Signalée par le modèle, à vérifier</span>' in page_fr
    assert "None" not in page(result, None)
    printed = f"{estimate:.1f}"
    for text, cell in ((html, f'title="Flagged by the model, to verify; no % shown (model estimate {printed}%)">–'),
                       (page_fr, f'title="Signalée par le modèle, à vérifier ; aucun % affiché (estimation du modèle {printed.replace(".", ",")} %)">–')):
        assert cell in unescape(text).replace("\u00a0", " ")
    # never red, severe or occluded, whatever the estimate, and the page does not say otherwise
    assert "band-red\"><title>" not in html and 'cat-chip red' not in html and 'chip occ' not in html


def test_french_agrees_with_the_segment_in_the_reading_and_with_the_stenosis_elsewhere():
    html = page(stored(**DISEASED), "fr")
    rest = html.split('id="final-reading"')[1].split("</section>", 1)[1]
    assert "tronc commun signalé par le modèle" in html and "IVA moyenne légère à modérée ~45 % ;" in html and "signalé par le modèle" not in rest
    assert "Sévère : signalée et affichée ≥70 % ; critique ≥90 %" in rest
    rest = " ".join(re.sub(r"<[^>]*>", " ", page(stored(**DISEASED, mid_rca_stenosis=100.0, mid_rca_stenosis_binary=2.0), "fr")
                           .split('id="final-reading"')[1].split("</section>", 1)[1].replace('title="', ">").replace('"', "<")).split())
    for masculine in ("% affiché", "% n'est affiché", "% n'est donc affiché", "aucun % affiché", "quand le segment est signalé", "thrombus signalé",
                      "Thrombus signalé"):  # le %, le segment, le thrombus
        rest = rest.replace(masculine, "")
    assert re.findall(r".{30}\b(?:léger|modéré|signalé|affiché|occlus)\b.{20}", rest, re.I) == []


def test_the_method_gives_the_rules_and_the_scale():
    html = page(stored(), "en")
    assert "Severe (red): flagged and shown at 70% or more." in html and "estimated at 70%" not in html
    assert "flagged and shown below 70%, or flagged without a shown %, whatever the estimate." in html
    assert "Final reading (fr9)" in html and "30–49% mild to moderate" in html and "90–99% critical" in html
    assert "not flagged is never shown above 69%" in html and "100% occluded" in html
    assert "P(significant), the probability of a reported stenosis of 70% or more (left main 50%)," in html
    french = page(stored(), "fr")
    assert "Sévère (rouge) : sténose signalée et affichée à 70 % ou plus." in french and "estimée à 70 %" not in french
    assert "sténose signalée et affichée sous 70 %, ou signalée sans % affiché, quelle que soit l'estimation." in french
    assert "Lecture finale (fr9)" in french and "30–49 % légère à modérée" in french and "100 % occluse" in french
    assert "non signalée n'est jamais affichée au-dessus de 69 %" in french
    assert "P(significative), la probabilité d'une sténose rapportée de 70 % ou plus (tronc commun 50 %)," in french


@pytest.mark.parametrize("lang, severe", [
    ("en", "Severe: flagged and shown ≥70%; critical ≥90%; occluded 100%"),
    ("fr", "Sévère : signalée et affichée ≥70 % ; critique ≥90 % ; occluse 100 %"),
    (None, "Severe: flagged and shown ≥70%; critical ≥90%; occluded 100% · Sévère, critique ou occluse")])
def test_the_legend_of_red(lang, severe):
    assert f'<i class="sw band-red"></i>{severe}</span>' in page(stored(), lang)


NOTE = {"en": "The % of this model is its raw output: it is not calibrated and tends to be too low, so a lesion flagged by the model can be "
              "more severe than the word of its % says.",
        "fr": "Le % de ce modèle est sa sortie brute : il n'est pas calibré et tend à être trop bas ; une lésion signalée par le modèle "
              "peut donc être plus sévère que ne le dit le mot de son %."}


@pytest.mark.parametrize("lang", [None, "en", "fr"])
def test_a_visible_note_says_that_the_percentage_is_raw(lang):
    visible = page(stored(), lang).split('id="method"')[0]
    assert f'<p class="note-line">{NOTE[lang or "en"]}</p>' in visible
    assert NOTE[lang or "en"] not in page(OLD_RESULT, lang)


@pytest.mark.parametrize("estimate", [100.0, 99.96])
@pytest.mark.parametrize("cto", [0.4, 3.0])
@pytest.mark.parametrize("lang", ["en", "fr"])
def test_a_flagged_estimate_of_100_is_occluded_everywhere(lang, cto, estimate):
    """The owner's rule and the wording of cardio-agent (coronary._occluded_at_100). The model has no occlusion output, so the page
    gives the estimate as the reason, not a probability of occlusion or a CTO flag."""
    result = stored(mid_lad_stenosis=estimate, mid_lad_stenosis_binary=2.0, mid_lad_cto=cto)
    html = page(result, lang)
    line = reading(CustomPredictionService.report_html(result, lang))[1]
    cto_text = {"en": "; CTO flag: mid LAD", "fr": " ; CTO signalée : IVA moyenne"}[lang] if cto > 1 else ""
    assert line == {"en": "mid LAD occluded", "fr": "IVA moyenne occluse"}[lang] + cto_text + "."
    assert {"en": "shown 100% (Occluded); occluded (model estimate of 100%), ",
            "fr": "sténose affichée 100 % (Occluse) ; occluse (estimation du modèle de 100 %), "}[lang] in html
    row = re.search(rf"<td>{ {'en': 'Mid LAD', 'fr': 'IVA moyenne'}[lang]}(?:<|</td>).*?</tr>", html).group()
    assert re.search(r'<td class="num">100 ?%</td>', row) and f'cat-chip red">{ {"en": "Occluded", "fr": "Occluse"}[lang]}<' in row
    label = {"en": "Mid LAD 100% (occluded)", "fr": "IVA moy 100 % (occluse)"}[lang]
    assert f'class="t1">{label}</text>' in html
    detail = re.search(rf'<span class="sname">{ {"en": "Mid LAD", "fr": "IVA moyenne"}[lang]}(.*?)<span class="pcol">', html).group(1)
    assert f'<span class="chip occ">{ {"en": "Occluded", "fr": "Occluse"}[lang]}</span>' in detail and "est." not in detail
    assert ({"en": "CTO flag", "fr": "CTO signalée"}[lang] in row) == (cto > 1)
    assert {"en": "distal to the occlusion of Mid LAD", "fr": "en aval de l'occlusion (IVA moyenne)"}[lang] in html
    assert "occluded (CTO flag)" not in html and "occlus (CTO signalée)" not in html and "critical ~95%" not in html
    assert {"en": "coronary dominance, a separate occlusion output (a flagged stenosis shown at 100% reads occluded), LAD",
            "fr": "dominance coronaire, sortie propre à l'occlusion (une sténose signalée affichée à 100 % se lit occluse), FFR"}[lang] in html


@pytest.mark.parametrize("percent", [86.0, 100.0])
@pytest.mark.parametrize("lang", [None, "en", "fr"])
def test_no_label_touches_the_next_one(lang, percent):
    svg = CustomPredictionService.report_html(stored(left_main_stenosis_binary=2.0, prox_lad_stenosis=percent, prox_lad_stenosis_binary=4.0,
                                                     **{f"{g}_stenosis{x}": y for g in ("prox_rca", "mid_rca", "mid_lad", "prox_lcx")
                                                        for x, y in (("", percent), ("_binary", 4.0))}), lang)
    boxes = [[float(x) for x in m] for m in re.findall(r'</title><rect x="([\d.-]+)" y="([\d.-]+)" width="(\d+)" height="(\d+)"', svg)]
    overlap = [(a, b) for i, a in enumerate(boxes) for b in boxes[i + 1:]
               if a[0] < b[0] + b[2] + 4 and b[0] < a[0] + a[2] + 4 and a[1] < b[1] + b[3] and b[1] < a[1] + a[3]]
    assert len(boxes) == 17 and overlap == []


def test_the_stored_state_is_unchanged():
    v = report_html.segments_of(stored(**DISEASED)["predictions"], CLASS_MAPPING)
    assert [v[g]["display_state"] for g in ("prox_lad", "mid_lad", "left_main", "mid_rca")] == ["severe", "possible", "possible", "not_flagged"]


# -- results stored by earlier versions ---------------------------------------------------------------------------

OLD_RESULT = json.loads((FIXTURES / "stored_1.2.1_response.json").read_text(encoding="utf-8"))


@pytest.mark.parametrize("version", ["1.2.0", "1.2.1"])
@pytest.mark.parametrize("lang", [None, "en", "fr"])
def test_a_result_stored_by_an_earlier_version_is_drawn_byte_for_byte(client, lang, version):  # noqa: F811
    """Result and pages written by the code of that version. One thing moved in 1.2.3, on the French page: the label "Tronc commun ·
    possible" covered the start of the label of the proximal LAD."""
    old_result = json.loads((FIXTURES / f"stored_{version}_response.json").read_text(encoding="utf-8"))
    expected = (FIXTURES / f"stored_{version}_report{'_' + lang if lang else ''}.html").read_text(encoding="utf-8")
    assert "ossible significant lesion" in expected or "ésion significative possible" in expected
    if lang == "fr":
        old, new = ('<rect x="{}" y="30" width="201" height="29" rx="3"/><text x="{}" y="51" class="t1">Tronc commun · possible</text>'.format(*x)
                    for x in ((360, 369), (351.2, 360.2)))
        assert expected.count(old) == 1
        expected = expected.replace(old, new)
    assert html_of(post(client, old_result, f"?language={lang}" if lang else "")) + "\n" == expected


@pytest.mark.parametrize("rules", ["fr8", "fr9"])
def test_the_same_numbers_from_this_version_have_the_new_words(rules):
    html = page({**OLD_RESULT, "final_reading": {"rules": rules}}, "en")
    assert OLD.findall(html) == [] and "mid LAD mild to moderate ~45%; D1 flagged by the model, to verify" in html


def test_predict_names_the_rules_and_changes_nothing_else(client, monkeypatch):  # noqa: F811
    monkeypatch.setattr(CustomPredictionService, "is_initialized", True)
    monkeypatch.setattr(CustomPredictionService, "load_model", lambda self, config: None)
    monkeypatch.setattr(CustomPredictionService, "_select_diagnostic_runs", lambda self, dicoms: ["run"])
    monkeypatch.setattr(CustomPredictionService, "_run_inference", lambda self, dicoms: raw_outputs(**DISEASED))
    body = {"seriesInstanceImages": {}, "seriesInstanceMetadata": {}, "outputMode": "JSON"}
    answer = client.post("/inference/predict", json=body).json()["data"]
    assert answer == stored(**DISEASED) and answer["final_reading"] == {"rules": "fr9"}
    assert set(answer) == {"diagnosis", "predictions", "modelRecommendations", "final_reading"}
    monkeypatch.setattr(CustomPredictionService, "_run_inference", lambda self, dicoms: {})
    assert client.post("/inference/predict", json=body).json()["data"] == NO_VIDEO_RESULT  # no reading, no rules


@pytest.mark.parametrize("value", [None, {}, "fr8", {"rules": "fr3"}, {"rules": "fr7"}, {"rules": "fr10"}, {"rules": "fr9", "en": "<script>"}])
def test_rules_this_model_did_not_write_are_refused(client, value):  # noqa: F811
    response = post(client, {**copy.deepcopy(OLD_RESULT), "final_reading": value})
    assert response.status_code == 422 and "final_reading: " in response.json()["message"]


@pytest.mark.parametrize("answer", [NO_VIDEO_RESULT, UNREAD_RESULT])
def test_an_answer_without_a_reading_names_no_rules(client, answer):  # noqa: F811
    assert post(client, answer).status_code == 200
    assert post(client, {**answer, "final_reading": {"rules": "fr8"}}).status_code == 422
