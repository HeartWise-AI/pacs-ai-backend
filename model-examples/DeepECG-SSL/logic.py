"""DeepECG-SSL: the four WCR (self-supervised DeepECG backbone) heads of DeepECG_Docker on one DICOM ECG waveform.

Per request: the study's DICOM ECG waveforms are read (earliest acquisition first, the first readable one is
scored), the 10 s signal is preprocessed exactly as DeepECG_Docker preprocesses a single ECG
(AnalysisPipeline.preprocess_signals: PTB-XL spectral power scaling, then line-noise peak removal, with
utils/ecg_signal_processor.py vendored unchanged), and the four heads are run: 77 ECG patterns, LVEF <= 40%,
LVEF < 50% and incident atrial fibrillation within 5 years.

DeepECG_Docker scales and cleans a whole batch together (the power factor and the noise peaks come from the
batch's mean spectrum). PACS-AI scores one ECG per request, so the batch is that ECG alone: the output equals
DeepECG_Docker run on the same ECG by itself, not as part of a larger cohort (tests/parity_deepecg_docker.py).
"""
import base64
import json
import math
from dataclasses import dataclass
from io import BytesIO
from typing import Optional

import numpy as np
import pandas as pd
import pydicom
import torch
from pydicom.filereader import _read_file_meta_info, read_preamble
from pydicom.uid import DeflatedExplicitVRLittleEndian

from models.wcr import MODEL_DIRECTORY, WcrHeads, read_config, read_patterns
from report_input import NO_ECG_HTML, NO_ECG_RESULT, difference, fail, member, number, unwrap
from utils.ecg_signal_processor import ECGSignalProcessor
from utils.ecg_waveform import EcgInputError, acquisition_key, is_waveform, read_signal
from utils.genericLogic import BasePredictionService
from utils.http_utils import Config, JsonPredictionResponse, PredictRequest

DECIMALS = 6            # stored precision; flags are read from the stored value
LOW_THRESHOLD = 0.01    # below this cutoff a probability is shown with every stored decimal
PATTERN_HEAD = "wcr_77_classes"
BIOMARKER_COLUMN = "SSL_sens_spec_threshold"   # WCR is the self-supervised (SSL) model
NOTES = (
    "Probabilities are model outputs, not calibrated risks. Positive means probability at or above the threshold. "
    "LVEF and atrial fibrillation thresholds: DeepECG_Docker thresholds/digital_biomarker_final.json, SSL column "
    "(sensitivity/specificity operating points). ECG pattern thresholds: DeepECG_Docker "
    "thresholds/wcr_77_classes_ecg_machine_diagnosis.json (MHI training data, Youden index); a pattern without a "
    "threshold (Brugada) gives a probability only (positive is null). The ECG is scaled and cleaned on its own, "
    "as DeepECG_Docker does for a single ECG."
)
INPUT_DESCRIPTION = "DICOM 12-lead ECG waveform, rhythm group, 10 s at 250 Hz"


def _read_dicom(data: bytes) -> pydicom.Dataset:
    """Read a Part 10 instance, refusing a deflated dataset (dcmread would inflate it with no size limit)."""
    fp = BytesIO(data)
    read_preamble(fp, False)
    if _read_file_meta_info(fp).get("TransferSyntaxUID") == DeflatedExplicitVRLittleEndian:
        raise ValueError("Deflated Explicit VR Little Endian datasets are not accepted")
    fp.seek(0)
    return pydicom.dcmread(fp)


@dataclass(frozen=True)
class Output:
    id: str
    head: str
    label: str
    label_fr: str
    category: Optional[str]
    task: str
    threshold: Optional[float]


def _read_json(name: str) -> dict:
    return json.loads((MODEL_DIRECTORY / name).read_text(encoding="utf-8"))


def output_registry() -> list[Output]:
    """The outputs in report order: the three single-output heads of class_mapping.json, then the 77 patterns."""
    mapping = _read_json("class_mapping.json")
    if list(mapping) != list(read_config()["Checkpoints"]):
        raise ValueError("class_mapping.json and config.json name different heads")
    outputs = []
    for head, spec in mapping.items():
        if spec["task"] != "binary":
            continue
        cutoff = _read_json(spec["thresholds"])[spec["thresholdKey"]][BIOMARKER_COLUMN]
        outputs.append(Output(head, head, spec["name"], spec["nameFr"], None, "binary", float(cutoff)))
    patterns = read_patterns()
    category = {p: c for c, members in patterns["categories"].items() for p in members}
    cutoffs = _read_json(mapping[PATTERN_HEAD]["thresholds"])
    for pattern in patterns["patterns"]:
        value = cutoffs[pattern].get("threshold")
        threshold = None if value is None or (isinstance(value, float) and math.isnan(value)) else float(value)
        outputs.append(Output(pattern, PATTERN_HEAD, pattern, pattern, category[pattern], "multilabel", threshold))
    if len({o.id for o in outputs}) != len(outputs):
        raise ValueError("Two outputs share an id")
    return outputs


def preprocess(signal: np.ndarray) -> np.ndarray:
    """(2500, 12) counts -> (2500, 12) float32, as DeepECG_Docker AnalysisPipeline.preprocess_signals and
    ECGFileHandler.save_ecg_signal (float32) do for a batch of one ECG."""
    processor = ECGSignalProcessor(ref_lead=0)
    frame = pd.DataFrame({"ecg_path": ["ecg"], "ecg_signal": [signal]})
    frame = processor.scale_ecg_signals(df=frame, power_ratio=read_patterns()["ptbxl_power_ratio"])
    frame = processor.clean_and_process_ecg_leads(df=frame, max_workers=4)
    out = np.asarray(frame["ecg_signal"].iloc[0]).astype(np.float32)
    if out.shape != (2500, 12) or not np.isfinite(out).all():
        raise EcgInputError("the preprocessed signal is not a finite 10 s, 12-lead record")
    return out


class CustomPredictionService(BasePredictionService):

    def load_model(self, config: Config):
        if CustomPredictionService.is_initialized:
            return
        device = torch.device("cuda" if torch.cuda.is_available() else "cpu")
        CustomPredictionService.models["wcr"] = WcrHeads(device)
        CustomPredictionService._registry = output_registry()
        CustomPredictionService.is_initialized = True
        print(f"DeepECG-SSL loaded: {len(CustomPredictionService.models['wcr'].heads)} WCR heads, "
              f"{len(CustomPredictionService._registry)} outputs, device {device}")

    def stop_model(self):
        CustomPredictionService.models.pop("wcr", None)
        CustomPredictionService.is_initialized = False
        if torch.cuda.is_available():
            torch.cuda.empty_cache()

    @classmethod
    def registry(cls) -> list[Output]:
        if not hasattr(cls, "_registry"):
            cls._registry = output_registry()
        return cls._registry

    # -- input -------------------------------------------------------------------

    def _decode_dicoms(self, request: PredictRequest) -> list[pydicom.Dataset]:
        dicoms = []
        for instances in (request.seriesInstanceImages or {}).values():
            for b64 in instances.values():
                if not self._is_valid_base64(b64):
                    continue
                raw = base64.b64decode(b64)
                if not self._is_valid_dicom(raw):
                    continue
                try:
                    dicoms.append(_read_dicom(raw))
                except Exception as e:
                    print(f"dcmread failed: {type(e).__name__}")
        return dicoms

    @staticmethod
    def select_signal(dicoms: list[pydicom.Dataset]) -> Optional[tuple[np.ndarray, dict]]:
        """The signal of the earliest readable waveform of the study; None when there is none."""
        for dicom in sorted((d for d in dicoms if is_waveform(d)), key=acquisition_key):
            try:
                return read_signal(dicom)
            except EcgInputError as e:
                print(f"skipped a waveform: {e}")
        return None

    def _run_inference(self, dicoms: list[pydicom.Dataset]) -> Optional[tuple[dict[str, float], dict]]:
        selected = self.select_signal(dicoms)
        if selected is None:
            return None
        signal, record = selected
        try:
            ready = preprocess(signal)
        except EcgInputError as e:
            print(f"skipped a waveform: {e}")
            return None
        outputs = CustomPredictionService.models["wcr"](torch.from_numpy(ready).unsqueeze(0))
        return self._postprocess(outputs), record

    def _postprocess(self, outputs: dict[str, torch.Tensor]) -> dict[str, float]:
        """{output id: probability rounded to DECIMALS}. Flags, text and report read the rounded value the JSON
        stores, so a stored result holds everything needed to draw its report again."""
        patterns = read_patterns()["patterns"]
        result = {}
        for head, values in outputs.items():
            row = values.reshape(-1).tolist()
            if head == PATTERN_HEAD:
                if len(row) != len(patterns):
                    raise ValueError(f"{head} returned {len(row)} outputs, expected {len(patterns)}")
                result.update({p: round(float(v), DECIMALS) for p, v in zip(patterns, row)})
            else:
                if len(row) != 1:
                    raise ValueError(f"{head} returned {len(row)} outputs, expected 1")
                result[head] = round(float(row[0]), DECIMALS)
        return result

    # -- results -----------------------------------------------------------------

    @staticmethod
    def _positive(output: Output, preds: dict[str, float]) -> Optional[bool]:
        return None if output.threshold is None else bool(preds[output.id] >= output.threshold)

    @staticmethod
    def _show_probability(output: Output, value: float) -> str:
        low = output.threshold is not None and output.threshold < LOW_THRESHOLD
        return f"{value:.{DECIMALS if low else 3}f}"

    @staticmethod
    def _show_threshold(output: Output) -> str:
        if output.threshold is None:
            return "&mdash;"
        return f"{output.threshold:.{DECIMALS + 1 if output.threshold < LOW_THRESHOLD else 4}f}"

    def _entry(self, output: Output, preds: dict[str, float]) -> dict:
        return {"id": output.id, "head": output.head, "label": output.label, "category": output.category,
                "task": output.task, "probability": preds[output.id], "threshold": output.threshold,
                "positive": self._positive(output, preds)}

    def _biomarkers(self) -> list[Output]:
        return [o for o in self.registry() if o.head != PATTERN_HEAD]

    def _patterns(self) -> list[Output]:
        return [o for o in self.registry() if o.head == PATTERN_HEAD]

    def _present(self, preds: dict[str, float]) -> list[Output]:
        return [o for o in self._patterns() if self._positive(o, preds)]

    def _diagnosis_text(self, preds: dict[str, float]) -> str:
        parts = [f"{o.label} {'positive' if self._positive(o, preds) else 'negative'} "
                 f"({self._show_probability(o, preds[o.id])}, threshold {self._show_threshold(o)})"
                 for o in self._biomarkers()]
        present = self._present(preds)
        called = len([o for o in self._patterns() if o.threshold is not None])
        parts.append(f"ECG patterns at or above threshold: {len(present)} of {called}")
        return f"DeepECG-SSL: {'; '.join(parts)} | research use only, not a clinical diagnosis"

    def _recommendations(self, preds: dict[str, float]) -> dict:
        positives = [o for o in self._biomarkers() if self._positive(o, preds)]
        if positives:
            en = ("<strong>Above the research threshold: " + ", ".join(o.label for o in positives) + ".</strong> "
                  "Correlate with the clinical picture; an echocardiogram is the reference for LVEF. ")
            fr = ("<strong>Au-dessus du seuil de recherche : " + ", ".join(o.label_fr for o in positives) + ".</strong> "
                  "Corréler avec le tableau clinique ; l'échocardiographie est la référence pour la FEVG. ")
        else:
            en = "<strong>No LVEF or atrial fibrillation output above its research threshold.</strong> This does not exclude disease. "
            fr = "<strong>Aucune sortie FEVG ou fibrillation auriculaire au-dessus de son seuil de recherche.</strong> Cela n'exclut pas une maladie. "
        en += "Research use only: do not change management on the basis of these outputs."
        fr += "Usage en recherche seulement : ne pas modifier la prise en charge sur la base de ces résultats."
        return {"en": en, "fr": fr, "presentable": True}

    def _json_result(self, preds: dict[str, float], record: dict) -> dict:
        return {
            "diagnosis": self._diagnosis_text(preds),
            "predictions": {
                "heads": [self._entry(o, preds) for o in self.registry()],
                "input": {"source": "waveform", "description": INPUT_DESCRIPTION,
                          "samplingFrequencyHz": record["samplingFrequencyHz"]},
                "notes": NOTES,
            },
            "modelRecommendations": self._recommendations(preds),
        }

    # -- HTML report ---------------------------------------------------------------

    @staticmethod
    def _escape(text) -> str:
        return (str(text).replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;").replace('"', "&quot;"))

    def _row(self, output: Output, preds: dict[str, float]) -> str:
        positive = self._positive(output, preds)
        if positive is None:
            result, css = "Probability only / Probabilité seulement", "flag-neg"
        else:
            result = "Positive / Positif" if positive else "Negative / Négatif"
            css = "flag-pos" if positive else "flag-neg"
        label = self._escape(output.label) if output.label == output.label_fr else (
            f"{self._escape(output.label)}<span class=\"translation\" lang=\"fr\">{self._escape(output.label_fr)}</span>")
        return (f"<tr><td>{label}</td><td>{self._show_probability(output, preds[output.id])}</td>"
                f"<td>{self._show_threshold(output)}</td><td class=\"{css}\">{result}</td></tr>")

    def _render_html(self, preds: dict[str, float], record: dict) -> str:
        recs = self._recommendations(preds)
        header = "<tr><th>Output / Sortie</th><th>Probability / Probabilité</th><th>Threshold / Seuil</th><th>Result / Résultat</th></tr>"
        biomarkers = "\n ".join(self._row(o, preds) for o in self._biomarkers())
        present = self._present(preds)
        present_rows = "\n ".join(self._row(o, preds) for o in present) or (
            '<tr><td colspan="4">None / Aucune</td></tr>')
        categories = []
        for name in read_patterns()["categories"]:
            rows = "\n ".join(self._row(o, preds) for o in self._patterns() if o.category == name)
            categories.append(f"<h3>{self._escape(name)}</h3><table>{header}\n {rows}</table>")
        all_patterns = "\n ".join(categories)
        return f"""<!DOCTYPE html>
<html><head><meta charset=\"utf-8\"><title>DeepECG-SSL Report</title>
<style>
 body{{font-family:Segoe UI,Arial,sans-serif;background:#f8f9fa;color:#23303f;padding:24px;}}
 .card{{max-width:900px;margin:0 auto;background:#fff;border-radius:12px;padding:28px;box-shadow:0 4px 12px rgba(0,0,0,.09);}}
 h1{{margin:0 0 6px;font-size:24px}} h2{{font-size:17px;margin:24px 0 8px}} h3{{font-size:15px;margin:16px 0 6px}}
 .subtitle{{color:#687482;margin-bottom:18px}} table{{width:100%;border-collapse:collapse}}
 th,td{{padding:8px;border-bottom:1px solid #e3e7eb;text-align:left}} th{{background:#f4f6f8}}
 .flag-pos{{color:#b03a2e;font-weight:600}} .flag-neg{{color:#1e8449;font-weight:600}}
 .rec{{background:#eaf4ff;border-left:4px solid #3498db;padding:14px 18px;border-radius:6px;margin-top:20px}}
 .rec p,.warn p{{margin:8px 0}} .translation{{display:block;color:#526171;font-size:.94em;margin-top:2px}}
 .warn{{background:#fff4e5;border-left:4px solid #e67e22;padding:14px 18px;border-radius:6px;margin-top:16px}}
 .source{{color:#526171;font-size:.94em;margin-top:12px}} summary{{cursor:pointer;font-weight:600;margin-top:20px}}
</style></head><body><div class=\"card\">
 <h1>DeepECG-SSL</h1>
 <div class=\"subtitle\"><span lang=\"en\">Research outputs from the 12-lead ECG waveform</span>
 <span class=\"translation\" lang=\"fr\">Sorties de recherche dérivées du tracé ECG 12 dérivations</span></div>
 <h2>LVEF and atrial fibrillation / FEVG et fibrillation auriculaire</h2>
 <table>{header}
 {biomarkers}</table>
 <h2>ECG patterns at or above threshold / Anomalies ECG au-dessus du seuil</h2>
 <table>{header}
 {present_rows}</table>
 <details><summary>All 77 ECG patterns / Les 77 anomalies ECG</summary>
 {all_patterns}
 </details>
 <div class=\"source\"><span lang=\"en\">Input: {INPUT_DESCRIPTION} (recorded at {record["samplingFrequencyHz"]} Hz)</span>
 <span class=\"translation\" lang=\"fr\">Entrée : tracé ECG DICOM 12 dérivations, 10 s à 250 Hz (enregistré à {record["samplingFrequencyHz"]} Hz)</span></div>
 <div class=\"rec\"><h2>Research recommendation / Recommandation de recherche</h2>
 <p lang=\"en\">{recs["en"]}</p><p lang=\"fr\">{recs["fr"]}</p></div>
 <div class=\"warn\"><p lang=\"en\"><strong>Research use only — not for clinical decision-making.</strong>
 The probabilities are model outputs, not calibrated risks. Thresholds come from DeepECG_Docker: LVEF and atrial
 fibrillation from its sensitivity/specificity operating points (SSL model), ECG patterns from the Youden index on
 MHI training data. The two LVEF thresholds are low (0.002 and 0.032). No external validation of this service and
 no regulatory clearance.</p>
 <p lang=\"fr\"><strong>Usage en recherche seulement — non destiné à la prise de décision clinique.</strong>
 Les probabilités sont des sorties du modèle et non des risques étalonnés. Les seuils viennent de DeepECG_Docker :
 FEVG et fibrillation auriculaire à partir de ses points de fonctionnement sensibilité/spécificité (modèle SSL),
 anomalies ECG par l'indice de Youden sur les données d'entraînement de l'ICM. Les deux seuils de FEVG sont bas
 (0,002 et 0,032). Aucune validation externe de ce service et aucune autorisation réglementaire.</p></div>
</div></body></html>"""

    # -- report of a stored result -------------------------------------------------

    @classmethod
    def report_html(cls, result) -> str:
        """The HTML report of a stored JSON-mode result, identical to what HTML-mode predict returns for the same
        prediction. No model, no GPU. The whole result is regenerated from the stored probabilities and must equal
        the stored one, or ResultError is raised; nothing stored is copied into the page."""
        result = unwrap(result)
        if not result["predictions"]:
            if difference(NO_ECG_RESULT, result) is not None:
                fail("predictions", "is empty but the result is not the no-ECG answer")
            return NO_ECG_HTML
        service = cls()
        predictions = result["predictions"]
        record_in = member(predictions, "input", "predictions")
        fs = number(member(record_in, "samplingFrequencyHz", "predictions.input"),
                    "predictions.input.samplingFrequencyHz", 250, 100000, 0)
        record = {"samplingFrequencyHz": int(fs)}
        entries = member(predictions, "heads", "predictions")
        registry = service.registry()
        if not isinstance(entries, list) or len(entries) != len(registry):
            fail("predictions.heads", f"must list the {len(registry)} outputs of this model")
        preds = {}
        for k, (entry, output) in enumerate(zip(entries, registry)):
            if member(entry, "id", f"predictions.heads[{k}]") != output.id:
                fail(f"predictions.heads[{k}].id", "is not the output this model writes there")
            preds[output.id] = number(member(entry, "probability", f"predictions.heads[{k}]"),
                                      f"predictions.heads[{k}].probability", 0.0, 1.0, DECIMALS)
        regenerated = JsonPredictionResponse(**service._json_result(preds, record)).model_dump()
        where = difference(regenerated, result)
        if where is not None:
            fail(where, "is not what this model writes for these predictions")
        return service._render_html(preds, record)

    # -- handlers ------------------------------------------------------------------

    async def _handle_json_output(self, request: PredictRequest):
        outputs = self._run_inference(self._decode_dicoms(request))
        if outputs is None:
            return json.loads(json.dumps(NO_ECG_RESULT))
        preds, record = outputs
        return self._json_result(preds, record)

    async def _handle_html_output(self, request: PredictRequest):
        outputs = self._run_inference(self._decode_dicoms(request))
        html = NO_ECG_HTML if outputs is None else self._render_html(*outputs)
        return {"htmlBase64": base64.b64encode(html.encode("utf-8")).decode("utf-8")}
