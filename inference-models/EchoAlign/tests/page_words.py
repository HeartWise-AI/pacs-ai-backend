"""The page of a stored result, compared with the one its version drew: the AI rows have other words since 1.3.4 / 0.1.14. Same file in
PanEcho and EchoAlign.

``with_the_words`` writes each AI row of the earlier page again, from its own text and the words below, which are written here and not taken
from utils/html_parser.py. Everything else of that page stays as it is, so the comparison is of the whole page: section, order, labels,
highlights, numbers with their sign, "<", unit and margin, and the French text."""

import html
import json
import re
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
_CFG = json.loads((ROOT / "data" / "echo_report_thresholds.json").read_text(encoding="utf-8"))
# The folder is named /app in the image: the name of the model comes from its own description.
MODEL = json.loads((ROOT / "data" / "model_info.json").read_text(encoding="utf-8"))["modelId"]
_OUTPUTS = {spec["en"]: spec for spec in _CFG["aiDisplay"][MODEL]}
_VMAX = "AV peak velocity (AI estimate)"
_SCREENING = {
    "Aortic stenosis, MHI-calibrated screening label": "Sténose aortique, étiquette de dépistage calibrée sur l'ICM",
    "AS grade (released grade cuts)": "Grade de sténose aortique (seuils publiés)",
    "P(severe AS)": "P(SA sévère)",
    "P(any AS)": "P(toute SA)",
    "P(moderate or severe AS), released classifier": "P(SA modérée ou sévère), classificateur publié",
    _VMAX: "Vitesse de pointe aortique (estimation IA)",
    "AV peak velocity (uncorrected model output)": "Vitesse de pointe aortique (sortie du modèle non corrigée)",
}
# {class on the earlier page: (English, French)}; a class that is not here fails the comparison.
_WORDS = {
    "0.0": ("Not flagged", "Non signalé"), "1.0": ("Flagged", "Signalé"), "Normal": ("Normal", "Normale"), "None": ("None", "Aucune"),
    "Present": ("Present", "Présentes"), "None / Trace": ("None / Trace", "Aucune / minime"), "Moderate / Severe": ("Moderate / Severe", "Modérée / sévère"),
    "Mild / Moderate / Severe": ("Mild / Moderate / Severe", "Légère / modérée / sévère"),
    "none trace": ("None / trace", "Aucun / minime"), "mild mod severe": ("Mild / moderate / severe", "Léger / modéré / sévère"),
    "Moderately / Severely Increased": ("Moderately / Severely Increased", "Modérément / sévèrement augmentée"),
    "Moderately / Severely Decreased": ("Moderately / Severely Decreased", "Modérément / sévèrement réduite"),
    "Normal / Hyperdynamic": ("Normal / Hyperdynamic", "Normale / hyperdynamique"), "Decreased": ("Decreased", "Réduite"),
    "Moderately / Severely Dilated": ("Moderately / Severely Dilated", "Modérément / sévèrement dilatée"), "Dilated": ("Dilated", "Dilatée"),
    "Bicuspid": ("Bicuspid", "Bicuspide"), "Significant AS likely": ("Significant AS likely", "SA significative probable"),
    "No significant AS suspected": ("No significant AS suspected", "Pas de SA significative suspectée"),
    "called": ("Flagged", "Signalé"), "not called": ("Not flagged", "Non signalé"),
    "normal": ("Normal", "Normale"), "moderate": ("Moderate", "Modérée"), "severe": ("Severe", "Sévère"),
    "severe enlargement": ("Severe enlargement", "Dilatation sévère"), "severely reduced": ("Severely reduced", "Sévèrement réduite"),
    "grade iii": ("Grade III", "Dysfonction de grade III"), "no mitral calcification": ("None", "Aucune"), "mac severe": ("Severe", "Sévère"),
}
_NO_FINDING = {"normal": ("None", "Aucune")}
_WORDS_OF = {
    ("PanEcho", "LV hypertrophy"): {"Increased": ("Increased", "Épaisseur augmentée"), "Normal": ("Normal wall thickness", "Épaisseur normale")},
    ("PanEcho", "Moderate or greater LV hypertrophy"): {
        "Moderately / severely increased": ("Moderately / severely increased", "Épaisseur modérément / sévèrement augmentée"),
        "Normal or mildly increased": ("Normal or mildly increased", "Épaisseur normale ou légèrement augmentée")},
    ("PanEcho", "LV diastolic function"): {"Moderate / Severe": ("Moderate / Severe", "Dysfonction modérée / sévère")},
    ("PanEcho", "Bicuspid aortic valve"): {"Normal": ("Not detected", "Non détectée")},
    ("EchoAlign", "Left atrial size"): {"severe": ("Severe enlargement", "Dilatation sévère")},
    **{("EchoAlign", label): _NO_FINDING for label in ("LV hypertrophy", "Pulmonary hypertension", "AS grade (released grade cuts)", "Aortic valve regurgitation",
                                                       "Mitral valve regurgitation", "Tricuspid valve regurgitation")},
}
_ROW = re.compile(r'<tr( class="flag")?><td>(.*?)</td><td class="num(?: wrap)?">(.*?)</td></tr>', re.DOTALL)
_AI_TABLE = re.compile(r'(<div class="block ai"><div class="block-title">(?:(?!</div>).)*</div><table>)(.*?)(</table>)', re.DOTALL)
_PERCENT = r"(?:<|>)?\d+ %"
_CALL = re.compile(rf"(called|not called) \(P ({_PERCENT}), threshold ({_PERCENT})\)")
_SCREENING_CALL = re.compile(rf"({_PERCENT}) \((called|not called), threshold ({_PERCENT})\)")
_NUMBER = re.compile(r"(-?\d+(?:\.\d+)?)((?: (?:%|cm|cm/s|m/s|mL|mL/m²|mmHg))?)(?: ± (\d+(?:\.\d+)?)((?: \S+)?))?")


def _margin(label, shown):
    """The margin of the thresholds file, which the earlier page rounded more."""
    band = _CFG["asScreening"]["vmaxBand"][MODEL] if label == _VMAX else _OUTPUTS[label]["band"]
    assert shown == f"{band:.{2 if band < 1 or label == _VMAX else 1 if band < 10 else 0}f}", (label, shown, band)
    return f"{band:.2f}".rstrip("0").rstrip(".")


def _value(label, shown):
    """(English, French) of what an earlier page gave for this output, without its detail."""
    words = _WORDS_OF.get((MODEL, label), {}).get(shown) or _WORDS.get(shown)
    if words:
        return words
    call = _CALL.fullmatch(shown)
    if call:
        en, fr = _WORDS[call[1]]
        return f"{en} (P {call[2]}, threshold {call[3]})", f"{fr} (P {call[2]}, seuil {call[3]})"
    call = _SCREENING_CALL.fullmatch(shown)
    if call:
        en, fr = _WORDS[call[2]]
        return f"{call[1]} ({en}, threshold {call[3]})", f"{call[1]} ({fr}, seuil {call[3]})"
    if label.startswith("P("):
        assert re.fullmatch(_PERCENT, shown), (label, shown)
        return shown, shown
    number = _NUMBER.fullmatch(shown)
    assert number, (label, shown)
    en = number[1] + number[2] + (f" ± {_margin(label, number[3])}{number[4]}" if number[3] else "")
    return en, en.replace(".", ",")


def _both(en, fr):
    return html.escape(en) if en == fr else f'{html.escape(en)} · <span lang="fr">{html.escape(fr)}</span>'


def _row(found):
    label = html.unescape(found[2])
    english, _, french = found[3].partition('<br><span lang="fr">')
    shown, _, detail = html.unescape(english).partition("; ")
    en, fr = _value(label, shown)
    if detail:
        detail_fr = html.unescape(french.removesuffix("</span>")).partition(" ; ")[2]
        text = f'{html.escape(f"{en}; {detail}")}<br><span lang="fr">{html.escape(f"{fr} ; {detail_fr}")}</span>'
    else:
        text = _both(en, fr)
    label_fr = _SCREENING[label] if label in _SCREENING else _OUTPUTS[label]["fr"]
    return f'<tr{found[1] or ""}><td>{_both(label, label_fr)}</td><td class="num{" wrap" if detail or en != fr else ""}">{text}</td></tr>'


def with_the_words(before):
    """The page of an earlier version as it is drawn now."""
    page = _AI_TABLE.sub(lambda table: table[1] + _ROW.sub(_row, table[2]) + table[3], before)
    style = "  td.wrap { white-space: normal; }\n"
    if 'class="num wrap"' in page and style not in page:
        page = page.replace("  tr.flag td {", style + "  tr.flag td {", 1)
    return page


def same_but_for_the_words(page, before):
    return page == with_the_words(before)


def french_texts(page):
    """The text of every element in French."""
    return [html.unescape(re.sub(r"<[^>]+>", " ", text)) for _tag, text in re.findall(r'<(\w+)[^>]* lang="fr"[^>]*>(.*?)</\1>', page, re.DOTALL)]


def decimal_points(page):
    """The French texts with a digit, a point and a digit, outside a web address or the version of the thresholds."""
    kept = [re.sub(r"https?://\S+|arXiv:\S+|\d{4}-\d\d-\d\d\.\d+", "", text) for text in french_texts(page)]
    return [text for text in kept if re.search(r"\d\.\d", text)]
