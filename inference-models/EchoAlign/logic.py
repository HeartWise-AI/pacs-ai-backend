"""EchoAlign inference for PACS-AI (CC BY-NC 4.0).

EchoAlign (Aly, Taratynova, Mecharbat, Sandler, Sokol, Penn, Maier-Hein, Saeed, Yaqub;
MBZUAI BioMedIA with iCardio.ai and DKFZ; arXiv:2611.27517) encodes each echo clip with a
TimeSformer, pools every clip of the study with its study transformer into 13 vectors (global
plus 12 cardiac structures), projects them to an 832-number PCA embedding and applies the 53
linear probes the authors released. No view classifier is needed.

Pipeline per request: DICOM instances -> skip non-US/TEE (and still images unless
instance_selection is "all") -> per clip 16 frames at 24 fps, ultrasound-region crop, square pad,
224 px -> clip vectors -> study outputs, plus per-clip outputs (each clip pooled alone).
"""
from __future__ import annotations

import base64
import gc
import html
import json
import os
import re
import tempfile
import time
from io import BytesIO
from typing import Any, Dict, Iterator, List, Optional, Tuple

import numpy as np
import torch
import yaml
from pydicom.multival import MultiValue
from scipy.special import expit, softmax

from models.echoalign import EchoAlign, load_echo
from models.echoalign.loader import read_dicom
from models.echoalign.pooling import pool_studies
from utils.fast_request import decode_base64
from utils.genericLogic import BasePredictionService
from utils import echo_report
from utils.echo_sr import build_result_from_datasets, is_sr_dataset
from utils.html_parser import HTMLParser, not_assessed_page
from utils.http_utils import Config, PredictRequest

MODEL_KEY = "echoalign"
# Memory/runtime guard for automatic runs: a study with more usable clips is skipped with a reason.
MAX_CLIPS = int(os.environ.get("ECHOALIGN_MAX_CLIPS", "200"))
ATTRIBUTION = (
    "EchoAlign by Aly, Taratynova, Mecharbat, Sandler, Sokol, Penn, Maier-Hein, Saeed and Yaqub "
    "(MBZUAI BioMedIA, iCardio.ai, DKFZ), arXiv:2611.27517, github.com/BioMedIA-MBZUAI/EchoAlign. "
    "Weights CC BY-NC 4.0."
)
KEY_HEADS = [
    "aortic_stenosis_classification", "aortic_stenosis_grade", "transaortic_peak_velocity",
    "transaortic_mean_gradient", "transaortic_peak_gradient", "aortic_valve_replacement",
    "ejection_fraction", "lv_systolic_dysfunction", "lv_systolic_dysfunction_grade",
    "aortic_regurgitation", "aortic_regurgitation_grade", "mitral_regurgitation_classification",
    "mitral_regurgitation_grade", "tricuspid_regurgitation_classification", "tricuspid_regurgitation_grade",
]
UNITS = {"transaortic_peak_velocity": "m/s", "transaortic_mean_gradient": "mmHg", "transaortic_peak_gradient": "mmHg",
         "ejection_fraction": "%", "aortic_root_dimension": "cm", "lavi": "mL/m2", "pa_pressure": "mmHg", "rvsp": "mmHg"}
# Ordinal head -> grade names key in grades.yaml.
GRADE_KEY = {
    "aortic_stenosis_grade": "aortic_stenosis", "aortic_regurgitation_grade": "aortic_regurgitation",
    "mitral_regurgitation_grade": "mitral_regurgitation", "tricuspid_regurgitation_grade": "tricuspid_regurgitation",
    "lv_systolic_dysfunction_grade": "lv_systolic_dysfunction", "la_enlargement_grade": "la_enlargement",
    "lv_diastolic_dysfunction_grade": "lv_diastolic_dysfunction", "lv_enlargement_grade": "lv_enlargement",
    "lvh_grade": "lvh", "mitral_calcification_grade": "mitral_calcification",
    "pulmonary_hypertension_grade": "pulmonary_hypertension",
}
ZERO_SHOT = ["aortic_stenosis", "aortic_regurgitation", "mitral_regurgitation", "tricuspid_regurgitation",
             "lv_systolic_dysfunction"]


# Same transesophageal markers as PanEcho: study/series descriptions (English and French; ETT is TTE)
# and TEE probe names in TransducerData (e.g. Philips X8-2t, X7-2t; GE 6VT-D, 9VT-D).
_TEE_DESCRIPTION = re.compile(r"\bTEE\b|\bETO\b|TRANS[- ]?O?ESOPH|TRANSESOPH|TRANSOESOPH", re.IGNORECASE)
_TEE_TRANSDUCER = re.compile(r"^(X\d+[-_]\d+T|\d+VT(-D)?|.*TEE.*)$", re.IGNORECASE)


def is_tee(ds) -> bool:
    """True when the clip's headers say it was acquired transesophageally."""
    for keyword in ("StudyDescription", "SeriesDescription", "ProtocolName"):
        value = str(getattr(ds, keyword, "") or "")
        if value and _TEE_DESCRIPTION.search(value):
            return True
    transducer = getattr(ds, "TransducerData", None)
    if transducer:
        first = transducer[0] if isinstance(transducer, (list, tuple, MultiValue)) else str(transducer).split("\\")[0]
        if _TEE_TRANSDUCER.match(str(first).strip()):
            return True
    return False


def frame_count(ds) -> int:
    try:
        return max(1, int(getattr(ds, "NumberOfFrames", 1) or 1))
    except (TypeError, ValueError):
        return 1


def select_reason(ds, selection: str) -> Optional[str]:
    """Why an instance is not used, or None when it is used."""
    if str(getattr(ds, "Modality", "")) != "US" or not hasattr(ds, "Rows"):
        return "non_image"
    if is_tee(ds):
        return "tee"
    if selection != "all" and frame_count(ds) <= 1:
        return "single_frame"
    return None


def apply_head(x: np.ndarray, name: str, meta: Dict[str, Any], heads: Dict[str, np.ndarray],
               grades: Dict[str, Any]) -> Dict[str, Any]:
    """One released linear probe on the 832-number PCA study embedding (HF model card recipe)."""
    info = meta[name]
    z = (x - heads[f"{name}/mean"]) / heads[f"{name}/scale"]
    coef, intercept = heads[f"{name}/coef"], heads[f"{name}/intercept"]
    if info["mode"] == "classification":
        p = float(expit(z @ coef + intercept))
        threshold = float(info.get("threshold", 0.5))
        return {"type": "classification", "probability": round(p, 4), "threshold": round(threshold, 4),
                "called": bool(p >= threshold)}
    if info["mode"] == "ordinal":
        logits = np.atleast_1d(z @ coef.T + intercept)
        p = softmax(logits) if len(logits) > 1 else np.array([1 - expit(logits[0]), expit(logits[0])])
        k = int(info["n_classes"])
        grade = int(np.searchsorted(np.asarray(info["cuts"], float), p @ np.arange(k), side="right"))
        if "boundary_thresholds" in info:
            reached = [j for j in range(1, k) if p[j:].sum() >= info["boundary_thresholds"][j - 1]]
            grade = max(reached) if reached else 0
        names = (grades.get(GRADE_KEY.get(name, ""), {}) or {}).get("grades") or [str(i) for i in range(k)]
        return {"type": "ordinal", "probabilities": {names[i]: round(float(p[i]), 4) for i in range(k)},
                "expectedGrade": round(float(p @ np.arange(k)), 3), "grade": names[grade], "gradeIndex": grade}
    out = {"type": "regression", "value": round(float(z @ coef + intercept), 3)}
    if name in UNITS:
        out["unit"] = UNITS[name]
    return out


class StudyTooLarge(ValueError):
    """The study exceeds the size limits of this model; it is skipped, not failed."""


def skip_result(code: str, message: str, skipped: Optional[Dict[str, int]] = None,
                selection: str = "multiframe") -> Dict[str, Any]:
    """A study the model does not run on: a successful result that says why (as PanEcho 1.2.x),
    so that ingestion records it instead of retrying and failing."""
    return {
        "attribution": ATTRIBUTION, "license": "CC BY-NC 4.0",
        "skipReason": code, "skipMessage": f"Not run: {message}", "instanceSelection": selection,
        "clipsUsed": 0, "skipped": skipped or {}, "summary": {}, "keyHeads": {}, "allHeads": {},
        "zeroShotScores": {}, "perClip": [], "seconds": 0.0,
    }


# What this model writes in ``skipMessage`` (0.1.4 and later).
SKIP_MESSAGES = {
    "TEE_NOT_SUPPORTED": r"Not run: transesophageal echo \(TEE\) is not supported",
    "NO_VIDEO_CLIPS": "Not run: no usable transthoracic echo clips in the study",
    "STUDY_TOO_LARGE": r"Not run: (more than \d+ usable clips \(limit of this (research )?model\)"
                       r"|request of [\d.]+ GiB exceeds the \d+ GiB limit of this (research )?model)",
}


def known_skip_message(result: Dict[str, Any]) -> str:
    """The stored message when it is one of this model for the stored reason. The page draws no other text of a result."""
    code, message = str(result.get("skipReason")), result.get("skipMessage")
    if isinstance(message, str) and re.fullmatch(SKIP_MESSAGES.get(code, "(?!)"), message):
        return message
    return "Not run"


class CustomPredictionService(BasePredictionService):
    models: Dict[str, Any] = {}
    is_initialized: bool = False

    def load_model(self, config: Config):
        if CustomPredictionService.is_initialized:
            return
        cfg = config.models[MODEL_KEY]
        model = EchoAlign(cfg.weights_path)
        CustomPredictionService.models[MODEL_KEY] = model
        CustomPredictionService.meta = json.load(open(cfg.heads_meta_path))
        CustomPredictionService.heads = dict(np.load(cfg.heads_path))
        CustomPredictionService.grades = yaml.safe_load(open(cfg.grades_path))
        prompts = yaml.safe_load(open(cfg.prompts_path))
        CustomPredictionService.zero_shot_text = {
            k: (model.encode_text(prompts[k]["positive"]), model.encode_text(prompts[k]["negative"]),
                prompts[k].get("output", "global"))
            for k in ZERO_SHOT if k in prompts
        }
        CustomPredictionService.batch_size = max(1, int(cfg.clip_batch_size))
        CustomPredictionService.default_selection = cfg.instance_selection
        CustomPredictionService.is_initialized = True
        print("EchoAlign loaded (CC BY-NC 4.0)")

    def stop_model(self):
        CustomPredictionService.models.clear()
        CustomPredictionService.is_initialized = False
        gc.collect()
        if torch.cuda.is_available():
            torch.cuda.empty_cache()

    # ---------- inputs ----------
    @staticmethod
    def _iter_instances(request: PredictRequest) -> Iterator[Tuple[str, str, bytes]]:
        resolve = getattr(request, "payload", lambda value: value)
        images = request.seriesInstanceImages or {}
        for series in list(images):
            for instance in list(images[series]):
                value = images[series][instance]
                if isinstance(value, dict):
                    value = value.get("image", value)
                data = decode_base64(resolve(value)) if isinstance(value, str) else base64.b64decode(value)
                images[series][instance] = None  # let the payload go while we work
                if data is None:
                    continue
                yield str(series), str(instance), data
        release = getattr(request, "release_payloads", None)
        if release is not None:
            release()

    def _study_outputs(self, g: np.ndarray, c: np.ndarray) -> Tuple[Dict[str, Any], Dict[str, float]]:
        model = self.models[MODEL_KEY]
        study = pool_studies(model.pooler, g, c, group_index=[0] * len(g))[0]
        x = model.pca_embedding(study, "study")
        heads = {n: apply_head(x, n, self.meta, self.heads, self.grades) for n in self.meta if not n.startswith("_")}
        zs = {}
        for k, (pos, neg, slot) in self.zero_shot_text.items():
            i = 0 if slot in (None, "global") else model.structures.index(slot) + 1
            v = study[i] / max(float(np.linalg.norm(study[i])), 1e-12)
            zs[k] = round(float((pos @ v).mean() - (neg @ v).mean()), 4)
        return heads, zs

    def _run_inference(self, request: PredictRequest) -> Dict[str, Any]:
        started = time.time()
        meta = request.additionalMetadata or {}
        selection = str(meta.get("instanceSelection", self.default_selection)).lower()
        model = self.models[MODEL_KEY]
        skipped = {"invalid": 0, "non_image": 0, "tee": 0, "single_frame": 0}
        self._request_sr_datasets: List[Any] = []
        self._request_sex: Optional[str] = None
        G: List[np.ndarray] = []
        C: List[np.ndarray] = []
        clips: List[Dict[str, Any]] = []
        batch, labels = [], []
        too_large = False

        def flush():
            if batch:
                g, c = model.encode_clips(torch.stack(batch))
                G.extend(g); C.extend(c); clips.extend(labels)
                batch.clear(); labels.clear()

        with tempfile.TemporaryDirectory() as tmp:
            path = os.path.join(tmp, "clip.dcm")
            for series, instance, data in self._iter_instances(request):
                try:
                    ds = read_dicom(BytesIO(data), stop_before_pixels=True)
                except Exception:
                    skipped["invalid"] += 1
                    continue
                if self._request_sex is None and getattr(ds, "PatientSex", None):
                    self._request_sex = echo_report.normalize_sex(ds.PatientSex)
                if is_sr_dataset(ds):
                    # Report-only input (0.1.6): the sonographer's measurements, never sent to the model.
                    # Not a refused clip: a transesophageal study with an SR is still TEE_NOT_SUPPORTED.
                    self._request_sr_datasets.append(ds)
                    continue
                reason = select_reason(ds, selection)
                if reason:
                    skipped[reason] += 1
                    continue
                if len(labels) + len(clips) >= MAX_CLIPS:
                    too_large = True  # the other instances are still looked at: an SR can come after the clips
                    continue
                with open(path, "wb") as handle:
                    handle.write(data)
                del data
                try:
                    batch.append(load_echo(path))
                except Exception as exc:
                    print(f"EchoAlign: undecodable clip skipped ({type(exc).__name__})")
                    skipped["invalid"] += 1
                    continue
                labels.append({"series": series, "instance": instance, "frames": frame_count(ds),
                               "seriesNumber": getattr(ds, "SeriesNumber", None) and int(ds.SeriesNumber),
                               "instanceNumber": getattr(ds, "InstanceNumber", None) and int(ds.InstanceNumber)})
                if len(batch) >= self.batch_size:
                    flush()
            if too_large:
                raise StudyTooLarge(f"Study skipped: more than {MAX_CLIPS} usable clips (limit of this model)")
            flush()
        if not G:
            only_tee = skipped["tee"] > 0 and not any(skipped[k] for k in ("non_image", "single_frame", "invalid"))
            code = "TEE_NOT_SUPPORTED" if skipped["tee"] > 0 and only_tee else "NO_VIDEO_CLIPS"
            message = ("transesophageal echo (TEE) is not supported" if code == "TEE_NOT_SUPPORTED"
                       else "no usable transthoracic echo clips in the study")
            return skip_result(code, message, skipped, selection)
        g, c = np.asarray(G, np.float32), np.asarray(C, np.float32)
        heads, zs = self._study_outputs(g, c)
        per_clip = []
        for k, label in enumerate(clips):
            h, _ = self._study_outputs(g[k:k + 1], c[k:k + 1])
            per_clip.append({**label,
                             "aorticStenosisProbability": h["aortic_stenosis_classification"]["probability"],
                             "aorticStenosisSevereProbability": h["aortic_stenosis_grade"]["probabilities"].get("severe"),
                             "avPeakVelocity": h["transaortic_peak_velocity"]["value"],
                             "ejectionFraction": h["ejection_fraction"]["value"]})
        asg = heads["aortic_stenosis_grade"]
        summary = {
            "aorticStenosis": {
                "moderateOrSevereProbability": heads["aortic_stenosis_classification"]["probability"],
                "moderateOrSevereCalled": heads["aortic_stenosis_classification"]["called"],
                "grade": asg["grade"],
                "gradeProbabilities": asg["probabilities"],
                "severeProbability": asg["probabilities"].get("severe"),
                "avPeakVelocity": heads["transaortic_peak_velocity"]["value"],
                "meanGradient": heads["transaortic_mean_gradient"]["value"],
                "peakGradient": heads["transaortic_peak_gradient"]["value"],
            },
            "ejectionFraction": heads["ejection_fraction"]["value"],
            "regurgitation": {k: heads[f"{k}_grade"]["grade"]
                              for k in ("aortic_regurgitation", "mitral_regurgitation", "tricuspid_regurgitation")},
        }
        return {
            "attribution": ATTRIBUTION, "license": "CC BY-NC 4.0", "instanceSelection": selection, "clipsUsed": len(clips), "skipped": skipped,
            "summary": summary, "keyHeads": {k: heads[k] for k in KEY_HEADS}, "allHeads": heads,
            "zeroShotScores": zs, "perClip": per_clip, "seconds": round(time.time() - started, 1),
        }

    # ---------- outputs ----------
    @staticmethod
    def diagnosis(result: Dict[str, Any]) -> str:
        if result.get("skipReason"):
            return result.get('skipMessage') or 'Not run'
        a = result["summary"]["aorticStenosis"]
        return (f"AS grade {a['grade']} (P severe {a['severeProbability']:.2f}, "
                f"P moderate or severe {a['moderateOrSevereProbability']:.2f}); AV Vmax estimate "
                f"{a['avPeakVelocity']:.2f} m/s; MG estimate {a['meanGradient']:.0f} mmHg; "
                f"LVEF {result['summary']['ejectionFraction']:.0f}%")

    @staticmethod
    def structured_report(result: Dict[str, Any], measured: Optional[Dict[str, Any]] = None,
                          sex: Optional[str] = None, earlier_wording: bool = False, earlier_rows: bool = False,
                          **said) -> Optional[Dict[str, Any]]:
        """Structured echo report (utils/echo_report.py, shared with PanEcho, the viewer and CardioAgent).

        Presentation only: an error never fails the prediction. Measurements that cannot be read do not hide the
        findings of the model. None when no report could be built: ``echo_report.not_assessed`` takes its place.
        ``said``: the ``diagnosis`` stored with the result, which must say the same."""
        attempts = [(measured, earlier_wording)]
        if measured is not None and measured is not echo_report.MEASURED_NOT_READ:
            # Without them the report says so; the earlier wording has no sentence for it.
            attempts.append((echo_report.MEASURED_NOT_READ, False))
        for values, earlier in attempts:
            try:
                report = echo_report.build_report(echo_report.MODEL_ECHOALIGN, {"predictions": result, **said}, values, sex,
                                                  earlier_wording=earlier, earlier_rows=earlier_rows)
                if echo_report.assessed(report):
                    return report
            except Exception as e:
                print(f"structured report failed: {type(e).__name__}: {e}")
        return None

    @staticmethod
    def render_html(result: Dict[str, Any], measured: Optional[Dict[str, Any]] = None, sex: Optional[str] = None,
                    earlier_wording: bool = False, report: Optional[Dict[str, Any]] = None,
                    not_assessed: Optional[Dict[str, Any]] = None, earlier_rows: bool = False, **said) -> str:
        """The HTML page; ``report`` or ``not_assessed`` is what is stored with the result, drawn as it is."""
        extra = ATTRIBUTION
        if result.get("skipReason"):
            extra = f"{known_skip_message(result)}. {ATTRIBUTION}"
        if report is None and not_assessed is None:
            report = CustomPredictionService.structured_report(result, measured, sex, earlier_wording, earlier_rows, **said)
            if report is None:
                not_assessed = echo_report.not_assessed(echo_report.MODEL_ECHOALIGN, {"predictions": result, **said}, sex)
        return HTMLParser.generate_detection_results({
            "report": report, "notAssessed": not_assessed, "modelLabel": "EchoAlign", "extraNote": extra,
        })

    @staticmethod
    def prediction_html(result: Dict[str, Any], *args, **kwargs) -> str:
        """``render_html`` for a prediction. When the page cannot be drawn, or its last check refuses it: the page that
        says "not assessed", not an error in place of a page."""
        try:
            return CustomPredictionService.render_html(result, *args, **kwargs)
        except Exception as e:
            print(f"HTML report failed: {type(e).__name__}: {e}")
            return not_assessed_page("EchoAlign", ATTRIBUTION)

    def _request_measured(self) -> Optional[Dict[str, Any]]:
        datasets = getattr(self, "_request_sr_datasets", None) or []
        if not datasets:
            return None
        try:
            return build_result_from_datasets(datasets)
        except Exception as e:  # the report must never fail the prediction
            print(f"echo SR parsing failed: {type(e).__name__}: {e}")
            return echo_report.MEASURED_NOT_READ

    def _guarded_inference(self, request: PredictRequest) -> Dict[str, Any]:
        try:
            return self._run_inference(request)
        except StudyTooLarge as exc:
            return skip_result("STUDY_TOO_LARGE", str(exc).replace("Study skipped: ", ""))

    async def _handle_json_output(self, request: PredictRequest):
        result = self._guarded_inference(request)
        sex = getattr(self, "_request_sex", None)
        report = self.structured_report(result, self._request_measured(), sex)
        return {
            "predictions": result,
            # Null when it could not be built: an empty report would read as "nothing flagged" to its readers.
            "structuredReport": report,
            "reportNotAssessed": None if report is not None else echo_report.not_assessed(
                echo_report.MODEL_ECHOALIGN, {"predictions": result}, sex),
            "diagnosis": self.diagnosis(result),
            "modelRecommendations": {"en": ATTRIBUTION, "fr": ATTRIBUTION, "presentable": False},
        }

    async def _handle_html_output(self, request: PredictRequest):
        result = self._guarded_inference(request)
        html_page = self.prediction_html(result, self._request_measured(), getattr(self, "_request_sex", None))
        return {"htmlBase64": base64.b64encode(html_page.encode("utf-8")).decode("ascii")}
