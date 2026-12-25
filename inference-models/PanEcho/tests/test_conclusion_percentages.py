"""1.3.2: the percentage of a conclusion line is the probability of exactly the classes the line names.
Invented values only (no PHI)."""

import itertools
import json
import random
import re
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT))

from utils import echo_report as er  # noqa: E402
from utils.html_parser import HTMLParser  # noqa: E402

CFG = er.load_config(str(ROOT / "data" / "echo_report_thresholds.json"))
RULES = {rule["key"]: rule for rule in CFG["aiRules"]["PanEcho"]}
MULTICLASS = [rule for rule in RULES.values() if rule["kind"] == "multiclass"]
HEADS = {head["description"]: head for head in
         json.loads((ROOT / "models" / "output_class_mapping.json").read_text(encoding="utf-8")).values()}
AI = {"en": "AI estimate", "fr": "estimation IA"}

# Every line of a structure with three classes, and the position of the class it names in the model's output.
LINES = [
    ("LV size", 0, "Left ventricle — Mild LV dilation", "Ventricule gauche — Dilatation VG légère"),
    ("LV size", 1, "Left ventricle — Moderate or severe LV dilation", "Ventricule gauche — Dilatation VG modérée ou sévère"),
    ("LV systolic function", 0, "Left ventricle — Mildly reduced LV systolic function",
     "Ventricule gauche — Fonction systolique VG légèrement réduite"),
    ("LV systolic function", 1, "Left ventricle — Moderately or severely reduced LV systolic function",
     "Ventricule gauche — Fonction systolique VG modérément ou sévèrement réduite"),
    ("LV diastolic function", 1, "Left ventricle — Moderate or severe LV diastolic dysfunction",
     "Ventricule gauche — Dysfonction diastolique VG modérée ou sévère"),
    ("RV size", 0, "Right ventricle — Mild RV dilation", "Ventricule droit — Dilatation VD légère"),
    ("RV size", 1, "Right ventricle — Moderate or severe RV dilation", "Ventricule droit — Dilatation VD modérée ou sévère"),
    ("Left atrial (LA) size", 0, "Left atrium — Mild LA enlargement", "Oreillette gauche — Dilatation OG légère"),
    ("Left atrial (LA) size", 1, "Left atrium — Moderate or severe LA enlargement",
     "Oreillette gauche — Dilatation OG modérée ou sévère"),
    ("Aortic valve regurgitation", 1, "Aortic valve — Moderate or severe aortic regurgitation",
     "Valve aortique — Insuffisance aortique modérée ou sévère"),
    ("Mitral valve regurgitation", 1, "Mitral valve — Moderate or severe mitral regurgitation",
     "Valve mitrale — Insuffisance mitrale modérée ou sévère"),
    ("Tricuspid valve regurgitation", 1, "Tricuspid valve — Moderate or severe tricuspid regurgitation",
     "Valve tricuspide — Insuffisance tricuspide modérée ou sévère"),
]


def result_of(key, probabilities):
    """What the model stores for one head: its probabilities and the most probable class."""
    called = RULES[key]["classes"][max(range(3), key=lambda i: probabilities[i])]
    return {"diagnosis": json.dumps({key: called}), "predictions": {key: list(probabilities)}}


def lines_of(result, lang, measured=None):
    return [item["line"][lang] for item in er.build_report("PanEcho", result, measured, None, CFG)["conclusion"]]


@pytest.mark.parametrize("key,probabilities,percent,en,fr", [
    # As stored: mild, moderate or severe, normal.
    ("LV size", [0.344, 0.382, 0.274], 38, "Moderate or severe LV dilation", "Dilatation VG modérée ou sévère"),
    ("LV systolic function", [0.07, 0.91, 0.02], 91, "Moderately or severely reduced LV systolic function",
     "Fonction systolique VG modérément ou sévèrement réduite"),
    ("Left atrial (LA) size", [0.20, 0.46, 0.34], 46, "Moderate or severe LA enlargement",
     "Dilatation OG modérée ou sévère"),
])
def test_the_live_examples(key, probabilities, percent, en, fr):
    """Before: 73 %, 98 % and 66 %, the mild class counted in "moderate or severe"."""
    result = result_of(key, probabilities)
    assert [line.split(" — ")[1] for line in lines_of(result, "en")] == [f"{en} (AI estimate, {percent} %)"]
    assert [line.split(" — ")[1] for line in lines_of(result, "fr")] == [f"{fr} (estimation IA, {percent} %)"]


def test_every_line_of_a_multiclass_structure_is_listed_here():
    assert {(rule["key"], rule["classes"].index(name), text["en"], text["fr"])
            for rule in MULTICLASS for name, text in rule["positive"].items()} == {
        (key, index, en.split(" — ")[1], fr.split(" — ")[1]) for key, index, en, fr in LINES}


@pytest.mark.parametrize("rule", MULTICLASS, ids=lambda rule: rule["key"])
def test_the_classes_are_in_the_order_of_the_model_output(rule):
    assert [HEADS[rule["key"]][name] for name in rule["classes"]] == [0, 1, 2]


@pytest.mark.parametrize("key,index,en,fr", LINES, ids=[line[2] for line in LINES])
def test_a_line_gives_the_probability_of_the_class_it_names(key, index, en, fr):
    probabilities = [0.31, 0.31, 0.24]
    probabilities[index] = 0.45
    result = result_of(key, probabilities)
    report = er.build_report("PanEcho", result, None, None, CFG)
    assert [item["line"] for item in report["conclusion"]] == [
        {"en": f"{en} (AI estimate, 45 %)", "fr": f"{fr} (estimation IA, 45 %)"}]
    assert report["conclusion"][0]["probability"] == 0.45
    page = HTMLParser.generate_detection_results({"report": report, "modelLabel": "PanEcho"})
    assert f"{en} (AI estimate, 45 %)" in page and f"{fr} (estimation IA, 45 %)" in page


@pytest.mark.parametrize("key,en,fr", [
    ("LV size", "Moderate or severe LV dilation (AI estimate, 38 %)", "Dilatation VG modérée ou sévère (estimation IA, 38 %)")])
def test_the_note_beside_a_normal_measurement_and_the_ai_flags_have_it_too(key, en, fr):
    result = result_of(key, [0.344, 0.382, 0.274])
    measured = {"measurements": [{"site": "Left Ventricle", "measurement": "Left Ventricle Internal End Diastolic Dimension",
                                  "value": 4.8, "unit": "cm"}], "summary": {"lvidd": {"value": 4.8, "unit": "cm"}}}
    report = er.build_report("PanEcho", result, measured, "male", CFG)
    assert report["conclusion"] == []
    notes = [note for section in report["sections"] for note in section["notes"]]
    assert len(notes) == 1 and en in notes[0]["en"] and fr in notes[0]["fr"]
    flagged = er.not_assessed("PanEcho", result)["aiFlagged"]
    assert flagged == [{"en": f"Left ventricle — {en}", "fr": f"Ventricule gauche — {fr}"}]


def random_probabilities(draw):
    parts = [draw.random() ** 2 for _ in range(3)]
    return [part / sum(parts) for part in parts]


def classes_named(rule, text, lang):
    """The classes whose words are in the line, read from the wording and not from the code under test."""
    severities = {"en": {"mild": "Mild", "moderate": "Moderate", "severe": "Severe"},
                  "fr": {"mild": "lég", "moderate": "modéré", "severe": "sév"}}[lang]
    named = {word for word, stem in severities.items() if stem.casefold() in text.casefold()}
    return [i for i, name in enumerate(rule["classes"])
            if named & {word for word in ("mild", "moderate", "severe") if word in name.casefold()}]


@pytest.mark.parametrize("lang", ["en", "fr"])
@pytest.mark.parametrize("rule", MULTICLASS, ids=lambda rule: rule["key"])
def test_property_a_percentage_is_the_probability_of_exactly_the_classes_named(rule, lang):
    draw = random.Random(132)
    shown = 0
    cases = [random_probabilities(draw) for _ in range(400)]
    cases += [[a / 20, b / 20, 1 - (a + b) / 20] for a, b in itertools.product(range(21), repeat=2) if a + b <= 20]
    for probabilities in cases:
        result = result_of(rule["key"], probabilities)
        lines = lines_of(result, lang)
        # Which lines appear depends on the most probable class only.
        called = json.loads(result["diagnosis"])[rule["key"]]
        assert len(lines) == (1 if called in rule["positive"] else 0)
        for line in lines:
            shown += 1
            text, percent = re.fullmatch(rf"(.+) \({AI[lang]}, (\d+) %\)", line).groups()
            expected = sum(probabilities[i] for i in classes_named(rule, text, lang))
            assert int(percent) == round(expected * 100), (line, probabilities)
    assert shown > 100


def test_the_other_lines_name_what_their_percentage_is_of():
    """Aortic stenosis is a sum on purpose and says so; a yes/no finding has one class."""
    result = {"diagnosis": json.dumps({"Aortic valve stenosis": "Significant AS likely (MHI-calibrated screening, not a diagnosis)"}),
              "predictions": {"Aortic valve stenosis": [0.41, 0.39, 0.20]}}
    assert lines_of(result, "en") == [
        "Aortic valve — Significant (moderate or severe) aortic stenosis likely (AI estimate, P(any AS) 61 %, MHI-calibrated)"]
    for rule in RULES.values():
        if rule["kind"] != "binary":
            continue
        stored = 0.62 if rule["positiveIndex"] == 1 else 0.38
        result = {"diagnosis": json.dumps({rule["key"]: rule["positiveLabel"]}), "predictions": {},
                  "binaryProbabilities": {rule["key"]: stored}}
        assert f"{rule['text']['en']} (AI estimate, 62 %" in lines_of(result, "en")[0]
