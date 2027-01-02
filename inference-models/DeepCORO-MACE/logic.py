import base64
import json
import os
import tempfile
import uuid
import zlib
from io import BytesIO
from typing import Optional

import cv2 as cv
import numpy as np
import pydicom
import torch
from PIL import Image
from pydicom.filereader import _read_file_meta_info, read_preamble
from pydicom.pixels import as_pixel_options, pixel_array
from pydicom.uid import DeflatedExplicitVRLittleEndian
from models.multi_instance_linear_probing import MultiInstanceLinearProbing
from models.video_encoder import VideoEncoder
import report_v1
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
from risk_score import (
    CAUTION,
    GROUP_NAMES,
    SUBSCORES,
    VALIDATION_EVENTS,
    VALIDATION_N,
    VALIDATION_RATE,
    counts,
    decimals,
    evidence,
    line,
    percent,
    rate,
    risk_score,
    shown,
    shown_subscore,
)
from torchvision.transforms import v2
from utils.genericLogic import BasePredictionService
from utils.dicom_pixels import check_pixel_data, to_display_uint8
from utils.http_utils import Config, PredictRequest
from utils.http_utils import JsonPredictionResponse


SERIES_TIME_TAG = (0x0008, 0x0031)
MODEL_DIRECTORY = os.path.join(os.path.dirname(os.path.abspath(__file__)), "models")

# pydicom allocates from the declared Image Pixel values before it checks that the encoded data fills
# them. The video pipeline holds about 15 bytes per decoded pixel, so one instance at the cap stays
# inside the container's memory limit.
MAX_FRAME_ROWS = 4096
MAX_FRAME_COLUMNS = 4096
MAX_FRAMES = 2048
MAX_PIXEL_BYTES = 256 * 1024 * 1024
# dcmread inflates a whole Deflated Explicit VR Little Endian body, unbounded, before pixel decode.
MAX_INFLATED_BYTES = MAX_PIXEL_BYTES + 16 * 1024 * 1024
# Pillow sizes JPEG frames from the codestream rather than from the dataset.
Image.MAX_IMAGE_PIXELS = MAX_FRAME_ROWS * MAX_FRAME_COLUMNS


BADGE_COLOURS = {"low": ("#1e7b34", "#e8f5ec"), "intermediate": ("#8a5300", "#fff1d6"), "high": ("#b42318", "#fdecea")}
REPORT_TEXT = {
    "en": {
        "subtitle": "One-year risk from the coronary angiogram",
        "outcome": "Outcome", "result": "Result", "validation": "In validation, exams with this result",
        "overall": "Overall rate", "any": "At least one of these three events", "combined": "Combined risk score",
        "range": {"low": "low: below 0.22", "intermediate": "intermediate: 0.22 to below 0.52", "high": "high: 0.52 or more"},
        "subscores": "Experimental subscores", "score": "Score", "auroc": "Validation AUROC",
        "events": "Validation exams with the event",
    },
    "fr": {
        "subtitle": "Risque à 1 an d'après la coronarographie",
        "outcome": "Événement", "result": "Résultat", "validation": "En validation, examens avec ce résultat",
        "overall": "Taux global", "any": "Au moins un de ces trois événements", "combined": "Score de risque combiné",
        "range": {"low": "faible\u00a0: moins de 0,22", "intermediate": "intermédiaire\u00a0: de 0,22 à moins de 0,52",
                  "high": "élevé\u00a0: 0,52 ou plus"},
        "subscores": "Sous-scores expérimentaux", "score": "Score", "auroc": "AUROC en validation",
        "events": "Examens de validation avec l'événement",
    },
}


class DicomTooLargeError(ValueError):
    pass


def _pixel_options(dicom: pydicom.Dataset) -> dict:
    """The Image Pixel values pydicom sizes its decode buffers from, once they are within the caps."""
    opts = as_pixel_options(dicom)
    try:
        rows = int(opts.get("rows", 0))
        columns = int(opts.get("columns", 0))
        frames = int(opts["number_of_frames"])
        samples = int(opts.get("samples_per_pixel", 1))
        bits = int(opts.get("bits_allocated", 8))
    except (TypeError, ValueError):
        raise DicomTooLargeError("a DICOM instance has unreadable Image Pixel values") from None
    if min(rows, columns, frames, samples, bits) < 0 or (
        rows > MAX_FRAME_ROWS or columns > MAX_FRAME_COLUMNS or frames > MAX_FRAMES
    ):
        raise DicomTooLargeError(
            f"a DICOM instance declares {frames} frames of {rows}x{columns}; at most "
            f"{MAX_FRAMES} frames of {MAX_FRAME_ROWS}x{MAX_FRAME_COLUMNS} are accepted"
        )
    if rows * columns * frames * samples * ((bits + 7) // 8) > MAX_PIXEL_BYTES:
        raise DicomTooLargeError(f"a DICOM instance declares more than {MAX_PIXEL_BYTES} bytes of pixel data")
    return opts


def _inflated_length(raw: bytes, limit: int) -> int:
    """The length dcmread inflates `raw` to: 0 unless it is Deflated Explicit VR Little Endian."""
    fp = BytesIO(raw)
    try:
        read_preamble(fp, False)
        meta = _read_file_meta_info(fp)
    except Exception:
        return 0
    if meta.get("TransferSyntaxUID") != DeflatedExplicitVRLittleEndian:
        return 0
    inflater = zlib.decompressobj(-zlib.MAX_WBITS)
    data, length = fp.read(), 0
    try:
        while data and length <= limit:
            length += len(inflater.decompress(data, 1024 * 1024))
            data = inflater.unconsumed_tail
        if not data:
            length += len(inflater.flush())
    except zlib.error:
        return 0
    if length > limit:
        raise DicomTooLargeError(f"the DICOM instances inflate to more than {MAX_INFLATED_BYTES} bytes")
    return length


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


class CustomPredictionService(BasePredictionService):
    DEFAULT_DATASET_MEAN = [107.3622055053711, 107.3622055053711, 107.3622055053711]
    DEFAULT_DATASET_STD = [34.67802429199219, 34.67802429199219, 34.67802429199219]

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

        state_dict_config = CustomPredictionService.model_config["ModelStateDict"]
        checkpoint_name = state_dict_config["model_path"]
        state_dict_key = state_dict_config.get("state_dict_key", "linear_probing")
        state_dict = torch.load(
            os.path.join("models", checkpoint_name),
            map_location=torch.device("cpu"),
            weights_only=True,
        )[state_dict_key]
        state_dict = {k.replace("module.", ""): v for k, v in state_dict.items()}

        CustomPredictionService.models["video_mil_wrapper"].load_state_dict(state_dict)
        CustomPredictionService.models["video_mil_wrapper"].eval()
        CustomPredictionService.models["video_mil_wrapper"].to(
            "cuda" if torch.cuda.is_available() else "cpu"
        )
        CustomPredictionService.is_initialized = True
        print(f"DeepCORO-MACE loaded. CUDA: {torch.cuda.is_available()}")

    # -- post-processing -------------------------------------------------

    def _postprocess(self, outputs: dict[str, torch.Tensor]) -> dict[str, float]:
        """Convert each binary endpoint logit to a probability."""
        result: dict[str, float] = {}
        for key, value in outputs.items():
            spec = CustomPredictionService._class_mapping.get(key)
            if spec is None:
                raise ValueError(f"Unknown checkpoint head: {key}")
            if spec["task"] != "binary_classification" or spec["head_dim"] != 1:
                raise ValueError(f"Unsupported DeepCORO-MACE head configuration: {key}")
            logit = value.detach().float().reshape(-1)
            if logit.numel() != 1:
                raise ValueError(f"Expected one logit for {key}, received {logit.numel()}")
            result[key] = float(torch.sigmoid(logit[0]))
        return result

    # -- clinical formatting --------------------------------------------

    @staticmethod
    def _camel_case_head(head: str) -> str:
        aliases = {
            "mace_binary": "compositeMace",
            "mace_urgent_revascularization_binary": "urgentRevascularization",
            "mace_non_fatal_mi_binary": "nonFatalMyocardialInfarction",
            "complete_occlusion_coronary_disease_binary": "completeCoronaryOcclusion",
            "mace_cv_death_binary": "cardiovascularDeath",
            "mace_non_fatal_stroke_binary": "nonFatalStroke",
            "mace_heart_failure_hosp_binary": "heartFailureHospitalization",
            "mace_life_threatening_arrhythmia_binary": "lifeThreateningArrhythmia",
            "mace_cardiogenic_shock_binary": "cardiogenicShock",
        }
        return aliases[head]

    def _endpoint_payload(self, head: str, probability: float) -> dict[str, object]:
        spec = CustomPredictionService._class_mapping[head]
        threshold = float(spec["threshold"])
        payload: dict[str, object] = {
            "name": spec["name"],
            "probability": round(float(probability), 3),
            "threshold": threshold,
            "aboveResearchThreshold": bool(probability >= threshold),
        }
        if spec.get("warning"):
            payload["warning"] = spec["warning"]
        return payload

    def _format_predictions(self, preds: dict[str, float]) -> dict[str, object]:
        grouped: dict[str, dict[str, object]] = {"primary": {}, "exploratory": {}}
        for head, spec in CustomPredictionService._class_mapping.items():
            category = spec["category"]
            grouped[category][self._camel_case_head(head)] = self._endpoint_payload(
                head, preds[head]
            )
        return {
            "timeHorizon": "1 year",
            **grouped,
            "thresholdNote": (
                "The 0.5 cutoffs are uncalibrated research thresholds. Probabilities and "
                "threshold flags are not validated clinical risk estimates or diagnoses."
            ),
            # From the stored (rounded) probabilities, so that a reader of the JSON computes the same value.
            "riskScore": risk_score(grouped["primary"]),
        }

    def _risk_score(self, preds: dict[str, float]) -> dict[str, object]:
        return self._format_predictions(preds)["riskScore"]

    def _diagnosis_text(self, preds: dict[str, float]) -> str:
        return line(self._risk_score(preds)["group"], "en")

    def _recommendations(self, preds: dict[str, float]) -> dict[str, object]:
        group = self._risk_score(preds)["group"]
        texts = {lang: f"<strong>{line(group, lang)}.</strong> {evidence(group, lang)}. {CAUTION[lang]}"
                 for lang in ("en", "fr")}
        return {**texts, "presentable": True}

    # -- HTML report -----------------------------------------------------

    def _render_html(self, preds: dict[str, float], lang: str | None = None) -> str:
        """The report in English, or in French for `lang` "fr". Drawn from the JSON numbers only."""
        lang = "fr" if lang == "fr" else "en"
        t = REPORT_TEXT[lang]
        predictions = self._format_predictions(preds)
        score = predictions["riskScore"]
        group = score["group"]
        colour, background = BADGE_COLOURS[group]
        subscores = "".join(
            f"<tr><td>{en if lang == 'en' else fr}</td>"
            f"<td class='num'>{shown_subscore(predictions['primary'][key]['probability'], lang)}</td>"
            f"<td class='num'>{decimals(auroc, 2, lang)}</td>"
            f"<td class='num'>{events} / {VALIDATION_N}</td></tr>"
            for key, (en, fr, auroc, events) in SUBSCORES.items())
        return f"""<!DOCTYPE html><html lang="{lang}"><head><meta charset="utf-8"><title>DeepCORO-MACE</title><style>
body{{font-family:Arial,Helvetica,sans-serif;background:#f6f7f9;color:#1f2933;margin:0;padding:24px}}
.card{{background:#fff;border-radius:10px;max-width:940px;margin:auto;padding:24px 28px;box-shadow:0 1px 3px rgba(0,0,0,.08)}}
h1{{font-size:22px;margin:0 0 4px}} h2{{font-size:16px;margin:22px 0 8px}}
.sub{{color:#52606d;font-size:14px}}
table{{width:100%;border-collapse:collapse;font-size:14px}} th,td{{text-align:left;padding:8px;border-bottom:1px solid #e4e7eb;vertical-align:top}}
th{{background:#f5f7fa}} .num{{font-variant-numeric:tabular-nums;white-space:nowrap}}
.small{{color:#52606d;font-size:12px;margin-top:2px}}
.badge{{display:inline-block;white-space:nowrap;border-radius:999px;padding:3px 10px;font-weight:700;font-size:13px}}
.box{{border-left:4px solid #e08a00;background:#fff6e8;padding:12px 16px;margin-top:18px;font-size:13px}}
</style></head><body><div class="card">
<h1>DeepCORO-MACE</h1><div class="sub">{t["subtitle"]}</div>
<h2>{line(group, lang)}</h2>
<table><tr><th>{t["outcome"]}</th><th>{t["result"]}</th><th>{t["validation"]}</th><th>{t["overall"]}</th></tr>
<tr><td>{t["any"]}<div class="small">{t["combined"]} {shown(score["value"], lang)} ({t["range"][group]})</div></td>
<td><span class="badge" style="color:{colour};background:{background}">{GROUP_NAMES[group][lang]}</span></td>
<td><b>{rate(group, lang)}</b><div class="small">{counts(group, lang)}</div></td>
<td class="num">{percent(VALIDATION_RATE, lang)}<div class="small">{VALIDATION_EVENTS} / {VALIDATION_N}</div></td></tr></table>
<h2>{t["subscores"]}</h2>
<table><tr><th>{t["outcome"]}</th><th>{t["score"]}</th><th>{t["auroc"]}</th><th>{t["events"]}</th></tr>{subscores}</table>
<div class="box">{CAUTION[lang]}</div>
</div></body></html>"""

    # -- report of a stored result ---------------------------------------

    @classmethod
    def report_html(cls, result, lang: str | None = None) -> str:
        """The HTML report of a stored JSON-mode result (`data` of a JSON-mode predict response), identical to
        what HTML-mode predict returns for the same prediction. No model, no weights, no GPU. `lang` "fr" gives the
        same page in French.

        Nothing stored is copied into the page. The stored numbers are checked, then a raw model output is found
        whose JSON output, regenerated by the code that serves predict, is the stored result; the report is
        rendered from that output. A result this model would not have written raises ResultError. A result without
        `riskScore` was stored by 1.0.x: it is checked against what those versions wrote (report_v1) and drawn as
        this version's report."""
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
        first, beyond_predictions = None, None
        for preds in service._stored_candidates(result["predictions"]):
            predictions = service._format_predictions(preds)
            if "riskScore" in result["predictions"]:
                diagnosis, recommendations = service._diagnosis_text(preds), service._recommendations(preds)
            else:
                del predictions["riskScore"]
                diagnosis, recommendations = report_v1.diagnosis_text(preds), report_v1.recommendations(preds)
            regenerated = JsonPredictionResponse(
                diagnosis=diagnosis, predictions=predictions, modelRecommendations=recommendations,
            ).model_dump()
            where = difference(regenerated, result)
            if where is None:
                return service._render_html(preds, lang)
            first = first or where
            if not where.startswith("predictions"):
                beyond_predictions = beyond_predictions or where
        fail(beyond_predictions or first or "predictions", "is not what this model writes for these predictions")

    def _stored_candidates(self, predictions: dict):
        """One raw output per endpoint: a probability that rounds to the stored one and is on the stored side
        of the research threshold."""
        preds: dict[str, float] = {}
        for head, spec in CustomPredictionService._class_mapping.items():
            path = f"predictions.{spec['category']}.{self._camel_case_head(head)}"
            node = member(member(predictions, spec["category"], "predictions"), self._camel_case_head(head),
                          f"predictions.{spec['category']}")
            stored = number(member(node, "probability", path), f"{path}.probability", 0.0, 1.0, 3)
            above = boolean(member(node, "aboveResearchThreshold", path), f"{path}.aboveResearchThreshold")
            options = [p for p in nudged(stored, 3, 0.0, 1.0) if (p >= float(spec["threshold"])) is above]
            if not options:
                fail(f"{path}.aboveResearchThreshold", "does not agree with the probability and threshold")
            preds[head] = options[0]
        yield preds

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
        html = self._render_html(preds)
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
        inflated = 0
        for series_number in request.seriesInstanceImages:
            for instance_number in request.seriesInstanceImages[series_number]:
                b64 = request.seriesInstanceImages[series_number][instance_number]
                if not self._is_valid_base64(b64):
                    continue
                raw = base64.b64decode(b64)
                if not self._is_valid_dicom(raw):
                    continue
                inflated += _inflated_length(raw, MAX_INFLATED_BYTES - inflated)
                try:
                    dicom = pydicom.dcmread(BytesIO(raw))
                except Exception as e:
                    print(f"dcmread failed: {e}")
                    continue
                _pixel_options(dicom)
                dicoms.append(dicom)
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
        # Decoding with the checked options, not the Dataset pixel_array property, also keeps the array off the
        # dataset, which lives for the whole request.
        options = _pixel_options(dicom)
        # The shared helper also checks each encoded frame (RLE segments, JPEG/J2K geometry).
        check_pixel_data(dicom)
        video = pixel_array(dicom, **options)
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
