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
    category: float   # gives the conventional category: the total shown (unrounded up to 6.0.6)
    unrounded: float  # the total before rounding; since 6.2.0 the model's own left + right, before it is scaled
    screening: float  # compared with the screening threshold, unrounded
    positive: bool    # the screening call for 23 or more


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


# Where the screening cut-offs on the model's left + right fall on the scale of the score shown.
SHOWN_AT_23, SHOWN_AT_33 = 23.0, 33.0


def scaled(total: float, cutoffs: dict[str, float]) -> float:
    """The model's left + right on the scale shown since 6.2.0: straight lines through (0, 0), (16.18, 23) and (26.38, 33), then
    slope 1 (total + 6.62). It rises strictly and never lowers a value."""
    low, high = cutoffs[INTERMEDIATE_OR_HIGHER], cutoffs[HIGH]
    if total < low:
        return total / low * SHOWN_AT_23
    if total < high:
        return SHOWN_AT_23 + (total - low) / (high - low) * (SHOWN_AT_33 - SHOWN_AT_23)
    return SHOWN_AT_33 + (total - high)


def scores_shown(left: float, right: float, cutoffs: dict[str, float]) -> tuple[float, float, float]:
    """The total and the two sides shown since 6.2.0, to one decimal. A total under a cut-off is never rounded up to it. Both
    sides are multiplied by one factor, and the three printed numbers add up."""
    left, right = left + 0.0, right + 0.0  # -0.0 becomes 0.0
    model_sum = left + right
    total = round(scaled(model_sum, cutoffs), 1)
    for cutoff, limit in ((cutoffs[INTERMEDIATE_OR_HIGHER], SHOWN_AT_23), (cutoffs[HIGH], SHOWN_AT_33)):
        if model_sum < cutoff:
            total = min(total, round(limit - 0.1, 1))
    shown_left = round(total * (left / model_sum), 1) if model_sum else 0.0
    return total, shown_left, round(total - shown_left, 1)


# How the total shown was made and how the screen is read. A stored result is drawn again the way its version drew it.
OWN = "own"            # up to 6.0.6: the network's own total
SUM = "sum"            # 6.0.7: left + right
SCREENED = "screened"  # 6.1.0: left + right, and the word beside it is a screening call, not the category of the number
SCALED = "scaled"      # since 6.2.0: left + right scaled so that the number, its category and the screening call agree

# The screening calls since 6.1.0, from the lowest.
NEGATIVE, INTERMEDIATE_OR_HIGHER, HIGH = "negative", "intermediate_or_higher", "high"
# The words of each call in 6.1.0, on every surface. After a positive one comes TO_VERIFY.
CALL_PHRASES = {
    NEGATIVE: {"en": "negative for SYNTAX ≥ 23", "fr": "négatif pour un SYNTAX ≥ 23"},
    INTERMEDIATE_OR_HIGHER: {"en": "flagged for SYNTAX ≥ 23", "fr": "signalé pour SYNTAX ≥ 23"},
    HIGH: {"en": "flagged for SYNTAX ≥ 33", "fr": "signalé pour SYNTAX ≥ 33"},
}
TO_VERIFY = {"en": ", to verify", "fr": ", à vérifier"}


def call_label(call: str, lang: str = "en") -> str:
    """The call alone, with a capital: "Flagged for SYNTAX ≥ 23, to verify"."""
    words = CALL_PHRASES[call][lang] + ("" if call == NEGATIVE else TO_VERIFY[lang])
    return words[0].upper() + words[1:]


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

        An output that is not finite raises ValueError, before the clamp: -inf would become a score of 0.
        """
        result: dict[str, object] = {}
        for key, value in outputs.items():
            v = value.detach().float().squeeze()
            if not torch.isfinite(v).all():
                raise ValueError(f"The network gave no usable {key} output")
            if v.ndim == 0:                                   # regression head
                result[key] = float(torch.clamp(v, min=0.0)) + 0.0  # -0.0 becomes 0.0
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
    def _scores(preds: dict[str, object], form: str = SCALED) -> Scores:
        """The numbers a report shows. The network gives three scores that are trained separately: a total (head `syntax`)
        and the two territories, which do not add up to it.

        The screening call (`_call`) decides. It is read from left + right, unrounded, with the model's own cut-offs. The total
        shown is that sum scaled (`scaled`) so that the cut-offs fall at 23 and 33: the number and the call never contradict
        each other. The network's separate total decides nothing. `form` gives the numbers of earlier versions.

        A head that is missing or not finite raises ValueError: the prediction fails. Counted as 0, a missing side would
        make the total that of the other side alone, and NaN would be in the highest category."""
        if form == OWN:
            own, left, right = (float(preds.get(head, 0.0)) for head in CustomPredictionService.SCORE_HEADS)
            return Scores(round(own, 1), round(left, 1), round(right, 1), own, own, own,
                          own >= CustomPredictionService._screening_threshold(OWN))
        for head in CustomPredictionService.SCORE_HEADS:
            if preds.get(head) is None or not math.isfinite(preds[head]):
                raise ValueError(f"The network gave no usable {head} score")
        own, left, right = (float(preds[head]) for head in CustomPredictionService.SCORE_HEADS)
        total, shown_left, shown_right = (scores_shown(left, right, CustomPredictionService._screening()["cutoffs"])
                                          if form == SCALED else rounded_sum(left, right))
        screening = max(left + right, own) if form == SUM else left + right
        return Scores(total, shown_left, shown_right, total, left + right, screening,
                      screening >= CustomPredictionService._screening_threshold(form))

    @staticmethod
    def _screening() -> dict:
        """The cut-offs of the screen on left + right and their performance (models/class_mapping.json)."""
        return CustomPredictionService._class_mapping["syntax_category"]["screening_left_plus_right"]

    @staticmethod
    def _call(scores: Scores) -> str:
        """The screening call since 6.1.0, on the unrounded sum."""
        cutoffs = CustomPredictionService._screening()["cutoffs"]
        if scores.unrounded >= cutoffs[HIGH]:
            return HIGH
        return INTERMEDIATE_OR_HIGHER if scores.unrounded >= cutoffs[INTERMEDIATE_OR_HIGHER] else NEGATIVE

    @staticmethod
    def _screening_threshold(form: str = SCALED) -> float:
        """The cut-off of the screen for 23 or more: on left + right since 6.1.0, on the network's separate total before."""
        if form in (SCREENED, SCALED):
            return CustomPredictionService._screening()["cutoffs"][INTERMEDIATE_OR_HIGHER]
        return CustomPredictionService._class_mapping["syntax_category"]["threshold_binary_ge23"]

    def _format_predictions(self, preds: dict[str, object], form: str = SCALED) -> dict[str, object]:
        cm = CustomPredictionService._class_mapping
        threshold = self._screening_threshold(form)
        labels = cm["syntax_category"]["labels"]

        scores = self._scores(preds, form)
        band_idx, band_label = self._band(scores.category)
        cat_probs = preds.get("syntax_category") or []
        head_idx = preds.get("syntax_category_argmax")

        syntax = {"value": scores.total, "unit": "points", "band": band_label, "bandIndex": band_idx}
        territory = {"left": scores.left, "right": scores.right, "unit": "points"}
        if form == SCALED:
            # The category of the number shown is the call: `numberCategory` (words of 6.1.0) and `band` name the same one.
            syntax.update(band=self.CLASS_EN[band_idx], numberCategory=band_label, numberCategoryIndex=band_idx,
                          modelSum=scores.unrounded)
            territory.update(modelLeft=float(preds["syntax_left"]), modelRight=float(preds["syntax_right"]))
        if form == SCREENED:
            # Readers written before 6.1.0 print `band`: it holds the call, never "Low" beside a positive screen. `bandIndex`
            # goes with it (0 zero, 1 negative, 2 flagged for 23, 3 flagged for 33) and is never below that of the number.
            call = self._call(scores)
            syntax.update(numberCategory=band_label, numberCategoryIndex=band_idx)
            if band_idx:
                syntax.update(band=call_label(call), bandIndex=1 + (NEGATIVE, INTERMEDIATE_OR_HIGHER, HIGH).index(call))
        formatted = {
            "syntax": syntax,
            "territory": territory,
            "severityHead": {
                "class": labels[head_idx] if head_idx is not None else None,
                "probabilities": {labels[i]: round(float(p), 3)
                                  for i, p in enumerate(cat_probs)} if cat_probs else {},
            },
            "intermediateToHigh": {
                # selected on the validation partition, not tuned on test data: on the model's left + right since
                # 6.1.0, on the network's own total before
                "positive": scores.positive,
                "threshold": threshold,
                "note": "Rule-out use. High NPV at modest PPV; a positive result is not confirmatory.",
            },
        }
        if form in (SCREENED, SCALED):
            formatted["screening"] = {
                "call": self._call(scores),
                "cutoffs": dict(self._screening()["cutoffs"]),
                "basis": self.SCREENING_BASIS_6_1_0 if form == SCREENED else self.SCREENING_BASIS,
            }
        if form != OWN:
            formatted["totalSource"] = {
                "method": "left + right, scaled to the screening cut-offs" if form == SCALED else "left + right",
                "note": {SUM: self.TOTAL_NOTE_6_0_7, SCREENED: self.TOTAL_NOTE_6_1_0}.get(form, self.TOTAL_NOTE),
                # what the network gave, unrounded: a stored result is drawn again from these numbers
                "modelHeads": {head: float(preds[head]) for head in self.SCORE_HEADS},
            }
        return formatted

    SCORE_HEADS = ("syntax", "syntax_left", "syntax_right")
    # The categories of _band, in the words shown since 6.2.0.
    CLASS_EN = ("Zero", "Low (under 23)", "Intermediate (23–32), flagged by the model, to verify",
                "High (33 or more), flagged by the model, to verify")
    CLASS_FR = ("Nul", "Faible (moins de 23)", "Intermédiaire (23 à 32), signalé par le modèle, à vérifier",
                "Élevé (33 ou plus), signalé par le modèle, à vérifier")
    SCREENING_BASIS = ("The model's own left + right (syntax.modelSum), before scaling and rounding. The cut-offs are on that scale "
                       "and were chosen on the validation set. syntax.value is the same sum scaled so that they fall at 23 and "
                       "33, so its category (syntax.band) always agrees with the call; under 0.5 the band is \"Zero\" and the "
                       "call negative. \"Zero\" is the category of the number: it does not mean that there is no lesion.")
    SCREENING_BASIS_6_1_0 = ("left + right, before rounding. The network underestimates high scores, so the cut-offs, chosen on the "
                       "validation set, are below 23 and 33. syntax.band is this call in words; syntax.numberCategory is the "
                       "conventional category of the number: do not show it as the result.")
    TOTAL_NOTE = ("The total shown is modelSum, the model's left + right, scaled by straight lines: 0 stays 0, 16.18 becomes 23, 26.38 "
                  "becomes 33, and 6.62 is added above. left and right are multiplied by one factor so that they add up to it; "
                  "modelLeft and modelRight are the model's own. modelHeads.syntax is the total the network predicts "
                  "separately: it decides nothing.")
    TOTAL_NOTE_6_1_0 = ("The total is the sum of the two territory scores. modelHeads.syntax is the total the network predicts "
                  "separately: it decides nothing.")
    TOTAL_NOTE_6_0_7 = ("The total and its category are the sum of the two territory scores. modelHeads.syntax is the total "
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
    def _call_sentence(scores: Scores, lang: str | None = None) -> str:
        """The screening call as 6.1.0 wrote it, with its cut-off. A number that is rounded up to the next cut-off (16.17 is shown as
        16.2) is given before rounding."""
        call, cutoffs = CustomPredictionService._call(scores), CustomPredictionService._screening()["cutoffs"]
        cutoff = cutoffs[HIGH if call == HIGH else INTERMEDIATE_OR_HIGHER]
        why, why_fr = f"model cut-off {cutoff:.2f}", f"seuil du modèle {cutoff:.2f}"
        above = {NEGATIVE: cutoffs[INTERMEDIATE_OR_HIGHER], INTERMEDIATE_OR_HIGHER: cutoffs[HIGH]}.get(call)
        if above is not None and scores.total >= above:
            exact = math.floor(scores.unrounded * 100) / 100  # not rounded up to the cut-off
            why = f"{exact:.2f} before rounding, below the cut-off of {above:.2f}"
            why_fr = f"{exact:.2f} avant arrondi, sous le seuil de {above:.2f}"
            if call != NEGATIVE:
                why, why_fr = f"{why} for SYNTAX ≥ 33", f"{why_fr} pour SYNTAX ≥ 33"
        lang = lang or "en"
        verify = "" if call == NEGATIVE else TO_VERIFY[lang]
        if lang == "fr":
            return french_text(f"Dépistage : {CALL_PHRASES[call][lang]} ({why_fr}){verify}")
        return f"Screening: {CALL_PHRASES[call][lang]} ({why}){verify}"

    @staticmethod
    def _class_sentence(scores: Scores, lang: str | None = None) -> str:
        """Since 6.2.0: the class, then the score. "SYNTAX score under 23. Estimated score: 12.4 (left 8.0 + right 4.4)." """
        french = lang == "fr"
        estimate = (f" Score estimé : {scores.total:.1f} (gauche {scores.left:.1f} + droite {scores.right:.1f})." if french else
                    f" Estimated score: {scores.total:.1f} (left {scores.left:.1f} + right {scores.right:.1f}).")
        call = CustomPredictionService._call(scores)
        if scores.total == 0:  # the model estimates a score: it does not say that there is no lesion
            estimate = " Score estimé : 0." if french else " Estimated score: 0."
        if call == NEGATIVE:
            text = ("Score SYNTAX inférieur à 23." if french else "SYNTAX score under 23.") + estimate
        else:
            limit = 33 if call == HIGH else 23
            text = (f"Score SYNTAX de {limit} ou plus (signalé par le modèle, à vérifier)." if french else
                    f"SYNTAX score {limit} or more (flagged by the model, to verify).") + estimate
        return french_text(text) if french else text

    @staticmethod
    def _screening_sentence(scores: Scores, lang: str | None = None) -> str:
        """The screening call of 6.0.7, with the reason whenever the total shown does not give it: the threshold is below 23,
        the network's separate total may reach it alone, and 17.0 may be 16.96 before rounding."""
        threshold = CustomPredictionService._screening_threshold(SUM)
        positive = scores.positive
        en, fr = f"cut-off {threshold:.2f}", f"seuil {threshold:.2f}"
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

    def _diagnosis_text(self, preds: dict[str, object], form: str = SCALED) -> str:
        scores = self._scores(preds, form)
        _, band = self._band(scores.category)
        if form == SCALED:
            return f"DeepCORO-SYNTAX (modified SYNTAX score): {self._class_sentence(scores)} {self._wrong_share(self._call(scores), form)[0]}"
        if form == SCREENED:
            zero = " (Zero)" if band == "Zero" else ""
            return (f"DeepCORO-SYNTAX: modified SYNTAX = {scores.total} points{zero} | total = left {scores.left} + right "
                    f"{scores.right} | {self._call_sentence(scores)} | {self._wrong_share(self._call(scores), form)[0]}")
        head = f"DeepCORO-SYNTAX: modified SYNTAX = {scores.total} points ({band}) | "
        if form == OWN:
            return f"{head}left {scores.left}, right {scores.right}"
        return f"{head}total = left {scores.left} + right {scores.right} | {self._screening_sentence(scores)}"

    @staticmethod
    def _wrong_share(call: str, form: str = SCALED) -> tuple[str, str]:
        """How often a result with this call had a reference score on the other side of it, on the test set."""
        test_set = CustomPredictionService._screening()["testSet"]
        if call == NEGATIVE:
            right, results = test_set[INTERMEDIATE_OR_HIGHER]["npv"]
            if form == SCALED:
                return (f"On the test set, {results - right} of {results} results under 23 had a reference score of 23 or more.",
                        f"Dans le test, {results - right} résultats sur {results} sous 23 avaient une référence de 23 ou plus.")
            return (f"On the test set, {results - right} of {results} such results had a reference score of 23 or more.",
                    f"Dans le test, {results - right} résultats semblables sur {results} avaient une référence de 23 ou plus.")
        if call == HIGH:
            right, results = test_set[HIGH]["ppv"]
            limit = 33
        else:
            right, results = test_set["betweenTheCutoffs"]["reference23OrMore"]
            limit = 23
        tenths = round(10 * (results - right) / results)
        if form == SCALED:
            group, group_fr = ("of 33 or more", "de 33 ou plus") if call == HIGH else ("from 23 to 32", "de 23 à 32")
            share, share_fr = ("half of the results", "la moitié") if tenths == 5 else (f"{tenths} of 10 results", f"{tenths} sur 10")
            return (f"On the test set, {share} {group} had a reference score below {limit}.",
                    f"Dans le test, parmi les résultats {group_fr}, {share_fr} avaient une référence sous {limit}.")
        share, share_fr = ("half", "la moitié des résultats semblables") if tenths == 5 else \
            (f"{tenths} of 10", f"{tenths} résultats semblables sur 10")
        such = "of such" if tenths == 5 else "such"
        return (f"On the test set, {share} {such} results had a reference score below {limit}.",
                f"Dans le test, {share_fr} avaient une référence sous {limit}.")

    def _class_recommendations(self, scores: Scores) -> dict[str, object]:
        """The paragraph since 6.2.0: the class and the score, then how to use them."""
        call = self._call(scores)
        head_en, head_fr = (f"<strong>{self._class_sentence(scores, lang)}</strong> " for lang in ("en", "fr"))
        if call == NEGATIVE:
            return {
                "en": (f"{head_en}The model's value here is rule-out: negative predictive value was 0.99 and 0.97 in the two "
                       "held-out cohorts. Confirm against the images; a result just under 23 deserves a closer look."),
                "fr": french_text(
                    f"{head_fr}Utile pour l'exclusion : valeur prédictive négative de 0,99 et 0,97 dans les deux cohortes de "
                    "test. Confirmer sur les images ; un résultat juste sous 23 mérite un examen attentif."),
            }
        share_en, share_fr = self._wrong_share(call)
        return {
            "en": (f"{head_en}{share_en} Confirm against the images before any decision; if confirmed, refer to the Heart Team."),
            "fr": french_text(f"{head_fr}{share_fr} Confirmer sur les images avant toute décision ; si confirmé, référer à "
                              "l'équipe cardiaque."),
        }

    def _call_recommendations(self, scores: Scores) -> dict[str, object]:
        """The paragraph of 6.1.0: the number, the screening call, then how to use it."""
        call = self._call(scores)
        zero = " (Zero)" if self._band(scores.category)[0] == 0 else ""
        head_en = f"<strong>Estimated modified SYNTAX: {scores.total:.1f} points{zero}. {self._call_sentence(scores)}.</strong> "
        head_fr = (f"<strong>Score SYNTAX modifié estimé : {scores.total:.1f} points{zero}. "
                   f"{self._call_sentence(scores, 'fr')}.</strong> ")
        if call == NEGATIVE:
            return {
                "en": (f"{head_en}The model's value here is rule-out: negative predictive value was 0.99 and 0.97 in the two "
                       "held-out cohorts. Confirm against the images; the model underestimates high scores, so a result just "
                       "under the cut-off deserves a closer look."),
                "fr": french_text(
                    f"{head_fr}Utile pour l'exclusion : valeur prédictive négative de 0,99 et 0,97 dans les deux cohortes de "
                    "test. Confirmer sur les images ; le modèle sous-estime les scores élevés : un résultat juste sous le "
                    "seuil mérite un examen attentif."),
            }
        limit = 33 if call == HIGH else 23
        share_en, share_fr = self._wrong_share(call, SCREENED)
        return {
            "en": (f"{head_en}The cut-off is below {limit} because the model underestimates high scores. {share_en} Confirm "
                   "against the images before any decision; if confirmed, refer to the Heart Team."),
            "fr": french_text(
                f"{head_fr}Le seuil est sous {limit} car le modèle sous-estime les scores élevés. {share_fr} Confirmer "
                "sur les images avant toute décision ; si confirmé, référer à l'équipe cardiaque."),
        }

    # The categories of _band, as the summary paragraph words them.
    CATEGORY_EN = ("zero", "low", "intermediate", "high")
    CATEGORY_FR = ("zéro", "faible", "intermédiaire", "élevée")

    def _recommendations(self, preds: dict[str, object], form: str = SCALED) -> dict[str, object]:
        """The paragraph under the badge. Up to 6.0.7: the category of the score, then how to use the estimate."""
        scores = self._scores(preds, form)
        # The viewer cuts a paragraph after 400 characters without tags.
        if form == SCALED:
            return self._class_recommendations(scores)
        if form == SCREENED:
            return self._call_recommendations(scores)
        band_idx, band = self._band(scores.category)
        title_en, title_fr = (
            ("Estimated modified SYNTAX", "Score SYNTAX modifié estimé à") if form == OWN else
            ("Estimated modified SYNTAX = left + right =", "SYNTAX modifié = gauche + droite ="))
        head_en = (f"<strong>{title_en} {scores.total:.1f} points ({band}).</strong> "
                   f"In the {self.CATEGORY_EN[band_idx]} category. ")
        head_fr = (f"<strong>{title_fr} {scores.total:.1f} points ({band}).</strong> "
                   f"Dans la catégorie {self.CATEGORY_FR[band_idx]}. ")

        if form == SUM:
            head_en += f"{self._screening_sentence(scores)}. "
            head_fr += f"{self._screening_sentence(scores, 'fr')}. "
            if scores.positive:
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
        if scores.positive:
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

    @staticmethod
    def _method_sentence(lang: str | None = None, form: str = SCALED) -> str:
        """What the number is, what the screening call is, and how often each is right."""
        screening = CustomPredictionService._screening()
        test, cutoffs = screening["testSet"], screening["cutoffs"]
        mhi, bias = test["cohorts"]["mhi"], test["biasByReference"]
        rate = lambda hit, among: f"{100 * hit / among:.0f}% ({hit}/{among})"
        low, high = (tuple(rate(*test[call][name]) for name in ("sensitivity", "npv", "ppv")) + (rate(*mhi[call]["ppv"]),)
                     for call in (INTERMEDIATE_OR_HIGHER, HIGH))
        (true, between), (mhi_true, mhi_between) = (group["betweenTheCutoffs"]["reference23OrMore"] for group in (test, mhi))
        if form == SCALED:
            shown, mhi_shown = test["shownScore"], mhi["shownScore"]
            above, mhi_above = shown["biasByResult"], mhi_shown["biasByResult"]
            still, mhi_still = (-some["biasByReference"]["reference33OrMore"] for some in (shown, mhi_shown))
            zero = test["resultsUnderHalfAPoint"]
            if lang == "fr":
                return french_text(
                    f"Les seuils de dépistage portent sur la somme propre du modèle : {cutoffs[INTERMEDIATE_OR_HIGHER]:.2f} et "
                    f"{cutoffs[HIGH]:.2f}. Le score affiché est cette somme, mise à l'échelle pour qu'ils tombent à 23 et à 33 ; la "
                    "somme avant mise à l'échelle est conservée sous modelSum. Les deux seuils viennent de l'ensemble de validation : "
                    f"le premier a été apparié au seuil de dépistage précédent du modèle, et le second a la corrélation de Matthews la plus élevée, sur seulement {screening['highCutoffStudies']} "
                    "examens de validation avec une référence de 33 ou plus. La décision de les utiliser a été prise après avoir vu des "
                    f"résultats du test.<br>Dans le test ({test['studies']} examens), l'erreur absolue moyenne du score affiché est "
                    f"de {shown['mae']:.2f} points, contre {test['mae']:.2f} avant mise à l'échelle (ICM : {mhi_shown['mae']:.2f} "
                    f"contre {mhi['mae']:.2f}). Les résultats affichés de 23 à 32 dépassaient la référence de {above['from23To32']} "
                    f"points en moyenne (ICM : {mhi_above['from23To32']}), ceux de 33 ou plus de {above['from33']}, et ceux sous 23 "
                    f"de {above['under23']}. Pour une référence de 33 ou plus, le score affiché restait en moyenne {still} points sous "
                    f"celle-ci (ICM : {mhi_still}).<br>Un score estimé de 0 ne veut pas dire absence de lésion : {zero['referenceAbove0']} "
                    f"résultats sur {zero['results']} affichés sous 0,5 avaient une référence au-dessus de 0, jusqu'à "
                    f"{zero['highestReference']}.<br>"
                    f"Score SYNTAX de 23 ou plus : sensibilité {low[0]}, valeur prédictive négative {low[1]}, valeur prédictive "
                    f"positive {low[2]}, et {low[3]} dans les seuls examens de test de l'ICM. Parmi les résultats de 23 à 32, "
                    f"seulement {true} sur {between} avaient une référence de 23 ou plus (ICM : {mhi_true} sur {mhi_between}).<br>"
                    f"Score SYNTAX de 33 ou plus : sensibilité {high[0]}, valeur prédictive négative {high[1]}, valeur prédictive "
                    f"positive {high[2]}, et {high[3]} dans les seuls examens de test de l'ICM.")
            return (f"The screening cut-offs are on the model's own sum: {cutoffs[INTERMEDIATE_OR_HIGHER]:.2f} and "
                    f"{cutoffs[HIGH]:.2f}. The score shown is that sum, scaled so that they fall at 23 and 33; the unscaled sum is "
                    "stored as modelSum. Both cut-offs come from the validation set: the first was matched to the model's earlier "
                    "screening cut-off, and the second has the highest Matthews "
                    f"correlation, on only {screening['highCutoffStudies']} validation studies with a reference of 33 or more. The decision to "
                    f"use them was taken after test results had been seen.<br>On the test set ({test['studies']} studies), the mean "
                    f"absolute error of the score shown is {shown['mae']:.2f} points, against {test['mae']:.2f} before scaling (MHI: "
                    f"{mhi_shown['mae']:.2f} against {mhi['mae']:.2f}). Results shown from 23 to 32 were {above['from23To32']} points "
                    f"above the reference on average (MHI: {mhi_above['from23To32']}), those of 33 or more {above['from33']} above, "
                    f"and those under 23 {above['under23']} above. For a reference of 33 or more, the score shown was still {still} points "
                    f"below it on average (MHI: {mhi_still}).<br>An estimated score of 0 does not mean no lesion: "
                    f"{zero['referenceAbove0']} of {zero['results']} results shown under 0.5 had a reference above 0, up to "
                    f"{zero['highestReference']}.<br>"
                    f"SYNTAX score 23 or more: sensitivity {low[0]}, negative predictive value {low[1]}, positive predictive value "
                    f"{low[2]}, and {low[3]} in the MHI test studies alone. Of the results from 23 to 32, only {true} of {between} "
                    f"had a reference of 23 or more (MHI: {mhi_true} of {mhi_between}).<br>"
                    f"SYNTAX score 33 or more: sensitivity {high[0]}, negative predictive value {high[1]}, positive predictive value "
                    f"{high[2]}, and {high[3]} in the MHI test studies alone.")
        if lang == "fr":
            return french_text(
                f"Le nombre est l'estimation du modèle, qui sous-estime les scores élevés : dans le test ({test['studies']} "
                f"examens), de {-bias['reference23To32']} points en moyenne pour une référence de 23 à 32, et de "
                f"{-bias['reference33OrMore']} pour 33 ou plus. Le dépistage ne se lit pas aux limites habituelles de 23 et 33, "
                "mais aux seuils propres au modèle sur gauche + droite. Ils ont été choisis sur l'ensemble de validation ; la "
                "décision de les utiliser a été prise après avoir vu des résultats du test.<br>"
                f"SYNTAX ≥ 23, à partir de {cutoffs[INTERMEDIATE_OR_HIGHER]:.2f} : sensibilité {low[0]}, valeur prédictive "
                f"négative {low[1]}, valeur prédictive positive {low[2]}, et {low[3]} dans les seuls examens de test de l'ICM. "
                f"Entre les deux seuils, seulement {true} résultats sur {between} avaient une référence de 23 ou plus (ICM : "
                f"{mhi_true} sur {mhi_between}).<br>SYNTAX ≥ 33, à partir de {cutoffs[HIGH]:.2f} : sensibilité {high[0]}, valeur "
                f"prédictive négative {high[1]}, valeur prédictive positive {high[2]}, et {high[3]} dans les seuls examens de "
                f"test de l'ICM. Le second seuil est incertain : il a été fixé sur seulement {screening['highCutoffStudies']} "
                f"examens de validation avec une référence de 33 ou plus (les {test[HIGH]['sensitivity'][1]} sont des examens de "
                "test).")
        return (f"The number is the model's estimate, and it underestimates high scores: on the test set ({test['studies']} studies) "
                f"by {-bias['reference23To32']} points on average for a reference of 23 to 32, and by "
                f"{-bias['reference33OrMore']} for 33 or more. The screening call is not read from the usual limits of 23 and 33 "
                "but from the model's own cut-offs on left + right. They were chosen on the validation set; the decision to use "
                "them was taken after test results had been seen.<br>"
                f"SYNTAX ≥ 23, from {cutoffs[INTERMEDIATE_OR_HIGHER]:.2f}: sensitivity {low[0]}, negative predictive value "
                f"{low[1]}, positive predictive value {low[2]}, and {low[3]} in the MHI test studies alone. Between the two "
                f"cut-offs, only {true} of {between} results had a reference of 23 or more (MHI: {mhi_true} of {mhi_between}).<br>"
                f"SYNTAX ≥ 33, from {cutoffs[HIGH]:.2f}: sensitivity {high[0]}, negative predictive value {high[1]}, positive "
                f"predictive value {high[2]}, and {high[3]} in the MHI test studies alone. The second cut-off is uncertain: it "
                f"was set on only {screening['highCutoffStudies']} validation studies with a reference of 33 or more (the "
                f"{test[HIGH]['sensitivity'][1]} are test studies).")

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
                     form: str = SCALED) -> str:
        say = lambda en, fr: fr if lang == "fr" else en
        scores = self._scores(preds, form)
        band_idx, band = self._band(scores.category)
        band = say(band, self.BAND_FR[band_idx])
        flagged = scores.positive
        # Up to 6.0.7 the badge is the category of the score. The screening threshold is below 23 points, so a score can be
        # above it and still be in the low category: it gets its own line and never names a category.
        badge_color = "#c0392b" if band_idx >= 2 else "#e67e22" if flagged else "#27ae60"
        screening = self._screening_sentence(scores, lang)
        if form == SCREENED:
            call = self._call(scores)
            badge_color = {NEGATIVE: "#27ae60", INTERMEDIATE_OR_HIGHER: "#e67e22", HIGH: "#c0392b"}[call]
            if band_idx:  # "Zero" stays
                band = call_label(call, say("en", "fr")) if call != NEGATIVE else \
                    say(f"Screening {CALL_PHRASES[call]['en']}", f"Dépistage {CALL_PHRASES[call]['fr']}")
            screening = self._call_sentence(scores, lang)
        if form == SCALED:  # the number, its category and the call agree: the paragraph above them says it once
            # A score under 0.5 has the badge of Low: "Zero", the stored category, would read as "no lesion".
            band = say(self.CLASS_EN, self.CLASS_FR)[max(1, band_idx)]
            badge_color = ("#27ae60", "#27ae60", "#e67e22", "#c0392b")[band_idx]
        if form == OWN:  # the line 6.0.6 drew
            screening = say(
                f"{'At or above' if flagged else 'Below'} the screening threshold for a score of 23 or more",
                f"{'Au niveau ou au-dessus du' if flagged else 'Sous le'} seuil de dépistage d'un score de 23 ou plus")
        text = say(recs.get("en", ""), french_text(recs.get("fr", "")))
        points = lambda x: say(f"{x}", french_text(f"{x}"))
        warning = say(self.WARNING_EN, self.WARNING_FR)
        # Not on the page of a result of 6.0.6 or before: its territories do not add up to its total.
        addition = ""
        if form != OWN:
            note = f"{self._method_sentence(lang, form)}<br>" if form in (SCREENED, SCALED) else say(self.NOT_EVALUATED_EN, self.NOT_EVALUATED_FR)
            addition = f"""
 <div class="sum" style="text-align:center;color:#6c757d;margin:-8px 0 18px;">{say("Total = left + right:", "Total = gauche + droite :")} \
{points(scores.left)} + {points(scores.right)} = {points(scores.total)}\
<br><span style="font-size:13px;">{note} \
{say(self.BOTH_SIDES_EN, self.BOTH_SIDES_FR)}</span></div>"""

        paragraph = f"""
 <div class=\"rec\">{text}</div>"""
        under_badge = f"""<div style=\"margin-top:8px;color:#6c757d;\">{screening}</div>"""
        if form == SCALED:  # the class comes first
            first, last, under_badge = paragraph, "", ""
        else:
            first, last = "", paragraph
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
                            "Score SYNTAX modifié (16 segments) estimé à partir de l'examen angiographique complet")}</div>{first}
 <div class=\"metric\">
   <div><div class=\"val\">{points(scores.total)}</div><div class=\"lbl\">{say("Modified SYNTAX, points", "SYNTAX modifié, points")}</div></div>
   <div style=\"flex:1;text-align:right;\"><span class=\"badge\">{band}</span>{under_badge}</div>
 </div>
 <div class=\"terr\">
   <div><div class=\"v\">{points(scores.left)}</div><div class=\"lbl\">{say("Left territory", "Territoire gauche")}</div></div>
   <div><div class=\"v\">{points(scores.right)}</div><div class=\"lbl\">{say("Right territory", "Territoire droit")}</div></div>
 </div>{addition}{last}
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

        A result stored by 6.1.0 has a `screening` and no `syntax.modelSum`, and gets the page of 6.1.0.
        A result stored by 6.0.7 has a `totalSource` and no `screening`, and gets the page of 6.0.7.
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
        stored, syntax = result["predictions"], result["predictions"].get("syntax")
        form = SCALED if isinstance(syntax, dict) and "modelSum" in syntax else \
            SCREENED if "screening" in stored else SUM if "totalSource" in stored else OWN
        first, beyond_predictions = None, None
        for preds in service._stored_candidates(result["predictions"]):
            current = service._recommendations(preds, form)
            texts = [current, service._recommendations_before_6_0_5(preds)] if form == OWN else [current]
            wheres = [
                difference(JsonPredictionResponse(
                    diagnosis=service._diagnosis_text(preds, form),
                    predictions=service._format_predictions(preds, form),
                    modelRecommendations=recommendations,
                ).model_dump(), result)
                for recommendations in texts
            ]
            if None in wheres:
                return service._render_html(preds, current, lang, form)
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
