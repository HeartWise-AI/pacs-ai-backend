"""VENTRIC-AI: risk of AKI (48 h), MACE (1 year) and heart-failure hospitalization (1 year) after coronary
angiography, from the V11 TabPFN models of HeartWise-AI/VentricAI.

The values come from the pre-inference form (`additionalMetadata`, one key per field of models/fields.json,
SI units); the images of the request are not read. Each outcome's model is the fitted .tabpfn_fit file of
VentricAI's release bundle, scored on CPU with VentricAI's own scoring environment (Python 3.10.13, numpy 2.2.6,
pandas 2.3.3, scikit-learn 1.7.2, tabpfn 8.0.3, torch 2.12.0 + CUDA 13.0). Values go in raw, in the fitted column order;
a value left blank goes in as missing (NaN), which TabPFN takes natively, as in VentricAI.

Each outcome is read at one threshold, as in the VENTRIC-AI manuscript (models/operating_points.json): AKI at the
rule-out threshold (sensitivity >= 90 %), MACE and HF hospitalization at the rule-in threshold (specificity >= 90 %),
both from development out-of-fold predictions. Below it reads "low risk", at or above it "at risk". The report gives,
for the patient's group, how many MHI held-out test-set patients had the outcome (NPV for low risk, PPV for at risk)
and the overall rate; it does not show the probability, which is a model output and not a calibrated risk (it stays
in the JSON result).

models/ventricai.json says which models this container serves (`stage`): the clinical model ("noai", model 1,
before the procedure) or the angiogram model ("pre", model 2, start of the procedure, which adds the AI values
read from the diagnostic angiogram).
"""
from __future__ import annotations

import base64
import json
import math
import sys
from dataclasses import dataclass
from pathlib import Path
from typing import Optional

import os
import numpy as np
import torch

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE / "vendor"))
from ventricai_validate import score, spec  # noqa: E402

from report_input import difference, fail, member, number, unwrap  # noqa: E402
from utils.genericLogic import BasePredictionService  # noqa: E402
from utils.http_utils import Config, JsonPredictionResponse, PredictRequest  # noqa: E402

ARTIFACTS = HERE / "artifacts"
DECIMALS = 4            # stored precision of a probability; the category is read from the stored value
CATEGORIES = {
    "low": ("Low risk", "Risque faible"),
    "at_risk": ("At risk", "À risque"),
}
RULES = {   # threshold key in artifacts/manifest.json -> (JSON name, English, French)
    "se90_rule_out": ("rule_out", "rule-out threshold (sensitivity ≥ 90 %)", "seuil d'exclusion (sensibilité ≥ 90 %)"),
    "sp90_rule_in": ("rule_in", "rule-in threshold (specificity ≥ 90 %)", "seuil d'inclusion (spécificité ≥ 90 %)"),
}
SHORT = {"aki": ("AKI", "IRA"), "mace": ("MACE", "ÉCIM"),
         "hf": ("HF hospitalization", "hospitalisation pour IC")}
GROUPS = {"clinical": ("Clinical", "Clinique"), "ai": ("AI angiography", "Angiographie IA")}
RV_THRESHOLD = 0.5      # DeepRV-CLIP class_mapping.json: abnormal RV at probability >= 0.5


def _read_json(name: str) -> dict:
    return json.loads((HERE / "models" / name).read_text(encoding="utf-8"))


CONFIG = _read_json("ventricai.json")
FIELDS = _read_json("fields.json")["fields"]
FIELD_BY_ID = {f["id"]: f for f in FIELDS}
OPERATING = _read_json("operating_points.json")["models"]
STAGE = CONFIG["stage"]
MODEL_NAMES: list[str] = CONFIG["models"]
NAME = {"noai": "VENTRIC-AI clinical", "pre": "VENTRIC-AI angiogram"}[STAGE]


# Report languages: English by default (PACS-AI shows the model's HTML as is and cannot hide one language);
# PACS_AI_REPORT_LANGUAGES=en,fr adds the French line under each English one.
REPORT_FR = "fr" in os.environ.get("PACS_AI_REPORT_LANGUAGES", "en").lower().split(",")
NOT_SCORED_HTML = (f"<h1>{NAME}: not scored</h1><p>A value on the pre-inference page could not be used; the message "
                   "of the run says which." + (" / Une valeur de la page avant l'inférence n'a pas pu être utilisée."
                                               if REPORT_FR else "") + "</p>")


# GPU when the container has one (VentricAI scores on CPU; on the MHI test set the GPU differs from it by at most
# 0.0015 with no change of risk category). PACS_AI_DEVICE=cpu forces CPU.
DEVICE = os.environ.get("PACS_AI_DEVICE") or ("cuda" if torch.cuda.is_available() else "cpu")

FR_DISCLAIMER = ("<br><b>Usage en recherche seulement — non destiné à la prise de décision clinique.</b> Les probabilités "
                 "sont des sorties du modèle et non des risques étalonnés. Développé et testé à l'ICM seulement; aucune "
                 "validation externe à ce jour et aucune autorisation réglementaire.")


class InputError(ValueError):
    """A form value this model cannot take (not a number, not 0/1, outside the plausible range)."""


@dataclass(frozen=True)
class Outcome:
    model: str            # VentricAI model name, e.g. aki_noai
    outcome: str          # aki | mace | hf
    en: str
    fr: str
    inputs: tuple         # site columns in the fitted order
    thresholds: dict      # se90_rule_out, youden, sp90_rule_in
    rule: str             # the threshold the outcome is read at (models/operating_points.json)
    test: dict            # MHI test-set counts: n, events, below {n, events}, atOrAbove {n, events}

    @property
    def threshold(self) -> float:
        return self.thresholds[self.rule]


def outcomes() -> list[Outcome]:
    manifest = score.load_manifest(ARTIFACTS)
    out = []
    for name in MODEL_NAMES:
        o, stage = name.split("_")
        if stage != STAGE:
            raise ValueError(f"{name} is not a stage-{STAGE} model")
        label = CONFIG["outcomes"][o]
        point = OPERATING[name]
        if point["rule"] not in RULES:
            raise ValueError(f"{name}: unknown rule {point['rule']}")
        out.append(Outcome(name, o, label["en"], label["fr"], tuple(spec.inputs(name)),
                           dict(manifest["models"][name]["thresholds"]), point["rule"],
                           {k: point[k] for k in ("n", "events", "below", "atOrAbove")}))
    return out


def columns(field_id: str) -> list[str]:
    """The model columns (spec.FEATURES names) one form field fills: itself, or the `columns` it lists (an
    angiogram AI value feeds both the AKI and the MACE/HF version of that column)."""
    return FIELD_BY_ID[field_id].get("columns", [field_id])


def form_fields() -> list[str]:
    """The form fields the served models read, in models/fields.json order."""
    used = {c for name in MODEL_NAMES for c in spec.inputs(name)}
    return [f["id"] for f in FIELDS if set(columns(f["id"])) & used]


def supported_additional_metadata() -> list[dict]:
    """data/model_info.json supportedAdditionalMetadata, derived from models/fields.json. `name` is what older viewers
    show; `label`, `unit`, `group` and `options` let a viewer show the short label, group the fields and offer Yes/No."""
    out = []
    for f in FIELDS:
        if f["id"] not in form_fields():
            continue
        hint = f["unit"] or f.get("range") or ("1 = yes, 0 = no" if f.get("binary") else "")
        entry = {"id": f["id"], "name": f["en"] + (f" ({hint})" if hint else ""), "type": "number",
                 "required": bool(f.get("required", False)), "label": f["en"], "unit": f["unit"] or f.get("range", ""),
                 "group": f["group"], "groupLabel": GROUPS[f["group"]][0]}
        if f.get("binary"):
            entry["options"] = [{"value": 1, "label": "Yes"}, {"value": 0, "label": "No"}]
        out.append(entry)
    return out


# How a report names the segments JEPA flags but shows below its severe limit (`stenosis_possible`). Stored as aiInputs.wording
# when there is one; a result without it was stored by angiogram 1.2.2 or earlier and keeps "N possible".
WORDING = "flagged"
EMPTY_AI = {"values": {}, "sources": {}, "warnings": [], "counts": {}}
COUNT_LIMITS = {"stenosis_severe": len(spec.STENOSIS_SEGMENTS), "stenosis_possible": len(spec.STENOSIS_SEGMENTS),
                "calcif_segments_aki": 15, "calcif_segments_macehf": 13}


def model_values(values: dict[str, float], ai: Optional[dict] = None) -> dict[str, float]:
    """Values by model column: the form value, or, for a field left blank, the value computed from the
    upstream AI results (angiogram stage). A value typed on the form always wins."""
    derived = (ai or EMPTY_AI)["values"]
    out = {}
    for f in form_fields():
        for c in columns(f):
            v = values[f]
            out[c] = derived.get(c, math.nan) if math.isnan(v) else v
    return out


def upstream_inputs(metadata: Optional[dict]) -> dict:
    """The AI values computed from additionalMetadata.upstreamResults (set by api-pacs, angiogram only)."""
    if STAGE != "pre" or not isinstance(metadata, dict) or not metadata.get("upstreamResults"):
        return {"values": {}, "sources": {}, "warnings": [], "counts": {}}
    import upstream
    values, sources, warnings, counts = upstream.derive(metadata.get("upstreamResults"))
    used = {c for name in MODEL_NAMES for c in spec.inputs(name)}
    return {"values": {c: v for c, v in values.items() if c in used}, "sources": sources, "warnings": warnings,
            "counts": {k: v for k, v in counts.items() if k in COUNT_LIMITS},
            **({"wording": WORDING} if counts.get("stenosis_possible") else {})}


def field_source(field_id: str, ai: dict) -> Optional[str]:
    """The upstream role a form field's computed value comes from, if any."""
    if STAGE != "pre":
        return None
    import upstream
    for role, r in upstream.ROLES.items():
        if field_id in r["fields"] and role in ai["sources"]:
            return role
    return None


def parse_values(metadata: Optional[dict]) -> dict[str, float]:
    """The form values as floats (NaN when blank), checked against spec.FEATURES of every column the field
    fills (binary 0/1, SI range)."""
    metadata = metadata or {}
    values = {}
    for name in form_fields():
        raw = metadata.get(name)
        field = FIELD_BY_ID[name]
        if raw is None or (isinstance(raw, str) and raw.strip() == ""):
            if field.get("required"):
                raise InputError(f"{field['en']} is required")
            values[name] = math.nan
            continue
        if isinstance(raw, bool):
            raise InputError(f"{field['en']}: enter a number")
        try:
            value = float(raw.strip().replace(",", ".")) if isinstance(raw, str) else float(raw)
        except (TypeError, ValueError):
            raise InputError(f"{field['en']}: '{raw}' is not a number") from None
        if not math.isfinite(value):
            raise InputError(f"{field['en']}: '{raw}' is not a number")
        for column in columns(name):
            feature = spec.FEATURES[column]
            if feature.kind == "binary" and value not in (0.0, 1.0):
                raise InputError(f"{field['en']}: enter 1 (yes) or 0 (no)")
            lo, hi = feature.si_range
            if not lo <= value <= hi:
                unit = f" {field['unit']}" if field["unit"] else ""
                raise InputError(f"{field['en']}: {value:g}{unit} is outside the plausible range "
                                 f"{lo:g}–{hi:g}{unit}")
        values[name] = value
    return values


def category(probability: float, threshold: float) -> str:
    """Low risk below the outcome's threshold, at risk at or above it."""
    return "low" if probability < threshold else "at_risk"


def test_set(o: Outcome, cat: str) -> dict:
    """MHI held-out test-set counts for the patient's group: NPV below the threshold, PPV at or above it."""
    group = o.test["below" if cat == "low" else "atOrAbove"]
    rate = group["events"] / group["n"] if group["n"] else math.nan
    return {"n": o.test["n"], "events": o.test["events"], "prevalence": round(o.test["events"] / o.test["n"], 4),
            "group": "below" if cat == "low" else "atOrAbove", "groupN": group["n"], "groupEvents": group["events"],
            "predictiveValue": "NPV" if cat == "low" else "PPV",
            "value": round(1 - rate if cat == "low" else rate, 4)}


class CustomPredictionService(BasePredictionService):

    def load_model(self, config: Config):
        if CustomPredictionService.is_initialized:
            return
        from tabpfn.model_loading import load_fitted_tabpfn_model
        score.require_models(MODEL_NAMES, ARTIFACTS)   # sha256, columns and export check of every file
        manifest = score.load_manifest(ARTIFACTS)
        for name in MODEL_NAMES:
            CustomPredictionService.models[name] = load_fitted_tabpfn_model(
                ARTIFACTS / manifest["models"][name]["file"], device=DEVICE)
        CustomPredictionService._outcomes = outcomes()
        CustomPredictionService.is_initialized = True
        print(f"{NAME} loaded: {', '.join(MODEL_NAMES)} on {DEVICE}")

    def stop_model(self):
        for name in MODEL_NAMES:
            CustomPredictionService.models.pop(name, None)
        CustomPredictionService.is_initialized = False

    @classmethod
    def registry(cls) -> list[Outcome]:
        if not hasattr(cls, "_outcomes"):
            cls._outcomes = outcomes()
        return cls._outcomes

    # -- scoring -------------------------------------------------------------------

    def probabilities(self, values: dict[str, float], only: Optional[str] = None,
                      ai: Optional[dict] = None) -> dict[str, float]:
        """P(outcome) per model (or only the model `only`), unrounded, as score.score_model computes it: a raw
        float64 row in the fitted column order, NaN for missing, predict_proba on DEVICE."""
        preds, by_column = {}, model_values(values, ai)
        for o in self.registry():
            if only is not None and o.model != only:
                continue
            row = np.array([[by_column[c] for c in o.inputs]], dtype="float64")
            p = float(CustomPredictionService.models[o.model].predict_proba(row)[0, 1])
            if not math.isfinite(p):
                raise RuntimeError(f"{o.model}: non-finite prediction")
            preds[o.model] = p
        return preds

    def _score(self, values: dict[str, float], ai: Optional[dict] = None) -> dict[str, float]:
        return {k: round(v, DECIMALS) for k, v in self.probabilities(values, ai=ai).items()}

    # -- output --------------------------------------------------------------------

    @staticmethod
    def _shown(name: str, value: float, ai: dict, fr: bool = False) -> str:
        """A value as the report shows it: Yes/No for yes/no fields, RV dysfunction as Yes/No at DeepRV's threshold,
        the burdens with the number of segments JEPA called (when the value came from JEPA)."""
        f = FIELD_BY_ID[name]
        yes, no = ("Oui", "Non") if fr else ("Yes", "No")
        num = lambda v: f"{round(v, 4):g}"
        if f.get("binary"):
            return yes if value >= 0.5 else no
        if name == "ai_rv_abnormal_prob":
            return f"{yes if value >= RV_THRESHOLD else no} ({'probabilité' if fr else 'probability'} {num(value)})"
        counts = ai.get("counts", {})
        if name == "ai_stenosis_burden" and "stenosis_severe" in counts:
            sev, pos, of = counts["stenosis_severe"], counts.get("stenosis_possible", 0), len(spec.STENOSIS_SEGMENTS)
            if pos and ai.get("wording") == WORDING:
                s = "s" if pos > 1 else ""
                if fr:
                    return (f"{of} segments : {sev} sévère{'s' if sev > 1 else ''}, {pos} lésion{s} signalée{s} par le modèle, "
                            f"à vérifier ; somme {num(value)}")
                return f"{of} segments: {sev} severe, {pos} flagged by the model (to verify); sum {num(value)}"
            if fr:
                return f"{sev} sévère(s)" + (f", {pos} possible(s)" if pos else "") + f" sur {of} segments, somme {num(value)}"
            return f"{sev} severe" + (f", {pos} possible" if pos else "") + f" of {of} segments, sum {num(value)}"
        if name == "ai_stenosis_burden":
            return f"{'somme' if fr else 'sum'} {num(value)}"
        unit = f["unit"]
        return num(value) + (f" {unit}" if unit else "")

    @classmethod
    def _value_text(cls, name: str, value: float, ai: Optional[dict] = None, fr: bool = False) -> str:
        ai = ai or EMPTY_AI
        role = field_source(name, ai)
        if not math.isnan(value):
            return cls._shown(name, value, EMPTY_AI, fr) + ((" (saisi dans le formulaire)" if fr else " (entered on the form)")
                                                           if role else "")
        derived = [ai["values"].get(c, math.nan) for c in columns(name)]
        if role is None or all(math.isnan(v) for v in derived):
            return "manquant" if fr else "missing"
        import upstream
        src = ai["sources"][role]
        text = cls.derived_text(name, ai, fr)
        when = (src.get("completedAt") or "")[:10]
        return f"{text} · {upstream.ROLES[role]['label']} {src.get('modelVersion') or ''}".rstrip() + (f", {when}" if when else "")

    @classmethod
    def derived_text(cls, name: str, ai: dict, fr: bool = False) -> Optional[str]:
        """The value computed from the upstream results for a form field, as shown (None when there is none)."""
        derived = [ai["values"].get(c, math.nan) for c in columns(name)]
        if all(math.isnan(v) for v in derived):
            return None
        if name == "ai_calcif_burden":
            return cls._calcif_text(derived, ai.get("counts", {}), fr)
        if len(set(round(v, 6) for v in derived)) == 1:
            return cls._shown(name, derived[0], ai, fr)
        return " / ".join(f"{cls._shown(name, v, ai, fr)} ({'AKI' if c.endswith('_aki') else 'MACE/HF'})"
                          for c, v in zip(columns(name), derived) if not math.isnan(v))

    @staticmethod
    def _calcif_text(derived: list[float], counts: dict, fr: bool) -> str:
        """Calcification: the segments JEPA called calcified, and the sum of probabilities of each model version
        (AKI reads 15 segments, MACE/HF 13)."""
        num = lambda v: "–" if math.isnan(v) else f"{round(v, 4):g}"
        sums = (f"{'somme' if fr else 'sum'} {num(derived[0])}" if len(set(round(v, 6) for v in derived)) == 1 else
                f"{'somme' if fr else 'sum'} {num(derived[0])} (AKI) / {num(derived[1])} (MACE/HF)")
        n_aki, n_mh = counts.get("calcif_segments_aki"), counts.get("calcif_segments_macehf")
        if n_aki is None and n_mh is None:
            return sums
        n = max(v for v in (n_aki, n_mh) if v is not None)
        return f"{n} segment(s) calcifié(s), {sums}" if fr else f"{n} segment{'s' if n != 1 else ''} calcified, {sums}"

    def _missing(self, values: dict[str, float], ai: Optional[dict] = None) -> list[str]:
        by_column = model_values(values, ai)
        return [n for n in form_fields() if all(math.isnan(by_column[c]) for c in columns(n))]

    def _entry(self, o: Outcome, preds: dict[str, float], values: dict[str, float], ai: Optional[dict] = None) -> dict:
        p = preds[o.model]
        by_column = model_values(values, ai)
        c = category(p, o.threshold)
        return {
            "id": o.model,
            "outcome": o.outcome,
            "label": o.en,
            "probability": p,
            "category": c,
            "rule": RULES[o.rule][0],
            "threshold": round(o.threshold, 6),
            "thresholds": {k: round(v, 6) for k, v in o.thresholds.items()},
            "testSet": test_set(o, c),
            "missingInputs": [f for f in form_fields()
                              if any(c in o.inputs and math.isnan(by_column[c]) for c in columns(f))],
        }

    @staticmethod
    def _pv(o: Outcome, p: float) -> str:
        t = test_set(o, category(p, o.threshold))
        return f"{t['predictiveValue']} {t['value']:.1%}"

    def _diagnosis(self, preds: dict[str, float]) -> str:
        parts = [f"{SHORT[o.outcome][0]} {CATEGORIES[category(preds[o.model], o.threshold)][0].lower()} "
                 f"({self._pv(o, preds[o.model])})" for o in self.registry()]
        return f"{NAME}: " + "; ".join(parts) + " | research use only, not a clinical decision tool"

    def _recommendations(self, preds: dict[str, float], values: dict[str, float], ai: Optional[dict] = None) -> dict:
        by_cat = {k: [o for o in self.registry() if category(preds[o.model], o.threshold) == k] for k in CATEGORIES}
        missing = self._missing(values, ai)
        en, fr = [], []
        for k, (label_en, label_fr) in CATEGORIES.items():
            if by_cat[k]:
                en.append(f"{label_en}: " + ", ".join(SHORT[o.outcome][0] for o in by_cat[k]) + ".")
                fr.append(f"{label_fr} : " + ", ".join(SHORT[o.outcome][1] for o in by_cat[k]) + ".")
        if missing:
            en.append("Not entered (scored as missing): " + ", ".join(FIELD_BY_ID[m]["en"] for m in missing) + ".")
            fr.append("Non saisi (traité comme manquant) : " + ", ".join(FIELD_BY_ID[m]["fr"] for m in missing) + ".")
        en.append("Research use only: do not change management on the basis of these outputs.")
        fr.append("Usage en recherche seulement : ne pas modifier la prise en charge sur la base de ces résultats.")
        return {"en": " ".join(en), "fr": " ".join(fr), "presentable": True}

    def _json_result(self, preds: dict[str, float], values: dict[str, float], ai: Optional[dict] = None) -> dict:
        ai = ai or EMPTY_AI
        result = {
            "diagnosis": self._diagnosis(preds),
            "predictions": {
                "stage": STAGE,
                "outcomes": [self._entry(o, preds, values, ai) for o in self.registry()],
                "inputs": {n: (None if math.isnan(values[n]) else values[n]) for n in form_fields()},
                "notes": "One threshold per outcome, as in the VENTRIC-AI manuscript: AKI at the rule-out threshold "
                         "(sensitivity >= 90 %), MACE and HF hospitalization at the rule-in threshold (specificity "
                         ">= 90 %), set on MHI development out-of-fold predictions. Below it: low risk; at or above "
                         "it: at risk. testSet gives the MHI held-out test set: patients in the same group, how many "
                         "had the outcome, NPV (low risk) or PPV (at risk), and the overall rate. Probabilities are "
                         "TabPFN model outputs (VentricAI V11), not calibrated risks; the report does not show them.",
            },
            "modelRecommendations": self._recommendations(preds, values, ai),
        }
        if STAGE == "pre":
            result["predictions"]["aiInputs"] = {
                "values": {c: (None if math.isnan(v) else round(v, 6)) for c, v in sorted(ai["values"].items())},
                "sources": {r: dict(sorted(v.items())) for r, v in sorted(ai["sources"].items())},
                "warnings": list(ai["warnings"]),
                "counts": dict(sorted(ai.get("counts", {}).items())),
                **({"wording": WORDING} if ai.get("wording") else {}),
            }
        return result

    @staticmethod
    def _escape(text) -> str:
        return (str(text).replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;")
                .replace('"', "&quot;"))

    def _render_html(self, preds: dict[str, float], values: dict[str, float], ai: Optional[dict] = None) -> str:
        ai = ai or EMPTY_AI
        e = self._escape

        def fr(text, tag="div", cls="fr"):  # the French line, only when French is on
            return f"<{tag} class='{cls}'>{e(text)}</{tag}>" if REPORT_FR else ""

        def both(en, fr_text):  # "English / Français" in headings
            return e(en) + (f" / {e(fr_text)}" if REPORT_FR else "")
        colour = {"low": ("#1e7b34", "#e8f5ec"), "at_risk": ("#b42318", "#fdecea")}
        rows = []
        for o in self.registry():
            c = category(preds[o.model], o.threshold)
            t = test_set(o, c)
            noun_en, noun_fr = SHORT[o.outcome]
            if c == "low":
                had_en = f"{t['groupN'] - t['groupEvents']:,} of {t['groupN']:,} patients below the threshold had no {noun_en}"
                had_fr = (f"{t['groupN'] - t['groupEvents']} patients sur {t['groupN']} sous le seuil n'ont pas eu "
                          f"d'événement ({noun_fr})")
            else:
                had_en = f"{t['groupEvents']:,} of {t['groupN']:,} patients at or above the threshold had {noun_en}"
                had_fr = f"{t['groupEvents']} patients sur {t['groupN']} au-dessus du seuil ont eu l'événement ({noun_fr})"
            fg, bg = colour[c]
            rows.append(
                f"<tr><td>{e(o.en)}{fr(o.fr)}</td>"
                f"<td><span class='badge' style='color:{fg};background:{bg}'>{both(*CATEGORIES[c])}</span></td>"
                f"<td><b>{t['predictiveValue']} {t['value']:.1%}</b><div class='small'>{e(had_en)}</div>{fr(had_fr)}</td>"
                f"<td class='num'>{t['prevalence']:.1%}<div class='small'>{t['events']:,} / {t['n']:,}</div></td></tr>")
        groups = []
        for g, (g_en, g_fr) in GROUPS.items():
            names = [n for n in form_fields() if FIELD_BY_ID[n]["group"] == g]
            if not names:
                continue
            body = "".join(
                f"<tr><td>{e(FIELD_BY_ID[n]['en'])}{fr(FIELD_BY_ID[n]['fr'])}</td>"
                f"<td class='num'>{e(self._value_text(n, values[n], ai))}"
                f"{fr(self._value_text(n, values[n], ai, fr=True))}</td></tr>" for n in names)
            if g == "ai" and ai["warnings"]:
                body += ("<tr><td colspan='2' class='small' style='color:#a35b00'>AI inputs: "
                         + e("; ".join(ai["warnings"])) + "</td></tr>")
            if g == "ai":
                body += ("<tr><td colspan='2' class='small'>Computed from this study's stored CathEF-CLIP, DeepRV-CLIP "
                         "and DeepCORO-JEPA runs unless entered on the form; the model reads the continuous values "
                         "(probabilities and sums). RV dysfunction: yes at a DeepRV probability of 0.5 or more. "
                         "Calcification, occlusion and thrombus come from DeepCORO-JEPA, not from the DeepCORO model "
                         "VENTRIC-AI was trained with.</td></tr>")
            groups.append(f"<h3>{both(g_en, g_fr)}</h3><table>{body}</table>")
        rec = self._recommendations(preds, values, ai)
        subtitle = {"noai": ("Before the procedure: clinical values only", "Avant l'intervention : valeurs cliniques seulement"),
                    "pre": ("Start of the procedure: clinical values and AI reading of the diagnostic angiogram",
                            "Début de l'intervention : valeurs cliniques et lecture IA de l'angiographie diagnostique")}[STAGE]
        thresholds = "; ".join(f"{SHORT[o.outcome][0]}: {RULES[o.rule][1]}, {o.threshold:.1%}" for o in self.registry())
        n_test = max(o.test["n"] for o in self.registry())
        return f"""<!DOCTYPE html><html><head><meta charset="utf-8"><style>
body{{font-family:Arial,Helvetica,sans-serif;background:#f6f7f9;color:#1f2933;margin:0;padding:24px}}
.card{{background:#fff;border-radius:10px;max-width:940px;margin:auto;padding:24px 28px;box-shadow:0 1px 3px rgba(0,0,0,.08)}}
h1{{font-size:22px;margin:0 0 4px}} h2{{font-size:16px;margin:22px 0 8px}} h3{{font-size:14px;margin:16px 0 6px;color:#3e4c59}}
.sub{{color:#52606d;font-size:14px}}
table{{width:100%;border-collapse:collapse;font-size:14px}} th,td{{text-align:left;padding:8px;border-bottom:1px solid #e4e7eb;vertical-align:top}}
th{{background:#f5f7fa}} .num{{font-variant-numeric:tabular-nums}} .fr{{color:#7b8794;font-size:12px}}
.small{{color:#52606d;font-size:12px;margin-top:2px}}
.badge{{display:inline-block;white-space:nowrap;border-radius:999px;padding:3px 10px;font-weight:700;font-size:13px}}
.box{{border-left:4px solid #e08a00;background:#fff6e8;padding:12px 16px;margin-top:18px;font-size:13px}}
.rec{{border-left:4px solid #2f80ed;background:#eaf2fd;padding:12px 16px;margin-top:18px;font-size:13px}}
</style></head><body><div class="card">
<h1>{e(NAME)}</h1><div class="sub">{e(subtitle[0])}</div>{fr(subtitle[1], cls="sub fr")}
<h2>{both("Risk", "Risque")}</h2>
<table><tr><th>{both("Outcome", "Issue")}</th><th>{both("Result", "Résultat")}</th><th>In the MHI test set, patients with this result{fr("Dans l'ensemble de test de l'ICM, patients avec ce résultat")}</th><th>{both("Overall rate", "Taux global")}</th></tr>{''.join(rows)}</table>
<div class="rec"><p>{e(rec['en'])}</p>{fr(rec['fr'], tag="p", cls="")}</div>
<h2>{both("Values used", "Valeurs utilisées")}</h2>{''.join(groups)}
<div class="box"><b>Research use only — not for clinical decision-making.</b> Each outcome is read at one threshold,
as in the VENTRIC-AI manuscript ({e(thresholds)}), set on MHI development data. Low risk: below the threshold; at
risk: at or above it. NPV, PPV and overall rates come from the MHI held-out test set (up to {n_test:,} procedures).
MACE = death, myocardial infarction or stroke within 1 year. Developed and tested at the Montreal Heart Institute
only; no external validation yet and no regulatory clearance.
{FR_DISCLAIMER if REPORT_FR else ""}</div>
</div></body></html>"""

    # -- stored result -------------------------------------------------------------

    @classmethod
    def report_html(cls, result) -> str:
        """The HTML report of a stored JSON-mode result. The result is regenerated from its stored probabilities
        and inputs and must equal the stored one (ResultError otherwise); nothing stored is copied into the page.
        A result stored by an earlier version (three categories, report_v1) is checked against what that version
        wrote and drawn as this version's report."""
        result = unwrap(result)
        service = cls()
        predictions = result["predictions"]
        if not predictions:
            # an input-error answer: its message is not copied into the page
            return NOT_SCORED_HTML
        stored_inputs = member(predictions, "inputs", "predictions")
        values = {}
        for n in form_fields():
            v = member(stored_inputs, n, "predictions.inputs")
            lo = max(spec.FEATURES[c].si_range[0] for c in columns(n))
            hi = min(spec.FEATURES[c].si_range[1] for c in columns(n))
            values[n] = math.nan if v is None else number(v, f"predictions.inputs.{n}", lo, hi, 10)
        entries = member(predictions, "outcomes", "predictions")
        registry = service.registry()
        if not isinstance(entries, list) or len(entries) != len(registry):
            fail("predictions.outcomes", f"must list the {len(registry)} outcomes of this model")
        preds = {}
        for k, (entry, o) in enumerate(zip(entries, registry)):
            if member(entry, "id", f"predictions.outcomes[{k}]") != o.model:
                fail(f"predictions.outcomes[{k}].id", "is not the model this container writes there")
            preds[o.model] = number(member(entry, "probability", f"predictions.outcomes[{k}]"),
                                    f"predictions.outcomes[{k}].probability", 0.0, 1.0, DECIMALS)
        ai = {"values": {}, "sources": {}, "warnings": [], "counts": {}}
        if STAGE == "pre":
            import upstream
            stored_ai = member(predictions, "aiInputs", "predictions")
            stored_values = member(stored_ai, "values", "predictions.aiInputs")
            used = {c for name in MODEL_NAMES for c in spec.inputs(name)}
            if not isinstance(stored_values, dict):
                fail("predictions.aiInputs.values", "must be an object")
            for c, v in stored_values.items():
                if c not in used:
                    fail(f"predictions.aiInputs.values.{c}", "is not an input of this model")
                lo, hi = spec.FEATURES[c].si_range
                ai["values"][c] = math.nan if v is None else number(v, f"predictions.aiInputs.values.{c}", lo, hi, 10)
            stored_sources = member(stored_ai, "sources", "predictions.aiInputs")
            if not isinstance(stored_sources, dict):
                fail("predictions.aiInputs.sources", "must be an object")
            for r, src in stored_sources.items():
                if r not in upstream.ROLES or not isinstance(src, dict):
                    fail(f"predictions.aiInputs.sources.{r}", "is not an upstream input of this model")
                ai["sources"][r] = {k: (None if src.get(k) is None else str(src.get(k)))
                                    for k in ("modelId", "modelVersion", "jobId", "completedAt")}
            warnings = member(stored_ai, "warnings", "predictions.aiInputs")
            if not isinstance(warnings, list) or not all(isinstance(w, str) for w in warnings):
                fail("predictions.aiInputs.warnings", "must be a list of text")
            ai["warnings"] = warnings
            counts = stored_ai.get("counts", {}) if isinstance(stored_ai, dict) else {}
            if not isinstance(counts, dict):
                fail("predictions.aiInputs.counts", "must be an object")
            for k, v in counts.items():
                if k not in COUNT_LIMITS:
                    fail(f"predictions.aiInputs.counts.{k}", "is not a count this model writes")
                ai["counts"][k] = int(number(v, f"predictions.aiInputs.counts.{k}", 0, COUNT_LIMITS[k], 0))
            if "wording" in stored_ai:
                if stored_ai["wording"] != WORDING or not ai["counts"].get("stenosis_possible"):
                    fail("predictions.aiInputs.wording", "is not what this model writes")
                ai["wording"] = WORDING
        regenerated = JsonPredictionResponse(**service._json_result(preds, values, ai)).model_dump()
        where = difference(regenerated, result)
        if where is not None:
            import report_v1
            earlier = JsonPredictionResponse(**report_v1.json_result(sys.modules[__name__], registry, preds, values,
                                                                     ai)).model_dump()
            if ai["counts"] or difference(earlier, result) is not None:
                fail(where, "is not what this model writes for these predictions")
        return service._render_html(preds, values, ai)

    # -- handlers ------------------------------------------------------------------

    @staticmethod
    def _input_error(error: InputError) -> dict:
        return {
            "diagnosis": f"{NAME}: not scored, {error}",
            "predictions": {},
            "modelRecommendations": {
                "en": f"Not scored: {error}. Correct the value on the pre-inference page and run the model again.",
                "fr": f"Non calculé : {error}. Corrigez la valeur dans la page avant l'inférence et relancez le modèle.",
                "presentable": False,
            },
        }

    def _run(self, request: PredictRequest):
        values = parse_values(request.additionalMetadata)
        ai = upstream_inputs(request.additionalMetadata)
        return self._score(values, ai), values, ai

    async def _handle_json_output(self, request: PredictRequest):
        try:
            preds, values, ai = self._run(request)
        except InputError as error:
            return self._input_error(error)
        return self._json_result(preds, values, ai)

    async def _handle_html_output(self, request: PredictRequest):
        try:
            preds, values, ai = self._run(request)
            html = self._render_html(preds, values, ai)
        except InputError as error:
            html = f"<h1>{self._escape(self._input_error(error)['diagnosis'])}</h1>"
        return {"htmlBase64": base64.b64encode(html.encode("utf-8")).decode("utf-8")}
