"""Final reading (container 2.2.4): a short per-vessel summary written like a line of a cath report, built from the
stored display fields only (no model call, no language model). Pure Python, so a stored result gives the same text.

One line per vessel (left main; LAD with D1, D2; LCx with OM1, OM2, ramus; RCA with PDA and posterolateral, which
move to the LCx line in a left-dominant study), then one dominance line. Each segment gets one phrase from its shown %
(`display_pct`, rounded to the nearest 10) and its `display_state`:

    occluded                          occluded (CTO)            occluse (CTO)
    severe, shown >= 90%              critical ~90%             critique ~90 %
    severe, left main 50-69%          significant ~60%          significatif ~60 %
    severe, shown 70-89%              severe ~80%               sévère ~80 %
    possible, shown >= 30%            moderate to severe ~40%   modérée à sévère ~40 %
    possible, shown < 30%             mild to moderate ~20%     légère à modérée ~20 %
    not flagged, shown 30-49%         moderate ~40%             modérée ~40 %
    not flagged, shown 50-69%         intermediate ~60%         intermédiaire ~60 %
    not flagged, shown 1-29%          (mild: "mild disease elsewhere", or "mild disease only")
    shown 0%                          (nothing)
    no usable % (display_pct None), possible   possible significant lesion   lésion significative possible
    no usable %, not flagged          (nothing; the vessel line says "no stenosis flagged", never "no disease")

From rules fr2 (container 2.2.5), an abnormal predicted LAD FFR or iFR (`lad_physiology`) opens the LAD line and
makes it red: "severe by predicted FFR and iFR (prox and mid LAD)" / "sévère selon la FFR et l'iFR prédites (IVA
proximale et moyenne)". From fr3 (2.2.6) the phrase gives the predicted values and the model probability that each
is abnormal: "severe by predicted FFR 0.76 and iFR 0.82 (prox and mid LAD;
probability abnormal ~70% and ~90%)", probabilities to the nearest 10%; the schema labels and the segment table also show each % rounded to the nearest 10 ("~70%").
Results stored with fr1 or fr2 keep their text.

Rules fr7 (DeepCORO-JEPA 2.2.11) replace the words of the table above by one scale, on the exact `display_pct`. Each
displayed segment carries its word in `display_severity` (see `severity`):

    normal             0%, not flagged
    mild               1-29%, and a flagged lesion shown 0%     mild · légère
    mild_to_moderate   30-49%; left main 30-44%                 mild to moderate · légère à modérée
    moderate           50-69%, not for the left main            moderate · modérée
    severe             70-89%; left main 45-89%                 severe · sévère
    critical           90-99%                                   critical · critique
    occluded           shown 100% occluded                      occluded · occluse

The number printed next to the word is the nearest 10, unless that is the first number of the next word; then it is the
multiple of 5 below that limit (`rounded_in_band`): 47% reads "~45%", 88% "~85%", 99% "~95%". The limits of the
left main are 30, 45 and 90: 44% reads "mild to moderate ~40%", 45-54% "severe ~50%". A flagged lesion shown below
70% (left main 45%) reads like any other and keeps a flag, "mid LCx mild to moderate ~40% (flagged by the model, to
verify)"; its mark in the stored result is `display_state` possible. A segment from 30% is named, below 30% it is summed
up as before unless it is flagged.

The left main counts as severe from 45% (owner decision, 2026-12-24), flagged or not: `with_severity` also writes its
`display_state` severe. This is a rule of the reading. The label of `prob_significant` and of `p_severe_calibrated` for the left
main is still a stenosis of 50% or more, and so is its severe display threshold (display_calibration.py).

Rules fr7 also take the predicted FFR/iFR off the LAD line, whose words and colour are now those of the stenoses only, like
the other vessels. It becomes a statement of its own, `physiology` (see `physiology_statement`), printed after the vessel lines, amber when abnormal: "Predicted physiology (LAD): predicted
FFR 0.76 and iFR 0.82 abnormal (prox and mid LAD; probability abnormal ~70% and ~90%)". It is abnormal when either index
is, as before; it is also given when it is not abnormal, and left out without FFR/iFR outputs or without a left run. It is
not one of the `lines`, so it does not count as a vessel or in the worst colour.

Rules fr8 (2.2.12) write the same reading as fr7. They change the words around it: a flagged lesion below the limit is named in
the legend, the hover texts, the segment detail, the method and the diagnosis by the word of its % and "flagged by the model, to
verify", where fr7 still said "possible significant lesion". French gender: in the reading the words agree with
the segment, the subject of the sentence ("tronc commun léger ~25 % (signalé …)"); everywhere else they qualify the stenosis and
are feminine for every segment ("Légère (signalée …)", "Occluse", "sténose affichée 47 %"); only the label "Normal" and the
finding tags ("Calcifié") do not change. A flagged lesion without a % reads "flagged by the model, to verify". Up to 2.2.12 the
page of an fr8 result still had "Occlus" and "affiché": the page changed in 2.2.13, not the stored text.

Rules fr9 (2.2.14, owner decision 2026-12-28) drop the words "flagged by the model, to verify": a flagged lesion with a % reads
like any other lesion, "mid LCx mild to moderate ~40%", in the reading and around it. It is still named below 30%, and its mark is still
`display_state` possible. D1 and D2 with the same word, % and findings share a phrase, flagged or not; with the ramus it is
masculine in French ("OM1, ramus légers à modérés ~40 %"). A flagged lesion without a %
(DeepCoro_CLIP generic only) has no word for its size and reads "ramus: stenosis flagged". A stored fr7 or fr8 result is checked against its own
rules and drawn with fr9 (`drawn_rules`).

Rules fr4 (never released), fr5 (2.2.9) and fr6 (2.2.10: left main significant at 50-69%, severe from 70%), both merged but
never deployed, are not accepted: no stored result has them.

Calcification and thrombus flags are added in brackets to a listed segment. Main-vessel segments read proximal to
distal, joined by "then"; branches with the same phrase are merged ("D1, D2 mild to moderate ~20%"). No probability
and no "chance ≥70%" is printed here. `band` gives the colour of a segment: green (shown 0%, not flagged), grey (no %
and not flagged: nothing is claimed), yellow (1-69%, possible included), red (severe or occluded).

Two optional fields of a segment, not used by DeepCORO-JEPA: `calls`, lesion calls that are named at the end of the
vessel line ("thrombus flag: mid RCA") instead of being drawn; `below_severe`, which keeps the rounding of a segment that
is not severe under 70% (65-69% reads "~65%").
"""
from __future__ import annotations

import math

RULES = "fr3"  # version of these rules when a result does not name one (DeepCORO-CLIP generic 1.2.1 or earlier); stored with the text
# fr1: 2.2.4, no FFR/iFR on the LAD line; fr2: 2.2.5, no values; fr3: 2.2.6; fr7: 2.2.11, stenosis scale, left main severe from 45%,
# FFR/iFR on its own line; fr8: 2.2.12, same reading, no "possible significant lesion" around it; fr9: 2.2.14, no flag words after a %
KNOWN_RULES = ("fr1", "fr2", "fr3", "fr7", "fr8", "fr9")
PHYSIOLOGY_RULES = ("fr7", "fr8", "fr9")  # rules under which the predicted FFR/iFR is a statement of its own
SEVERITY_RULES = ("fr7", "fr8", "fr9")  # rules under which each displayed segment has a `display_severity`
FLAG_WORDS_RULES = ("fr8", "fr9")  # rules under which every text names a possible lesion by the word of its %
FLAG_TAG_RULES = ("fr7", "fr8")  # rules whose reading adds FLAGGED after the % of a possible lesion
MIXED_GENDER_RULES = ("fr9",)  # rules under which "OM1, ramus" is a masculine plural; feminine before
LEFT_MAIN_SEVERE_FROM = 45  # %, under SEVERITY_RULES; 50 before
BANDS = ("green", "grey", "yellow", "red")

# (key, EN line label, FR line label, main segments proximal to distal, branches)
VESSELS = (
    ("left_main", "Left main", "Tronc commun", ("left_main",), ()),
    ("lad", "LAD", "IVA", ("prox_lad", "mid_lad", "dist_lad"), ("D1", "D2")),
    ("lcx", "LCx", "Cx", ("prox_lcx", "mid_lcx", "dist_lcx"), ("om1", "om2", "bx")),
    ("rca", "RCA", "CD", ("prox_rca", "mid_rca", "dist_rca"), ("pda", "posterolateral")),
)
DOMINANT_BRANCHES = ("pda", "posterolateral")  # on the LCx line in a left-dominant study
NAME_EN = {"left_main": "left main", "prox_lad": "prox LAD", "mid_lad": "mid LAD", "dist_lad": "dist LAD", "D1": "D1",
           "D2": "D2", "prox_lcx": "prox LCx", "mid_lcx": "mid LCx", "dist_lcx": "dist LCx", "om1": "OM1", "om2": "OM2",
           "bx": "ramus", "prox_rca": "prox RCA", "mid_rca": "mid RCA", "dist_rca": "dist RCA", "pda": "PDA",
           "posterolateral": "PL"}
NAME_FR = {"left_main": "tronc commun", "prox_lad": "IVA proximale", "mid_lad": "IVA moyenne", "dist_lad": "IVA distale",
           "D1": "D1", "D2": "D2", "prox_lcx": "Cx proximale", "mid_lcx": "Cx moyenne", "dist_lcx": "Cx distale",
           "om1": "OM1", "om2": "OM2", "bx": "ramus", "prox_rca": "CD proximale", "mid_rca": "CD moyenne",
           "dist_rca": "CD distale", "pda": "IVP", "posterolateral": "RVG"}
MASCULINE = {"left_main", "bx"}  # French agreement: le tronc commun, le ramus; the arteries are feminine
# phrase key -> EN, FR (feminine singular, feminine plural, masculine singular, masculine plural: branches with the ramus, from fr9)
WORDS = {
    "occluded": ("occluded", ("occluse", "occluses", "occlus", "occlus")),
    "critical": ("critical", ("critique", "critiques", "critique", "critiques")),
    "significant": ("significant", ("significative", "significatives", "significatif", "significatifs")),
    "severe": ("severe", ("sévère", "sévères", "sévère", "sévères")),
    "moderate_severe": ("moderate to severe", ("modérée à sévère", "modérées à sévères", "modéré à sévère", "modérés à sévères")),
    "mild_moderate": ("mild to moderate", ("légère à modérée", "légères à modérées", "léger à modéré", "légers à modérés")),
    "mild_named": ("mild", ("légère", "légères", "léger", "légers")),
    "moderate": ("moderate", ("modérée", "modérées", "modéré", "modérés")),
    "intermediate": ("intermediate", ("intermédiaire", "intermédiaires", "intermédiaire", "intermédiaires")),
    "possible": ("possible significant lesion", ("lésion significative possible", "lésions significatives possibles",
                                                 "lésion significative possible", "lésions significatives possibles")),
}
TAGS = {"calcif": ("calcified", ("calcifiée", "calcifiées", "calcifié", "calcifiés")), "thrombus": ("thrombus", ("thrombus",) * 4)}
FLAGGED = ("flagged by the model, to verify", ("signalée par le modèle, à vérifier", "signalées par le modèle, à vérifier",
                                               "signalé par le modèle, à vérifier", "signalés par le modèle, à vérifier"))  # fr7, a possible lesion
WORDS["flagged"] = FLAGGED  # fr8, a possible lesion without a usable %
# fr9, the same after the name and a colon: "ramus: stenosis flagged" (2026-12-28); in both languages the words agree with
# the stenosis, not with the segment
WORDS["stenosis_flagged"] = ("stenosis flagged", ("sténose signalée", "sténoses signalées", "sténose signalée", "sténoses signalées"))
STENOSES_FLAGGED = "stenoses flagged"  # several branches
# table category of each phrase key (EN · FR), also for the mild and normal segments the final reading leaves out
CATEGORY = {"occluded": ("Occluded", "Occlus"), "critical": ("Critical", "Critique"),
            "significant": ("Significant", "Significatif"), "severe": ("Severe", "Sévère"),
            "moderate_severe": ("Moderate to severe", "Modérée à sévère"),
            "mild_moderate": ("Mild to moderate", "Légère à modérée"), "moderate": ("Moderate", "Modérée"),
            "intermediate": ("Intermediate", "Intermédiaire"), "mild": ("Mild", "Légère"), "mild_named": ("Mild", "Légère"), "normal": ("Normal", "Normal"),
            "possible": ("Possible lesion", "Lésion possible"), "stenosis_flagged": ("Stenosis flagged", "Sténose signalée"),
            "not_flagged": ("Stenosis not flagged", "Sténose non signalée")}
# a lesion call named in the vessel line (`calls`)
CALLS = {"thrombus": ("thrombus flag", "thrombus signalé"), "cto": ("CTO flag", "CTO signalée"),
         "calcif": ("calcification flag", "calcification signalée")}


def drawn_rules(rules: str) -> str:
    """The rules a page is drawn with: fr9 for a result stored with fr7 or fr8, whose reading has the flag words."""
    return "fr9" if rules in FLAG_TAG_RULES else rules


def rules_names(rules: str, stored: str | None) -> tuple[str, str]:
    """The rules in the method details (EN, FR): "fr9", or "fr9; stored as fr8" when the result was stored with others."""
    return (rules, rules) if stored in (None, rules) else (f"{rules}; stored as {stored}", f"{rules} ; enregistrée en {stored}")


def rounded(pct: float) -> int:
    """Nearest 10 (half up), at least 10 for a non-zero %, at most 90 unless occluded."""
    return min(max(int(math.floor(pct / 10 + 0.5)) * 10, 10), 90)


def scale(segment: str) -> tuple:
    """fr7: (first %, `display_severity`) of each word of a segment that is neither normal nor occluded."""
    if segment == "left_main":
        return (1, "mild"), (30, "mild_to_moderate"), (LEFT_MAIN_SEVERE_FROM, "severe"), (90, "critical")
    return (1, "mild"), (30, "mild_to_moderate"), (50, "moderate"), (70, "severe"), (90, "critical")


def left_main_severe_from(rules: str | None) -> int:
    """The % from which the left main counts as severe in a result with these rules."""
    return LEFT_MAIN_SEVERE_FROM if rules in SEVERITY_RULES else 50


def rounded_in_band(pct: int, segment: str) -> int:
    """fr7: nearest 10 (half up, at least 10), or the multiple of 5 below the next limit when that would reach it."""
    limit = min([first for first, _ in scale(segment) if first > max(pct, 1)], default=100)
    n = max(int(math.floor(pct / 10 + 0.5)) * 10, 10)
    return n if n < limit else limit - 5


def rounded_pct(v: dict, segment: str) -> int:
    """`rounded` of the shown %; 65 for a `below_severe` segment that the nearest 10 would show as 70. From fr7
    `rounded_in_band`."""
    if "display_severity" in v:
        return rounded_in_band(int(v["display_pct"]), segment)
    n = rounded(int(v["display_pct"]))
    return 65 if v.get("below_severe") and v.get("display_state") != "severe" and n >= 70 else n


def rounded_text(v: dict, segment: str, lang: str | None = None) -> str:
    """The shown % as the report labels and table give it from fr3 (2.2.6): nearest 10 with "~" ("~70%"),
    "100%" when occluded, "0%" when shown 0% (from fr7 "~10%" for a possible lesion, as in the reading)."""
    text = "100" if is_occluded(v) else "0" if reads_normal(v) else f"~{rounded_pct(v, segment)}"
    return f"{text}\u00a0%" if lang == "fr" else f"{text}%"


def is_occluded(v: dict) -> bool:
    return v.get("display_category") == "occluded"


def reads_normal(v: dict) -> bool:
    """Shown 0%; from fr7 a possible lesion shown 0% is not normal, it reads mild."""
    return not int(v["display_pct"]) and v.get("display_severity", "normal") == "normal"


def severity(v: dict, segment: str) -> str | None:
    """`display_severity` of a displayed segment (fr7, see the module table); None without a usable %."""
    if is_occluded(v):
        return "occluded"
    if v["display_pct"] is None:
        return None
    pct = int(v["display_pct"])
    if pct == 0 and v.get("display_state") != "possible":
        return "normal"
    return [word for first, word in scale(segment) if first <= max(pct, 1)][-1]


def with_severity(segments: dict, rules: str) -> dict:
    """The displayed segments with the `display_severity` of `rules`; without it for rules that have none. A segment whose
    word is severe or more has the state severe (the left main from 45%, where the display calibration says 50%)."""
    out = {g: {k: x for k, x in v.items() if k != "display_severity"} for g, v in segments.items()}
    if rules in SEVERITY_RULES:
        out = {g: {**v, "display_severity": word} if (word := severity(v, g)) else v for g, v in out.items()}
        out = {g: {**v, "display_state": "severe"} if v.get("display_severity") in ("severe", "critical", "occluded") else v
               for g, v in out.items()}
    return out


def phrase_key(v: dict, segment: str) -> str:
    """The phrase of a displayed segment (see the module table); "mild", "normal" and "not_flagged" are not listed."""
    state = v.get("display_state")
    if v["display_pct"] is None:  # the model gives no usable % for this segment
        return "possible" if state == "possible" else "not_flagged"
    pct = int(v["display_pct"])
    if is_occluded(v):
        return "occluded"
    if "display_severity" in v:  # fr7: a mild lesion is named only when it is flagged
        word = v["display_severity"]
        return ("mild_named" if word == "mild" and state == "possible" else "mild_moderate" if word == "mild_to_moderate" else word)
    if state == "severe":
        return "critical" if pct >= 90 else "significant" if segment == "left_main" and pct < 70 else "severe"
    if state == "possible":
        return "moderate_severe" if pct >= 30 else "mild_moderate"
    return "normal" if pct == 0 else "mild" if pct < 30 else "moderate" if pct < 50 else "intermediate"


def band(v: dict, segment: str) -> str:
    """green: shown 0% and not flagged; grey: no % and not flagged; red: severe (>= 70%, left main >= 50%, from fr7 45%) or occluded;
    yellow: the rest."""
    if v.get("display_state") == "severe" or is_occluded(v):
        return "red"
    if v["display_pct"] is None and v.get("display_state") != "possible":
        return "grey"
    return "green" if not v["display_pct"] and v.get("display_state") != "possible" else "yellow"


def flag_key(key: str, flag_words: bool, flag_tag: bool = False) -> str:
    """The phrase of a possible lesion without a usable %: "stenosis_flagged" (fr9), "flagged" (fr8: `flag_words` and `flag_tag`)."""
    return key if not flag_words or key != "possible" else "flagged" if flag_tag else "stenosis_flagged"


def category(v: dict, segment: str, flag_words: bool = False) -> tuple[str, str]:
    """The label of the phrase (EN, FR); fr8 (`flag_words`): "Occluse", feminine like the other labels."""
    key = flag_key(phrase_key(v, segment), flag_words)
    return ("Occluded", "Occluse") if flag_words and key == "occluded" else CATEGORY[key]


def _value(v: dict, key: str, segment: str) -> tuple[str, str]:
    """(" ~40%", " ~40 %") for a graded phrase; the occluded phrase carries its tag instead."""
    if key in ("occluded", "possible", "flagged", "stenosis_flagged"):
        return "", ""
    n = rounded_pct(v, segment)
    return f" ~{n}%", f" ~{n} %"


def _tags(v: dict, key: str, fr_form: int, flag_tag: bool = False) -> tuple[str, str]:
    """(EN, FR) in brackets after the phrase: " (calcified)"; `flag_tag` (FLAG_TAG_RULES): " (calcified; flagged by the model, to
    verify)"."""
    en, fr = [], []
    if key == "occluded" and v.get("occlusion_tag") == "CTO":
        en.append("CTO"), fr.append("CTO")
    for k, (t_en, t_fr) in TAGS.items():
        if v.get(k):
            en.append(t_en), fr.append(t_fr[fr_form])
    en, fr = [", ".join(en)] if en else [], [", ".join(fr)] if fr else []
    if flag_tag and "display_severity" in v and v.get("display_state") == "possible":
        en.append(FLAGGED[0]), fr.append(FLAGGED[1][fr_form])
    return f" ({'; '.join(en)})" if en else "", f" ({' ; '.join(fr)})" if fr else ""


def possible_words(v: dict, segment: str) -> tuple[str, str]:
    """A possible lesion outside the reading: ("mild to moderate", "légère à modérée"), feminine for every segment;
    ("stenosis flagged", "sténose signalée") without a usable %."""
    en, french = WORDS[flag_key(phrase_key(v, segment), flag_words=True)]
    return en, french[0]


def _item(names: list, v: dict, key: str, flag_tag: bool = False, mixed_gender: bool = False) -> tuple[str, str]:
    """One listed item: "D1, D2 mild to moderate ~20%" / "D1, D2 légères à modérées ~20 %"; `mixed_gender`: "OM1, ramus légers à
    modérés ~20 %"."""
    masculine = any(g in MASCULINE for g in names)
    fr_form = (3 if mixed_gender and masculine else 1) if len(names) > 1 else 2 if masculine else 0
    w_en, w_fr = WORDS[key][0], WORDS[key][1][fr_form]
    n_en, n_fr = _value(v, key, names[0])
    t_en, t_fr = _tags(v, key, fr_form, flag_tag)
    colon_en, colon_fr = (":", " :") if key == "stenosis_flagged" else ("", "")
    if key == "stenosis_flagged" and len(names) > 1:
        w_en = STENOSES_FLAGGED
    return (f"{', '.join(NAME_EN[g] for g in names)}{colon_en} {w_en}{n_en}{t_en}",
            f"{', '.join(NAME_FR[g] for g in names)}{colon_fr} {w_fr}{n_fr}{t_fr}")


def _signature(v: dict, key: str, segment: str, flag_tag: bool = False) -> tuple:
    return key, _value(v, key, segment), _tags(v, key, 1, flag_tag)


def calls_text(segs: dict, names: list) -> tuple[str, str]:
    """The lesion `calls` of these segments: ("thrombus flag: mid RCA; CTO flag: mid RCA", "thrombus signalé : …")."""
    hit = [(words, [g for g in names if k in segs[g].get("calls", ())]) for k, words in CALLS.items()]
    return ("; ".join(f"{en}: {', '.join(NAME_EN[g] for g in gs)}" for (en, _), gs in hit if gs),
            " ; ".join(f"{fr} : {', '.join(NAME_FR[g] for g in gs)}" for (_, fr), gs in hit if gs))


def vessel_line(segs: dict, main: tuple, branches: tuple, not_imaged: set, masculine: bool = False,
                flag_words: bool = False, flag_tag: bool = False, mixed_gender: bool = False) -> tuple[str, str, str]:
    """(EN, FR, band) of one vessel. `segs`: displayed segments; `not_imaged`: segments of a side with no run read;
    `flag_words`: see `flag_key`; `flag_tag`: see `_tags`; `mixed_gender`: see `_item`."""
    present = [g for g in (*main, *branches) if g in segs]
    if not present:
        if any(g in not_imaged for g in (*main, *branches)):
            return "not imaged", "non imagé" if masculine else "non imagée", "grey"
        return "not shown", "non affiché" if masculine else "non affichée", "grey"
    keys = {g: flag_key(phrase_key(segs[g], g), flag_words, flag_tag) for g in present}
    listed = lambda gs: [g for g in gs if g in segs and keys[g] not in ("mild", "normal", "not_flagged")]
    mains = [_item([g], segs[g], keys[g], flag_tag) for g in listed(main)]
    groups: list[list] = []  # branches with the same phrase, value and tags, in anatomical order
    for g in listed(branches):
        same = next((grp for grp in groups if _signature(segs[grp[0]], keys[grp[0]], grp[0], flag_tag)
                     == _signature(segs[g], keys[g], g, flag_tag)), None)
        same.append(g) if same else groups.append([g])
    side = [_item(grp, segs[grp[0]], keys[grp[0]], flag_tag, mixed_gender) for grp in groups]
    mild = any(keys[g] == "mild" for g in present)
    worst = max((BANDS.index(band(segs[g], g)) for g in present), default=0)
    calls_en, calls_fr = calls_text(segs, present)
    if not mains and not side:
        if "not_flagged" in keys.values():  # segments without a usable %: say only what the model says
            en, fr = "no stenosis flagged", "aucune sténose signalée"
            if mild:
                en, fr = f"{en}, mild disease by the estimated %", f"{fr}, atteinte légère selon le % estimé"
            return (f"{en}; {calls_en}" if calls_en else en, f"{fr} ; {calls_fr}" if calls_fr else fr, BANDS[worst])
        if mild:
            return ("mild disease, no significant stenosis", "atteinte légère, sans sténose significative", BANDS[worst])
        return ("no significant disease", "pas de maladie significative", BANDS[worst])
    parts_en, parts_fr = [], []
    if mains:
        parts_en.append(", then ".join(e for e, _ in mains))
        parts_fr.append(", puis ".join(f for _, f in mains))
    if side:
        parts_en.append(", ".join(e for e, _ in side))
        parts_fr.append(", ".join(f for _, f in side))
    if mild:
        parts_en.append("mild disease elsewhere")
        parts_fr.append("atteinte légère ailleurs")
    if calls_en:
        parts_en.append(calls_en)
        parts_fr.append(calls_fr)
    return "; ".join(parts_en), " ; ".join(parts_fr), BANDS[worst]


ART = {"ffr": "la FFR", "ifr": "l'iFR"}  # French article + name
REGION_EN = {("prox_lad", "mid_lad"): "prox and mid LAD"}
REGION_FR = {("prox_lad", "mid_lad"): "IVA proximale et moyenne"}


def physiology_phrase(phys: dict | None, rules: str = RULES) -> tuple[str, str] | None:
    """(EN, FR) when the predicted LAD FFR or iFR is abnormal, else None. fr2: no value; fr3: the predicted values and
    the probability that each is abnormal."""
    if not phys or phys.get("assessed") is False:
        return None
    hit = [k for k in ("ffr", "ifr") if phys.get(f"{k}_abnormal")]
    if not hit:
        return None
    name = {"ffr": "FFR", "ifr": "iFR"}
    values = rules not in ("fr1", "fr2") and all(isinstance(phys.get(k), (int, float)) for k in hit)
    val_en = lambda k: f" {phys[k]:.2f}" if values else ""
    val_fr = lambda k: f" {phys[k]:.2f}".replace(".", ",") if values else ""
    if values:
        en = " and ".join(f"{name[k]}{val_en(k)}" for k in hit)
        fr = " et ".join(f"{ART[k]} prédite{val_fr(k)}" for k in hit)
    else:
        en = " and ".join(name[k] for k in hit)
        fr = " et ".join({"ffr": "la FFR", "ifr": "l'iFR"}[k] for k in hit) + (" prédites" if len(hit) > 1 else " prédite")
    region = tuple(phys.get("region") or ())
    r_en, r_fr = REGION_EN.get(region), REGION_FR.get(region)
    probs = [phys.get(f"{k}_abnormal_prob") for k in hit]
    p_en = p_fr = ""
    if values and all(isinstance(p, (int, float)) for p in probs):
        ten = lambda p: int(math.floor(p * 10 + 0.5)) * 10  # nearest 10%
        p_en = "probability abnormal " + " and ".join(f"~{ten(p)}%" for p in probs)
        p_fr = "probabilité anormale " + " et ".join(f"~{ten(p)} %" for p in probs)
    inner_en = "; ".join(x for x in (r_en, p_en) if x)
    inner_fr = " ; ".join(x for x in (r_fr, p_fr) if x)
    return (f"severe by predicted {en}" + (f" ({inner_en})" if inner_en else ""),
            f"sévère selon {fr}" + (f" ({inner_fr})" if inner_fr else ""))


NAME_INDEX = {"ffr": "FFR", "ifr": "iFR"}


def physiology_statement(phys: dict | None) -> dict | None:
    """fr7: {"label_en", "label_fr", "call": "abnormal" / "not_abnormal", "band": "yellow" / "", "values": {"ffr", "ifr":
    {"value", "abnormal", "abnormal_prob"}}, "text": {"en", "fr"}}; None without outputs or when not assessed. Only the
    indices the result has. The call is
    abnormal when either index is (`ffr_abnormal`, `ifr_abnormal`: probability above its threshold, not the value)."""
    if not phys or phys.get("assessed") is False:
        return None
    values = {k: {"value": phys[k], "abnormal": phys[f"{k}_abnormal"], "abnormal_prob": phys.get(f"{k}_abnormal_prob")}
              for k in ("ffr", "ifr") if phys.get(k) is not None and phys.get(f"{k}_abnormal") is not None}
    if not values:
        return None
    calls = [v["abnormal"] for v in values.values()]
    names_en = [f"{NAME_INDEX[k]} {v['value']:.2f}" for k, v in values.items()]
    names_fr = [f"{NAME_INDEX[k]} prédite {v['value']:.2f}".replace(".", ",") for k, v in values.items()]
    if len(set(calls)) == 1:
        no_en, no_fr, s = "" if calls[0] else "not ", "" if calls[0] else "non ", "s" if len(calls) > 1 else ""
        en, fr = f"{' and '.join(names_en)} {no_en}abnormal", f"{' et '.join(names_fr)} {no_fr}anormale{s}"
    else:
        en = ", ".join(f"{n} {'' if hit else 'not '}abnormal" for n, hit in zip(names_en, calls))
        fr = ", ".join(f"{n} {'' if hit else 'non '}anormale" for n, hit in zip(names_fr, calls))
    region = tuple(phys.get("region") or ())
    inner_en, inner_fr = [REGION_EN.get(region)], [REGION_FR.get(region)]
    probs = [v["abnormal_prob"] for v in values.values()]
    if None not in probs:
        ten = [int(math.floor(p * 10 + 0.5)) * 10 for p in probs]  # nearest 10%, never "~0%"
        inner_en.append("probability abnormal " + " and ".join(f"~{p}%" if p else "<5%" for p in ten))
        inner_fr.append("probabilité anormale " + " et ".join(f"~{p} %" if p else "<5 %" for p in ten))
    abnormal = any(calls)
    bracket = lambda parts, sep: f" ({sep.join(x for x in parts if x)})" if any(parts) else ""
    return {"label_en": "Predicted physiology (LAD)", "label_fr": "Physiologie prédite (IVA)",
            "call": "abnormal" if abnormal else "not_abnormal", "band": "yellow" if abnormal else "", "values": values,
            "text": {"en": f"predicted {en}{bracket(inner_en, '; ')}", "fr": f"{fr}{bracket(inner_fr, ' ; ')}"}}


def printed_lines(reading: dict) -> list[dict]:
    """The lines to print: the stored `lines`, with the physiology statement (fr7) after the vessels."""
    lines, phys = list(reading["lines"]), reading.get("physiology")
    if phys:
        at = next((i for i, x in enumerate(lines) if x["vessel"] == "dominance"), len(lines))
        lines.insert(at, {"vessel": "physiology", "label_en": phys["label_en"], "label_fr": phys["label_fr"],
                          **phys["text"], "band": phys["band"]})
    return lines


def dominance_line(dom: dict | None) -> tuple[str, str]:
    if not dom:
        return "not provided (schema drawn right dominant)", "non fournie (schéma en dominance droite)"
    en, fr = ("right", "droite") if dom["call"] == "right" else ("left", "gauche")
    if dom.get("method") == "majority":
        votes = dom["right_votes"] if dom["call"] == "right" else dom["left_votes"]
        return (f"{en} (angiogram classifier, {votes} of {dom['video_count']} runs)",
                f"{fr} (classificateur d'angiographie, {votes} injections sur {dom['video_count']})")
    return (f"{en} (angiogram classifier, tie broken by mean probability)",
            f"{fr} (classificateur d'angiographie, égalité départagée par la probabilité moyenne)")


def final_reading(preds: dict, rules: str = RULES) -> dict:
    """{"rules", "lines": [{"vessel", "label_en", "label_fr", "en", "fr", "band"}], "en", "fr"} for a result with
    display states (2.2.3 fields), and from fr7 "physiology" when there is one (`physiology_statement`). Leaves out the posterior LV branch, unsupported and not-assessed segments."""
    hidden = {"lvp"} | set(preds.get("unsupported_segments") or ())
    raw = preds["segments"]
    not_imaged = {g for g, v in raw.items() if v.get("assessed") is False}
    segs = {g: v for g, v in raw.items() if g not in hidden and g not in not_imaged and "display_pct" in v}
    segs = with_severity(segs, rules)
    dom = preds.get("coronary_dominance")
    left = bool(dom and dom.get("call") == "left")
    lines = []
    for key, label_en, label_fr, main, branches in VESSELS:
        if left and key == "lcx":
            branches = (*branches, *DOMINANT_BRANCHES)
        elif left and key == "rca":
            branches = tuple(g for g in branches if g not in DOMINANT_BRANCHES)
        en, fr, colour = vessel_line(segs, main, branches, not_imaged, masculine=key == "left_main",
                                     flag_words=rules in FLAG_WORDS_RULES, flag_tag=rules in FLAG_TAG_RULES,
                                     mixed_gender=rules in MIXED_GENDER_RULES)
        if key == "lad" and rules not in ("fr1", *PHYSIOLOGY_RULES) and (phys := physiology_phrase(preds.get("lad_physiology"), rules)):
            en, fr, colour = f"{phys[0]}; {en}", f"{phys[1]} ; {fr}", "red"
        lines.append({"vessel": key, "label_en": label_en, "label_fr": label_fr, "en": en, "fr": fr, "band": colour})
    d_en, d_fr = dominance_line(dom)
    lines.append({"vessel": "dominance", "label_en": "Dominance", "label_fr": "Dominance", "en": d_en, "fr": d_fr,
                  "band": ""})
    reading = {"rules": rules, "lines": lines}
    if rules in PHYSIOLOGY_RULES and (statement := physiology_statement(preds.get("lad_physiology"))):
        reading["physiology"] = statement
    printed = printed_lines(reading)
    return {**reading, "en": "\n".join(f"{x['label_en']}: {x['en']}." for x in printed),
            "fr": "\n".join(f"{x['label_fr']} : {x['fr']}." for x in printed)}
