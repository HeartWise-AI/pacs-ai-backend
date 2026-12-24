import base64
import json
import math
import os
import re
import tempfile
import uuid
from io import BytesIO
from typing import NamedTuple, Optional

import cv2 as cv
import numpy as np
import pydicom
from pydicom.filereader import _read_file_meta_info, read_preamble
from pydicom.uid import DeflatedExplicitVRLittleEndian
import torch
from models.multi_instance_linear_probing import MultiInstanceLinearProbing
from models.video_encoder import VideoEncoder
from report_input import (
    NO_VIDEO_HTML,
    NO_VIDEO_HTML_FR,
    NO_VIDEO_RESULT,
    boolean,
    difference,
    fail,
    member,
    nudged,
    number,
    unwrap,
)
from torchvision.transforms import v2
from utils.genericLogic import BasePredictionService
from utils.dicom_pixels import decode_pixel_array, to_display_uint8
from utils.http_utils import Config, PredictRequest
from utils.http_utils import JsonPredictionResponse


SERIES_TIME_TAG = (0x0008, 0x0031)
MODEL_DIRECTORY = os.path.join(os.path.dirname(os.path.abspath(__file__)), "models")


def _read_dicom(data: bytes) -> pydicom.Dataset:
    """Read a Part 10 instance, refusing a deflated dataset.

    dcmread inflates a deflated dataset in full, with no size limit, before anything can be checked.
    """
    fp = BytesIO(data)
    read_preamble(fp, False)
    if _read_file_meta_info(fp).get("TransferSyntaxUID") == DeflatedExplicitVRLittleEndian:
        raise ValueError("Deflated Explicit VR Little Endian datasets are not accepted")
    fp.seek(0)
    return pydicom.dcmread(fp)


class VideoMILWrapper(torch.nn.Module):
    def __init__(self, video_encoder, mil_model, num_videos: int):
        super().__init__()
        self.video_encoder = video_encoder
        self.mil_model = mil_model
        self.num_videos: int = num_videos

    def forward(
        self,
        x: torch.Tensor,
        video_mask: torch.Tensor | None = None,
    ) -> dict[str, torch.Tensor]:
        embeddings: torch.Tensor = self.video_encoder(x)

        if embeddings.ndim == 2:
            embeddings = embeddings.unsqueeze(1)
        elif embeddings.ndim == 3 and embeddings.shape[1] > self.num_videos:
            B, NL, D = embeddings.shape
            if NL % self.num_videos != 0:
                raise ValueError(
                    f"Number of tokens (NL={NL}) is not divisible by the "
                    f"expected num_videos={self.num_videos}."
                )
            L = NL // self.num_videos
            embeddings = embeddings.view(B, self.num_videos, L, D)

        if embeddings.ndim == 4:
            B, N, _, _ = embeddings.shape
        else:
            B, N, _ = embeddings.shape

        # Mask out zero-padded video slots so their constant encoder embedding
        # can't pollute the attention/CLS pooling and collapse predictions. Only
        # apply the caller mask when it lines up with the actual instance count N;
        # encoder modes that collapse N (e.g. aggregated study features) fall back
        # to the MIL model's all-valid default (mask=None).
        attention_mask = None
        if video_mask is not None and video_mask.shape[-1] == N:
            attention_mask = video_mask.to(device=embeddings.device, dtype=torch.bool)
        return self.mil_model(embeddings, mask=attention_mask)


def french_text(text: str) -> str:
    """A French sentence of this model as the report prints it: the category in French, decimal comma, space before %.
    The stored JSON text is not changed (a stored result is recognised by it)."""
    for band_en, band_fr in (("(Zero)", "(nul)"), ("Low (", "faible ("), ("Intermediate (", "intermédiaire ("), ("High (>=", "élevé (≥")):
        text = text.replace(band_en, band_fr)
    text = re.sub(r"(\d)\.(\d)", r"\1,\2", text)
    return re.sub(r"(\d)%", "\\1\u00a0%", text)


class Scores(NamedTuple):
    """The numbers a report shows, and those its calls are made on."""
    total: float      # one decimal
    left: float       # one decimal
    right: float      # one decimal
    category: float   # gives the category: the total shown (unrounded up to 6.0.6)
    unrounded: float  # the total before rounding
    screening: float  # compared with the screening threshold, unrounded


def rounded_sum(left: float, right: float) -> tuple[float, float, float]:
    """left + right, left and right, to one decimal, so that the three printed numbers add up.

    The sum is rounded once, from the unrounded values. When the two rounded territories miss it by 0.1, the one whose
    rounding lost the most in that direction moves by 0.1 (largest remainder)."""
    total, a, b = round(left + right, 1), round(left, 1), round(right, 1)
    gap = round(total - a - b, 1)
    if gap:
        if (left - a) * gap >= (right - b) * gap:
            a = round(a + gap, 1)
        else:
            b = round(b + gap, 1)
    return total, a, b


class CustomPredictionService(BasePredictionService):
    DEFAULT_DATASET_MEAN = [110.4954833984375, 110.4954833984375, 110.4954833984375]
    DEFAULT_DATASET_STD = [37.805782318115234, 37.805782318115234, 37.805782318115234]

    def load_model(self, config: Config):
        if CustomPredictionService.is_initialized:
            return

        class_mapping_path = os.path.join("models", "class_mapping.json")
        with open(class_mapping_path) as fp:
            CustomPredictionService._class_mapping = json.load(fp)

        with open(os.path.join("models", "config.json")) as fp:
            CustomPredictionService.model_config = json.load(fp)

        video_encoder = VideoEncoder(**CustomPredictionService.model_config["VideoEncoder"])

        head_structure = {
            head: value["head_dim"]
            for head, value in CustomPredictionService._class_mapping.items()
        }
        mil_config = {
            key: value
            for key, value in CustomPredictionService.model_config["MultiInstanceLinearProbing"].items()
            if not key.startswith("_")
        }
        mil_model = MultiInstanceLinearProbing(
            **mil_config,
            head_structure=head_structure,
        )

        CustomPredictionService.models["video_mil_wrapper"] = VideoMILWrapper(
            video_encoder,
            mil_model,
            num_videos=CustomPredictionService.model_config["VideoMILWrapper"]["num_videos"],
        )

        checkpoint_name = CustomPredictionService.model_config["ModelStateDict"]["model_path"]
        state_dict = torch.load(
            os.path.join("models", checkpoint_name),
            map_location=torch.device("cpu"),
            weights_only=True,
        )["linear_probing"]
        state_dict = {k.replace("module.", ""): v for k, v in state_dict.items()}

        CustomPredictionService.models["video_mil_wrapper"].load_state_dict(state_dict)
        CustomPredictionService.models["video_mil_wrapper"].eval()
        CustomPredictionService.models["video_mil_wrapper"].to(
            "cuda" if torch.cuda.is_available() else "cpu"
        )
        CustomPredictionService.is_initialized = True
        print(f"DeepCORO-SYNTAX loaded. CUDA: {torch.cuda.is_available()}")

    # -- post-processing -------------------------------------------------

    def _postprocess(self, outputs: dict[str, torch.Tensor]) -> dict[str, object]:
        """Return every head. Three are continuous scores, three are severity logits.

        The continuous heads are clamped at zero because a SYNTAX score cannot be
        negative, but the raw regressor is unconstrained and places uncertain
        disease-free studies slightly below zero.
        """
        result: dict[str, object] = {}
        for key, value in outputs.items():
            v = value.detach().float().squeeze()
            if v.ndim == 0:                                   # regression head
                result[key] = float(torch.clamp(v, min=0.0))
            else:                                             # severity logits
                probs = torch.softmax(v, dim=-1)
                result[key] = [float(p) for p in probs]
                result[f"{key}_argmax"] = int(torch.argmax(probs).item())
        return result

    # -- clinical formatting --------------------------------------------

    @staticmethod
    def _band(score: float) -> tuple[int, str]:
        """Severity band from the continuous score, on the bands the model reports."""
        if score < 0.5:
            return 0, "Zero"
        if score < 23.0:
            return 1, "Low (1-22)"
        if score < 33.0:
            return 2, "Intermediate (23-32)"
        return 3, "High (>=33)"

    @staticmethod
    def _scores(preds: dict[str, object], own_total: bool = False) -> Scores:
        """The total is left + right. The network also predicts a total of its own (head `syntax`), which is not the sum
        of the two territories: up to 6.0.6 it was the total shown, and `own_total` gives the numbers of those versions.

        The category is read from the total as it is shown, to one decimal: a sum of 22.96 is 23.0 and intermediate. Up to
        6.0.6 it was read from the unrounded total, and 23.0 could be low.

        The screening threshold was selected on the network's own total. That total still counts for it, and so does the
        unrounded sum, so that a score of 23 or more is never "below the threshold for a score of 23 or more".

        A head that is missing or not finite raises ValueError: the prediction fails. Counted as 0, a missing side would
        make the total that of the other side alone, and NaN would be in the highest category."""
        if own_total:
            own, left, right = (float(preds.get(head, 0.0)) for head in CustomPredictionService.SCORE_HEADS)
            return Scores(round(own, 1), round(left, 1), round(right, 1), own, own, own)
        for head in CustomPredictionService.SCORE_HEADS:
            if preds.get(head) is None or not math.isfinite(preds[head]):
                raise ValueError(f"The network gave no usable {head} score")
        own, left, right = (float(preds[head]) for head in CustomPredictionService.SCORE_HEADS)
        total, shown_left, shown_right = rounded_sum(left, right)
        return Scores(total, shown_left, shown_right, total, left + right, max(left + right, own))

    def _format_predictions(self, preds: dict[str, object], own_total: bool = False) -> dict[str, object]:
        cm = CustomPredictionService._class_mapping
        threshold = cm["syntax_category"]["threshold_binary_ge23"]
        labels = cm["syntax_category"]["labels"]

        scores = self._scores(preds, own_total)
        band_idx, band_label = self._band(scores.category)
        cat_probs = preds.get("syntax_category") or []
        head_idx = preds.get("syntax_category_argmax")

        formatted = {
            "syntax": {"value": scores.total, "unit": "points",
                       "band": band_label, "bandIndex": band_idx},
            "territory": {
                "left": scores.left,
                "right": scores.right,
                "unit": "points",
            },
            "severityHead": {
                "class": labels[head_idx] if head_idx is not None else None,
                "probabilities": {labels[i]: round(float(p), 3)
                                  for i, p in enumerate(cat_probs)} if cat_probs else {},
            },
            "intermediateToHigh": {
                # the operating threshold was selected once, on the network's own total and on
                # the validation partition; it is not tuned on test data
                "positive": bool(scores.screening >= threshold),
                "threshold": threshold,
                "note": "Rule-out use. High NPV at modest PPV; a positive result is not confirmatory.",
            },
        }
        if not own_total:
            formatted["totalSource"] = {
                "method": "left + right",
                "note": self.TOTAL_NOTE,
                # what the network gave, unrounded: a stored result is drawn again from these numbers
                "modelHeads": {head: float(preds[head]) for head in self.SCORE_HEADS},
            }
        return formatted

    SCORE_HEADS = ("syntax", "syntax_left", "syntax_right")
    TOTAL_NOTE = ("The total and its category are the sum of the two territory scores. modelHeads.syntax is the total "
                  "the network predicts separately: it counts only for the screening threshold, and is shown only when it "
                  "alone reaches it. The sum has not been evaluated against the reference score.")
    NOT_EVALUATED_EN = "This sum has not been evaluated against the reference score."
    NOT_EVALUATED_FR = "Cette somme n'a pas été évaluée par rapport au score de référence."
    # The network gives both scores whatever was sent, and nothing in the request says which arteries were filmed.
    BOTH_SIDES_EN = ("The model does not check that both coronary arteries were filmed. If one was not, its score is not "
                     "based on images of it, and the total is not reliable.")
    BOTH_SIDES_FR = ("Le modèle ne vérifie pas que les deux artères coronaires ont été filmées. Si l'une ne l'a pas été, "
                     "son score ne repose pas sur ses images et le total n'est pas fiable.")

    @staticmethod
    def _screening_sentence(scores: Scores, lang: str | None = None) -> str:
        """The screening call of a result since 6.0.7, with the reason whenever the total shown does not give it: the
        threshold is below 23, the network's separate total may reach it alone, and 17.0 may be 16.96 before rounding."""
        threshold = CustomPredictionService._class_mapping["syntax_category"]["threshold_binary_ge23"]
        positive = scores.screening >= threshold
        en, fr = f"cut-off {threshold:.2f}", f"seuil : {threshold:.2f}"
        if positive and scores.unrounded < threshold:
            en = f"model's separate total {scores.screening:.1f}, {en}"
            fr = f"total distinct du modèle : {scores.screening:.1f} ; {fr}"
        elif positive and scores.total < 23.0:
            en, fr = f"{en}, set below 23 on the validation set", f"{fr}, fixé sous 23 sur l'ensemble de validation"
        elif not positive and scores.total >= threshold:
            exact = math.floor(scores.unrounded * 100) / 100  # not rounded up to the threshold
            en, fr = f"sum before rounding {exact:.2f}, {en}", f"somme avant arrondi : {exact:.2f} ; {fr}"
        if lang == "fr":
            return french_text(f"Dépistage d'un score de 23 ou plus : {'positif' if positive else 'négatif'} ({fr})")
        return f"Screening for a score of 23 or more: {'positive' if positive else 'negative'} ({en})"

    def _diagnosis_text(self, preds: dict[str, object], own_total: bool = False) -> str:
        scores = self._scores(preds, own_total)
        _, band = self._band(scores.category)
        head = f"DeepCORO-SYNTAX: modified SYNTAX = {scores.total} points ({band}) | "
        if own_total:
            return f"{head}left {scores.left}, right {scores.right}"
        return f"{head}total = left {scores.left} + right {scores.right} | {self._screening_sentence(scores)}"

    # The categories of _band, as the summary paragraph words them.
    CATEGORY_EN = ("zero", "low", "intermediate", "high")
    CATEGORY_FR = ("zéro", "faible", "intermédiaire", "élevée")

    def _recommendations(self, preds: dict[str, object], own_total: bool = False) -> dict[str, object]:
        """The paragraph under the badge: the category of the score, then how to use the estimate."""
        scores = self._scores(preds, own_total)
        threshold = CustomPredictionService._class_mapping["syntax_category"]["threshold_binary_ge23"]
        band_idx, band = self._band(scores.category)
        # The viewer cuts a paragraph after 400 characters without tags.
        title_en, title_fr = (
            ("Estimated modified SYNTAX", "Score SYNTAX modifié estimé à") if own_total else
            ("Estimated modified SYNTAX = left + right =", "SYNTAX modifié = gauche + droite ="))
        head_en = (f"<strong>{title_en} {scores.total:.1f} points ({band}).</strong> "
                   f"In the {self.CATEGORY_EN[band_idx]} category. ")
        head_fr = (f"<strong>{title_fr} {scores.total:.1f} points ({band}).</strong> "
                   f"Dans la catégorie {self.CATEGORY_FR[band_idx]}. ")

        if not own_total:
            head_en += f"{self._screening_sentence(scores)}. "
            head_fr += f"{self._screening_sentence(scores, 'fr')}. "
            if scores.screening >= threshold:
                return {
                    "en": (
                        f"{head_en}Confirm the score against the images before any decision, and refer to the Heart Team "
                        "if confirmed. Triage aid: modest positive predictive value, biased downward in occlusive and "
                        "multivessel disease."
                    ),
                    "fr": (
                        f"{head_fr}Confirmer sur les images avant toute décision ; si confirmé, référer à "
                        "l'équipe cardiaque. Aide au triage : valeur prédictive positive modeste, score sous-estimé si "
                        "maladie occlusive ou pluritronculaire."
                    ),
                }
            return {
                "en": (
                    f"{head_en}The model's value here is rule-out: negative predictive value was 0.99 and 0.97 in the "
                    "two held-out cohorts. Confirm against the images; the score is biased downward, so a borderline "
                    "result deserves a closer look."
                ),
                "fr": (
                    f"{head_fr}L'utilité du modèle ici est l'exclusion : valeur prédictive négative de 0,99 et 0,97 dans "
                    "les deux cohortes de test. Confirmer sur les images ; score sous-estimé : un résultat limite mérite "
                    "un examen attentif."
                ),
            }
        # Up to 6.0.6: a stored result is recognised by this exact text.
        if scores.screening >= threshold:
            return {
                "en": (
                    f"{head_en}Confirm the score against the images before it informs any decision, and refer to "
                    "the Heart Team for PCI-versus-CABG discussion if confirmed. This estimate is a triage aid: its "
                    "positive predictive value is modest, and it is biased downward in occlusive and multivessel "
                    "disease."
                ),
                "fr": (
                    f"{head_fr}Confirmer le score sur les images avant toute décision et référer à l'équipe "
                    "cardiaque pour la discussion ICP-versus-PAC si confirmé. Cette estimation est une aide au "
                    "triage : sa valeur prédictive positive est modeste et le score est sous-estimé en cas de "
                    "maladie occlusive ou pluritronculaire."
                ),
            }
        return {
            "en": (
                f"{head_en}The model's value here is rule-out: negative predictive value was 0.99 and 0.97 in the "
                "two held-out cohorts. Confirm against the images; the score is biased downward, so a borderline "
                "result deserves a closer look."
            ),
            "fr": (
                f"{head_fr}L'utilité du modèle ici est l'exclusion : valeur prédictive négative de 0,99 et 0,97 "
                "dans les deux cohortes de test. Confirmer sur les images ; le score étant sous-estimé, un résultat "
                "limite mérite un examen attentif."
            ),
        }

    def _recommendations_before_6_0_5(self, preds: dict[str, object]) -> dict[str, object]:
        """The text versions 6.0.0 to 6.0.4 stored. Only used to recognise their results, never shown."""
        glob = float(preds.get("syntax", 0.0))
        threshold = CustomPredictionService._class_mapping["syntax_category"]["threshold_binary_ge23"]
        _, band = self._band(glob)
        flagged = glob >= threshold

        if flagged:
            return {
                "en": (
                    f"<strong>Estimated modified SYNTAX {glob:.1f} points ({band}).</strong> "
                    "Above the intermediate-to-high operating threshold. Confirm the score against "
                    "the images before it informs any decision, and refer to the Heart Team for "
                    "PCI-versus-CABG discussion if confirmed. This estimate is a triage aid: its "
                    "positive predictive value is modest, and it is biased downward in occlusive "
                    "and multivessel disease."
                ),
                "fr": (
                    f"<strong>Score SYNTAX modifié estimé à {glob:.1f} points ({band}).</strong> "
                    "Au-dessus du seuil intermédiaire-à-élevé. Confirmer le score sur les images "
                    "avant toute décision et référer à l'équipe cardiaque pour la discussion "
                    "ICP-versus-PAC si confirmé. Cette estimation est une aide au triage : sa "
                    "valeur prédictive positive est modeste et le score est sous-estimé en cas de "
                    "maladie occlusive ou pluritronculaire."
                ),
            }
        return {
            "en": (
                f"<strong>Estimated modified SYNTAX {glob:.1f} points ({band}).</strong> "
                "Below the intermediate-to-high operating threshold. The model's value here is "
                "rule-out: negative predictive value was 0.99 and 0.97 in the two held-out "
                "cohorts. Confirm against the images; the score is biased downward, so a "
                "borderline result deserves a closer look."
            ),
            "fr": (
                f"<strong>Score SYNTAX modifié estimé à {glob:.1f} points ({band}).</strong> "
                "Sous le seuil intermédiaire-à-élevé. L'utilité du modèle ici est l'exclusion : "
                "valeur prédictive négative de 0,99 et 0,97 dans les deux cohortes de test. "
                "Confirmer sur les images ; le score étant sous-estimé, un résultat limite mérite "
                "un examen attentif."
            ),
        }

    # -- HTML report -----------------------------------------------------

    BAND_FR = ("Nul", "Faible (1-22)", "Intermédiaire (23-32)", "Élevé (≥33)")
    WARNING_EN = """<strong>Research use only — not for clinical decision-making.</strong>
 The reference standard is a <em>modified</em> 16-segment SYNTAX score, not a core-laboratory
 score: it omits severe tortuosity and the total-occlusion sub-modifiers, so it is biased
 downward, most in occlusive and multivessel disease. The model does not localise the points it
 assigns. Manuscript under peer review; no regulatory clearance."""
    WARNING_FR = """<strong>Recherche uniquement — ne pas utiliser pour la décision clinique.</strong>
 L'étalon de référence est un score SYNTAX <em>modifié</em> à 16 segments, et non un score de laboratoire central : il
 omet la tortuosité sévère et les sous-modificateurs d'occlusion totale ; il est donc biaisé vers le bas, surtout en cas
 de maladie occlusive ou pluritronculaire. Le modèle ne localise pas les points qu'il attribue. Manuscrit en cours
 d'évaluation par les pairs ; aucune autorisation réglementaire."""

    def _render_html(self, preds: dict[str, object], recs: dict[str, object], lang: str | None = None,
                     own_total: bool = False) -> str:
        say = lambda en, fr: fr if lang == "fr" else en
        cm = CustomPredictionService._class_mapping
        threshold = cm["syntax_category"]["threshold_binary_ge23"]
        scores = self._scores(preds, own_total)
        band_idx, band = self._band(scores.category)
        band = say(band, self.BAND_FR[band_idx])
        flagged = scores.screening >= threshold
        # The badge is the category of the score. The screening threshold is below 23 points, so a score can be
        # above it and still be in the low category: it gets its own line and never names a category.
        badge_color = "#c0392b" if band_idx >= 2 else "#e67e22" if flagged else "#27ae60"
        screening = self._screening_sentence(scores, lang)
        if own_total:  # the line 6.0.6 drew
            screening = say(
                f"{'At or above' if flagged else 'Below'} the screening threshold for a score of 23 or more",
                f"{'Au niveau ou au-dessus du' if flagged else 'Sous le'} seuil de dépistage d'un score de 23 ou plus")
        text = say(recs.get("en", ""), french_text(recs.get("fr", "")))
        points = lambda x: say(f"{x}", french_text(f"{x}"))
        warning = say(self.WARNING_EN, self.WARNING_FR)
        # Not on the page of a result of 6.0.6 or before: its total is not the sum.
        addition = "" if own_total else f"""
 <div class="sum" style="text-align:center;color:#6c757d;margin:-8px 0 18px;">{say("Total = left + right:", "Total = gauche + droite :")} \
{points(scores.left)} + {points(scores.right)} = {points(scores.total)}\
<br><span style="font-size:13px;">{say(self.NOT_EVALUATED_EN, self.NOT_EVALUATED_FR)} \
{say(self.BOTH_SIDES_EN, self.BOTH_SIDES_FR)}</span></div>"""

        html = f"""<!DOCTYPE html>
<html{say("", ' lang="fr"')}><head><meta charset=\"utf-8\"><title>{say("DeepCORO-SYNTAX Report", "Rapport DeepCORO-SYNTAX")}</title>
<style>
 body{{font-family:Segoe UI,Arial,sans-serif;background:#f8f9fa;color:#2c3e50;padding:24px;}}
 .card{{max-width:900px;margin:0 auto;background:#fff;border-radius:12px;padding:28px;box-shadow:0 4px 6px rgba(0,0,0,0.1);}}
 h1{{margin:0 0 8px;font-size:22px;}}
 .subtitle{{color:#7f8c8d;margin-bottom:18px;}}
 .metric{{display:flex;gap:24px;align-items:center;padding:20px;background:#f1f3f5;border-radius:8px;margin-bottom:14px;}}
 .metric .val{{font-size:48px;font-weight:700;color:#2c3e50;}}
 .metric .lbl{{font-size:14px;color:#6c757d;text-transform:uppercase;letter-spacing:1px;}}
 .terr{{display:flex;gap:16px;margin-bottom:18px;}}
 .terr div{{flex:1;background:#f1f3f5;border-radius:8px;padding:14px;text-align:center;}}
 .terr .v{{font-size:24px;font-weight:600;}}
 .badge{{display:inline-block;padding:6px 14px;border-radius:20px;color:#fff;font-weight:600;font-size:13px;background:{badge_color};}}
 .rec{{background:#eaf4ff;border-left:4px solid #3498db;padding:14px 18px;border-radius:6px;margin-bottom:14px;}}
 .warn{{background:#fff4e5;border-left:4px solid #e67e22;padding:12px 16px;border-radius:6px;font-size:13px;color:#7a4a12;}}
</style></head>
<body><div class=\"card\">
 <h1>DeepCORO-SYNTAX</h1>
 <div class=\"subtitle\">{say("Modified SYNTAX score (16-segment) estimated from the whole angiographic study",
                            "Score SYNTAX modifié (16 segments) estimé à partir de l'examen angiographique complet")}</div>
 <div class=\"metric\">
   <div><div class=\"val\">{points(scores.total)}</div><div class=\"lbl\">{say("Modified SYNTAX, points", "SYNTAX modifié, points")}</div></div>
   <div style=\"flex:1;text-align:right;\"><span class=\"badge\">{band}</span><div style=\"margin-top:8px;color:#6c757d;\">{screening}</div></div>
 </div>
 <div class=\"terr\">
   <div><div class=\"v\">{points(scores.left)}</div><div class=\"lbl\">{say("Left territory", "Territoire gauche")}</div></div>
   <div><div class=\"v\">{points(scores.right)}</div><div class=\"lbl\">{say("Right territory", "Territoire droit")}</div></div>
 </div>{addition}
 <div class=\"rec\">{text}</div>
 <div class=\"warn\">{warning}</div>
</div></body></html>"""
        return html

    # -- report of a stored result ---------------------------------------

    @classmethod
    def report_html(cls, result, lang: str | None = None) -> str:
        """The HTML report of a stored JSON-mode result (`data` of a JSON-mode predict response), identical to
        what HTML-mode predict returns for the same prediction. No model, no weights, no GPU. `lang` "fr" gives the same
        page in French, from the French recommendation this model writes for the prediction.

        Nothing stored is copied into the page. The stored numbers are checked, then a raw model output is found
        whose JSON output, regenerated by the code that serves predict, is the stored result; the report is
        rendered from that output. A result this model would not have written raises ResultError.

        A result stored by 6.0.6 or before has no `totalSource`: its total is the network's own, and its page is the one
        6.0.6 drew for it. A result stored by 6.0.0 to 6.0.4 carries their recommendation text; it is recognised by that
        exact text and drawn with the paragraph of 6.0.5, written from the score."""
        result = unwrap(result)
        if not result["predictions"]:
            if difference(NO_VIDEO_RESULT, result) is not None:
                fail("predictions", "is empty but the result is not the no-video answer")
            return NO_VIDEO_HTML_FR if lang == "fr" else NO_VIDEO_HTML
        if not hasattr(CustomPredictionService, "_class_mapping"):
            # The same file load_model reads; needed for thresholds and names.
            with open(os.path.join(MODEL_DIRECTORY, "class_mapping.json")) as fp:
                CustomPredictionService._class_mapping = json.load(fp)

        service = cls()
        own_total = "totalSource" not in result["predictions"]
        first, beyond_predictions = None, None
        for preds in service._stored_candidates(result["predictions"]):
            current = service._recommendations(preds, own_total)
            texts = [current, service._recommendations_before_6_0_5(preds)] if own_total else [current]
            wheres = [
                difference(JsonPredictionResponse(
                    diagnosis=service._diagnosis_text(preds, own_total),
                    predictions=service._format_predictions(preds, own_total),
                    modelRecommendations=recommendations,
                ).model_dump(), result)
                for recommendations in texts
            ]
            if None in wheres:
                return service._render_html(preds, current, lang, own_total)
            where = wheres[0]
            first = first or where
            if not where.startswith("predictions"):
                beyond_predictions = beyond_predictions or where
        fail(beyond_predictions or first or "predictions", "is not what this model writes for these predictions")

    # A SYNTAX score has no upper clamp in _postprocess; no real score approaches this bound.
    STORED_SCORE_MAX = 1000.0

    def _stored_candidates(self, predictions: dict):
        """Raw outputs that give the stored scores. Since 6.0.7 the result holds the scores of the network unrounded:
        there is one candidate. Before, the scores are stored rounded, and the global one is tried on both sides of its
        stored value: the band and the >=23 flag read it unrounded. The severity head is taken as stored."""
        labels = CustomPredictionService._class_mapping["syntax_category"]["labels"]
        head = member(predictions, "severityHead", "predictions")
        stored_class = member(head, "class", "predictions.severityHead")
        stored_probabilities = member(head, "probabilities", "predictions.severityHead")
        if not isinstance(stored_probabilities, dict):
            fail("predictions.severityHead.probabilities", "must be an object")
        base: dict[str, object] = {}
        if stored_probabilities:
            base["syntax_category"] = [
                number(member(stored_probabilities, label, "predictions.severityHead.probabilities"),
                       f"predictions.severityHead.probabilities.{label}", 0.0, 1.0, 3)
                for label in labels
            ]
        if stored_class is not None:
            if not isinstance(stored_class, str) or stored_class not in labels:
                fail("predictions.severityHead.class", f"must be one of {', '.join(labels)}")
            base["syntax_category_argmax"] = labels.index(stored_class)
        if "totalSource" in predictions:
            heads = member(member(predictions, "totalSource", "predictions"), "modelHeads", "predictions.totalSource")
            yield {**base, **{
                name: number(member(heads, name, "predictions.totalSource.modelHeads"),
                             f"predictions.totalSource.modelHeads.{name}", 0.0, self.STORED_SCORE_MAX, None)
                for name in self.SCORE_HEADS
            }}
            return
        score = number(member(member(predictions, "syntax", "predictions"), "value", "predictions.syntax"),
                       "predictions.syntax.value", 0.0, self.STORED_SCORE_MAX, 1)
        territory = member(predictions, "territory", "predictions")
        left = number(member(territory, "left", "predictions.territory"), "predictions.territory.left",
                      0.0, self.STORED_SCORE_MAX, 1)
        right = number(member(territory, "right", "predictions.territory"), "predictions.territory.right",
                       0.0, self.STORED_SCORE_MAX, 1)
        for candidate in nudged(score, 1, 0.0, self.STORED_SCORE_MAX):
            yield {**base, "syntax_left": left, "syntax_right": right, "syntax": candidate}

    # -- handlers --------------------------------------------------------

    async def _handle_html_output(self, request: PredictRequest):
        dicoms = self._decode_dicoms(request)

        outputs = self._run_inference(dicoms)
        if outputs is None:
            return {
                "htmlBase64": base64.b64encode(
                    b"<h1>No video could be extracted from the current DICOM series</h1>"
                ).decode("utf-8"),
            }

        preds = self._postprocess(outputs)
        recs = self._recommendations(preds)
        html = self._render_html(preds, recs)
        return {"htmlBase64": base64.b64encode(html.encode("utf-8")).decode("utf-8")}

    async def _handle_json_output(self, request: PredictRequest):
        dicoms = self._decode_dicoms(request)

        outputs = self._run_inference(dicoms)
        if outputs is None:
            return {
                "diagnosis": "No video could be extracted from the current DICOM series",
                "predictions": {},
                "modelRecommendations": {
                    "en": "No video could be extracted or processed.",
                    "fr": "Aucune vidéo n'a pu être extraite ou traitée.",
                    "presentable": False,
                },
            }

        preds = self._postprocess(outputs)
        return {
            "diagnosis": self._diagnosis_text(preds),
            "predictions": self._format_predictions(preds),
            "modelRecommendations": self._recommendations(preds),
        }

    # -- DICOM -> tensor pipeline (ported from DeepCoro_CLIP generic) ---

    def _decode_dicoms(self, request: PredictRequest) -> list[pydicom.Dataset]:
        dicoms: list[pydicom.Dataset] = []
        if not request.seriesInstanceImages:
            return dicoms
        for series_number in request.seriesInstanceImages:
            for instance_number in request.seriesInstanceImages[series_number]:
                b64 = request.seriesInstanceImages[series_number][instance_number]
                if not self._is_valid_base64(b64):
                    continue
                raw = base64.b64decode(b64)
                if not self._is_valid_dicom(raw):
                    continue
                try:
                    dicoms.append(_read_dicom(raw))
                except Exception as e:
                    print(f"dcmread failed: {e}")
        return dicoms

    def _get_video_loading_config(self) -> tuple[int, int]:
        wrapper_cfg = CustomPredictionService.model_config.get("VideoMILWrapper", {})
        stride = wrapper_cfg.get("stride") or wrapper_cfg.get("frame_stride", 1)
        resize = wrapper_cfg.get("resize", 224)
        return int(stride), int(resize)

    def _get_dataset_normalization_stats(self) -> tuple[list[float], list[float]]:
        cfg = CustomPredictionService.model_config
        mean = cfg.get("dataset_mean") or cfg.get("VideoEncoder", {}).get("dataset_mean") or self.DEFAULT_DATASET_MEAN
        std = cfg.get("dataset_std") or cfg.get("VideoEncoder", {}).get("dataset_std") or self.DEFAULT_DATASET_STD
        return list(mean), list(std)

    def _extract_series_time(self, dicom: pydicom.Dataset) -> float:
        try:
            if SERIES_TIME_TAG in dicom:
                raw = dicom[SERIES_TIME_TAG].value
                if raw is not None:
                    return float(str(raw))
        except Exception:
            pass
        return float("inf")

    def _process_dicom_to_video(
        self, dicom: pydicom.Dataset, dicom_name: str
    ) -> Optional[np.ndarray]:
        try:
            with tempfile.TemporaryDirectory() as tmp_dir:
                input_path = os.path.join(tmp_dir, "video.avi")
                avi_path = _dicom_to_avi(dicom, input_path)
                if avi_path is None:
                    return None
                stride, _ = self._get_video_loading_config()
                frame_count = 0
                frames: list[np.ndarray] = []
                capture = cv.VideoCapture(avi_path)
                try:
                    while True:
                        ret, frame = capture.read()
                        if not ret:
                            break
                        if frame_count % stride == 0:
                            if frame.ndim == 3:
                                frame = cv.cvtColor(frame, cv.COLOR_BGR2RGB)
                            frames.append(frame)
                        frame_count += 1
                finally:
                    capture.release()
                    for p in (input_path, avi_path):
                        if os.path.exists(p):
                            try:
                                os.remove(p)
                            except Exception:
                                pass
                return np.asarray(frames) if frames else None
        except Exception as e:
            print(f"process_dicom_to_video error: {e}")
            return None

    def _run_inference(
        self, dicoms: list[pydicom.Dataset]
    ) -> Optional[dict[str, torch.Tensor]]:
        try:
            videos: list[np.ndarray] = []
            max_videos = CustomPredictionService.model_config["VideoMILWrapper"]["num_videos"]
            _, resize = self._get_video_loading_config()

            dicoms = sorted(dicoms, key=self._extract_series_time)
            stop_pt = min(len(dicoms), max_videos)

            dicom_ok = 0
            for dicom in dicoms:
                if dicom_ok >= stop_pt:
                    break
                try:
                    dicom_name = dicom.SeriesInstanceUID
                except Exception:
                    dicom_name = f"tmp_{uuid.uuid4()}"
                video = self._process_dicom_to_video(dicom, dicom_name)
                if video is None or video.size == 0:
                    continue

                video = video.astype(np.float32)
                video_t = torch.from_numpy(video)
                if video_t.shape[-1] in [1, 3]:
                    video_t = video_t.permute(0, 3, 1, 2)

                expected_frames = CustomPredictionService.model_config["VideoEncoder"]["num_frames"]
                t = video_t.shape[0]
                if t < expected_frames:
                    last = video_t[-1:].repeat(expected_frames - t, 1, 1, 1)
                    video_t = torch.cat([video_t, last], dim=0)
                elif t > expected_frames:
                    indices = torch.linspace(0, t - 1, expected_frames).long()
                    video_t = video_t[indices]

                video_t = v2.Resize((resize, resize), antialias=True)(video_t)
                mean, std = self._get_dataset_normalization_stats()
                video_t = v2.Normalize(mean, std)(video_t)
                video_t = video_t.permute(0, 2, 3, 1).contiguous()
                videos.append(video_t.cpu().numpy())
                dicom_ok += 1

            if not videos:
                return None

            video_batch = torch.from_numpy(np.array(videos)).to(dtype=torch.float32)
            num_real_videos = video_batch.shape[0]
            if video_batch.shape[0] < max_videos:
                pad_shape = (max_videos - video_batch.shape[0],) + video_batch.shape[1:]
                video_batch = torch.cat(
                    [video_batch, torch.zeros(pad_shape, dtype=video_batch.dtype)], dim=0
                )

            device = "cuda" if torch.cuda.is_available() else "cpu"
            video_batch = video_batch.unsqueeze(0).to(device)

            # Mark only the real videos as valid; padded slots stay False.
            video_mask = torch.zeros((1, max_videos), dtype=torch.bool, device=device)
            video_mask[:, :num_real_videos] = True

            model = CustomPredictionService.models["video_mil_wrapper"]
            model.eval()
            with torch.no_grad():
                outputs = model(video_batch, video_mask=video_mask)
            return outputs

        except Exception as e:
            print(f"_run_inference failed: {e}")
            if torch.cuda.is_available():
                torch.cuda.empty_cache()
            return None


def _dicom_to_avi(dicom: pydicom.Dataset, output_path: str) -> Optional[str]:
    try:
        video = decode_pixel_array(dicom)
        if video.ndim != 3:
            print(f"Unexpected pixel_array shape: {video.shape}")
            return None
        frame_height = dicom[(0x028, 0x0010)].value
        frame_width = dicom[(0x028, 0x0011)].value
        if frame_height != video.shape[1] or frame_width != video.shape[2]:
            return None
        fps = 30.0
        if (0x08, 0x2144) in dicom:
            fps = float(dicom[(0x08, 0x2144)].value)
        photometrics = dicom.PhotometricInterpretation
        if photometrics not in ("MONOCHROME1", "MONOCHROME2", "RGB"):
            return None
        video = to_display_uint8(video, photometrics)
        fourcc = cv.VideoWriter_fourcc("M", "J", "P", "G")
        out = cv.VideoWriter(output_path, fourcc, fps, (frame_width, frame_height))
        conv = cv.COLOR_GRAY2BGR if photometrics.startswith("MONOCHROME") else cv.COLOR_RGB2BGR
        for frame in video:
            out.write(cv.cvtColor(frame, conv))
        out.release()
        return output_path
    except Exception as e:
        print(f"_dicom_to_avi error: {e}")
        return None
