import base64
import dataclasses
import json
import os
from dataclasses import dataclass
from io import BytesIO
from pathlib import Path
from typing import Optional

import pydicom
from pydicom.filereader import _read_file_meta_info, read_preamble
from pydicom.uid import DeflatedExplicitVRLittleEndian
import torch
from models.dinov3_heads import SharedTrunkClassifiers, load_state_dict
from models import dinov3_bank
from models.probes import Probe, discover_probes
from report_input import NO_ECG_HTML, NO_ECG_RESULT, difference, fail, member, number, unwrap
from utils.ecg_inputs import EcgInputError, EcgPage, ecg_page, order_candidates
from utils.genericLogic import BasePredictionService
from utils.http_utils import Config, JsonPredictionResponse, PredictRequest
from utils.image_preprocessing import preprocess_ecg_image

MODEL_DIRECTORY = os.path.join(os.path.dirname(os.path.abspath(__file__)), "models")
PRIMARY_HEAD = "aco"
DECIMALS = 6          # stored precision; flags are read from the stored value (see _postprocess)
LOW_THRESHOLD = 0.01  # below this cutoff a 3-decimal display cannot show which side of it a probability is
SOURCE_LABELS = {
    "waveform": {
        "en": "DICOM 12-lead waveform, drawn with the training renderer",
        "fr": "Tracé DICOM 12 dérivations, dessiné avec le moteur de rendu de l'entraînement",
    },
    "pdf": {
        "en": "Vector ECG PDF, traces redrawn with the training renderer",
        "fr": "ECG PDF vectoriel, tracés redessinés avec le moteur de rendu de l'entraînement",
    },
    "image": {
        "en": "ECG image used as is (not the training layout; least validated input)",
        "fr": "Image d'ECG utilisée telle quelle (hors format d'entraînement ; entrée la moins validée)",
    },
}
THRESHOLD_NOTE = (
    "Probabilities are model outputs, not calibrated risks. Each threshold is the Youden point of its "
    "validation set; an output without a threshold gives a probability only (positive is null). An output "
    "with applicableWhen is only interpreted when that output is positive. The 77 ECG patterns are called "
    "with the threshold set named in thresholdSet: present at or above threshold (F1-max), possible at or "
    "above possibleThreshold (sensitivity 0.90 with a floor; only for the patterns listed in the threshold set, "
    "otherwise null), otherwise not called; a pattern with too few validation "
    "positives to calibrate stays probability only."
)
# The note of versions <= 1.5.1, which wrote no pattern calls: their stored results are redrawn with it.
LEGACY_THRESHOLD_NOTE = THRESHOLD_NOTE.split(" The 77 ECG patterns")[0]
CALL_FIELDS = ("called", "possibleThreshold", "thresholdSet", "calibration")
CALIBRATION_FILE = "ecg77_thresholds.json"   # per-class cutoffs of the 77-pattern probe (models/, in git)
CALL_LABELS = {
    "present": ("Present", "Présent"),
    "possible": ("Possible", "Possible"),
    "not called": ("Not called", "Non retenu"),
}


@dataclass(frozen=True)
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


class HeadSpec:
    """One reported output: a fine-tuned head, or one output of a frozen linear-probe head."""
    id: str                    # output name (DeepECG_Docker head.json "outputs"; class_mapping key)
    head: str                  # head key: class_mapping key or probe folder name
    label: str
    description: str
    task: str                  # binary | multilabel
    kind: str                  # fine-tuned | linear-probe
    threshold: Optional[float]
    applies_when: Optional[str] = None
    # Per-source cutoffs of a calibrated output (the 77 patterns): {source: Cutoffs}. None: ``threshold`` holds.
    calibration: Optional[dict] = None
    calibration_status: Optional[str] = None   # calibrated | too few to calibrate | None (not in the set)


@dataclass(frozen=True)
class Cutoffs:
    """A calibrated output's cutoffs for one input source: present (F1-max) and possible (sensitivity 0.90),
    None when the pattern has no possible band (not in possible_band_classes, or the cutoff is not below present)."""
    set: str
    present: float
    possible: Optional[float]


def _read_json(name: str) -> dict:
    with open(os.path.join(MODEL_DIRECTORY, name)) as fp:
        return json.load(fp)


def read_calibration(path: Optional[str] = None) -> dict:
    """{probe key: {output: (status, {source: Cutoffs} or None)}} from models/ecg77_thresholds.json (or path).

    The file names one or more threshold sets (``sets``: {set: {"classes": {output: {...}}}}) and which set each
    input source reads (``sources``: {waveform|pdf|image: set}). A class is either calibrated (``present``
    cutoff, plus the reference ``at_sens90`` operating point) or ``too few to calibrate`` (no cutoff: probability
    only).

    The possible band is set by two values of each set (data, chosen by the model owner):
    ``possible_band_classes`` (the outputs that have one; [] = no band at all) and ``possible_min_probability``
    (null or a floor). For a listed output, possible = max(at_sens90 threshold, floor) when that is below
    ``present``; otherwise, and for every unlisted output, there is no band. A class may not carry its own
    ``possible`` key: the band comes from the two set values only."""
    path = path or os.path.join(MODEL_DIRECTORY, CALIBRATION_FILE)
    name = os.path.basename(path)
    with open(path) as fp:   # shipped in git with the code: a missing file fails the start, not silently
        doc = json.load(fp)
    sources, sets = doc["sources"], doc["sets"]
    if set(sources) != set(SOURCE_LABELS):
        raise ValueError(f"{name}: sources must name a threshold set for each of {sorted(SOURCE_LABELS)}")
    unknown = sorted(set(sources.values()) - set(sets))
    if unknown:
        raise ValueError(f"{name}: unknown threshold set(s) {unknown}")
    classes = {k: v["classes"] for k, v in sets.items()}
    names = {frozenset(c) for c in classes.values()}
    if len(names) != 1:
        raise ValueError(f"{name}: every threshold set must cover the same outputs")
    band, floor = {}, {}
    for set_name, entry in sets.items():
        listed = entry["possible_band_classes"]
        if not isinstance(listed, list) or len(set(listed)) != len(listed) or not set(listed) <= set(classes[set_name]):
            raise ValueError(f"{name}: possible_band_classes of set {set_name} must list distinct outputs of the set")
        if any(classes[set_name][o]["status"] != "calibrated" for o in listed):
            raise ValueError(f"{name}: possible_band_classes of set {set_name} lists an uncalibrated output")
        band[set_name] = set(listed)
        minimum = entry["possible_min_probability"]
        if minimum is not None and (isinstance(minimum, bool) or not 0.0 <= float(minimum) < 1.0):
            raise ValueError(f"{name}: possible_min_probability of set {set_name} must be null or in [0, 1)")
        floor[set_name] = 0.0 if minimum is None else float(minimum)
    result: dict[str, tuple[str, Optional[dict]]] = {}
    for output in next(iter(classes.values())):
        statuses = {classes[s][output]["status"] for s in sources.values()}
        if len(statuses) != 1:
            raise ValueError(f"{name}: {output} is calibrated in one set and not in another")
        status = statuses.pop()
        if status == "too few to calibrate":
            result[output] = (status, None)
            continue
        if status != "calibrated":
            raise ValueError(f"{name}: {output} has unknown status {status!r}")
        cutoffs = {}
        for source, set_name in sources.items():
            entry = classes[set_name][output]
            if "possible" in entry:
                raise ValueError(f"{name}: {output} carries its own possible cutoff; the band comes from "
                                 f"possible_band_classes and possible_min_probability of set {set_name}")
            present = float(entry["present"])
            if not 0.0 < present < 1.0:
                raise ValueError(f"{name}: {output} needs 0 < present < 1 in set {set_name}")
            possible = None
            if output in band[set_name]:
                candidate = max(float(entry["at_sens90"]["threshold"]), floor[set_name])
                if not 0.0 < candidate:
                    raise ValueError(f"{name}: {output} has a possible cutoff of 0 in set {set_name}")
                possible = candidate if candidate < present else None
            cutoffs[source] = Cutoffs(set_name, present, possible)
        result[output] = (status, cutoffs)
    return {doc["head"]: result}


def head_registry(probes: list[Probe], calibration: Optional[dict] = None) -> list[HeadSpec]:
    """Every output of the service, in report order: the fine-tuned heads of class_mapping.json,
    then the outputs of each probe head (folders sorted by name). Outputs of the calibrated probe
    (models/ecg77_thresholds.json) carry their per-source cutoffs."""
    specs = [
        HeadSpec(head, head, spec["name"], spec.get("description", ""), "binary", "fine-tuned",
                 float(spec["threshold"]), spec.get("applies_when"))
        for head, spec in _read_json("class_mapping.json").items()
    ]
    calibration = read_calibration() if calibration is None else calibration
    unknown = sorted(set(calibration) - {p.key for p in probes})
    if probes and unknown:
        raise ValueError(f"{CALIBRATION_FILE} calibrates the unknown probe head(s) {unknown}")
    for probe in probes:
        task = ("binary" if len(probe.outputs) == 1
                else "multiclass" if probe.activation == "softmax" else "multilabel")
        calibrated = calibration.get(probe.key)
        if calibrated is not None:
            if set(calibrated) != set(probe.outputs):
                raise ValueError(f"{CALIBRATION_FILE} does not cover exactly the outputs of {probe.key}")
            if probe.thresholds:
                raise ValueError(f"{probe.key} has its own thresholds and a calibration file")
        for output in probe.outputs:
            status, cutoffs = calibrated[output] if calibrated is not None else (None, None)
            specs.append(HeadSpec(output, probe.key, output, probe.task, task, "linear-probe",
                                  probe.thresholds.get(output), calibration=cutoffs,
                                  calibration_status=status))
    ids = [s.id for s in specs]
    if len(set(ids)) != len(ids):
        raise ValueError("Two outputs share an id")
    if {p.key for p in probes} & {s.head for s in specs if s.kind == "fine-tuned"}:
        raise ValueError("A probe head folder has the name of a fine-tuned head")
    known = set(ids)
    for s in specs:
        if s.applies_when is not None and s.applies_when not in known:
            raise ValueError(f"{s.id} applies when the unknown output {s.applies_when} is positive")
    return specs


def discover_heads(with_weights: bool = True) -> list[Probe]:
    cfg = _read_json("config.json")
    return discover_probes(Path(MODEL_DIRECTORY) / cfg["ProbeDirectory"], cfg["FrozenEncoder"]["sha256"],
                           with_weights)


class CustomPredictionService(BasePredictionService):
    PRIMARY_HEAD = PRIMARY_HEAD
    probes: list[Probe] = []
    legacy = False   # True only while redrawing a stored result of a version <= 1.5.1 (no pattern calls)

    def load_model(self, config: Config):
        if CustomPredictionService.is_initialized:
            return
        cfg = _read_json("config.json")
        encoder = _read_json("encoder_config.json")
        CustomPredictionService.model_config = cfg
        # DeepECG_Docker's DINOv3 preprocessing: the encoder block plus the bank's real-world page fixes
        # (EXIF orientation, transparency on white), which leave the opaque, upright training pages unchanged.
        CustomPredictionService.preprocessing = {**encoder["preprocessing"], **dinov3_bank.PAGE_FIXES}
        heads = list(_read_json("class_mapping.json"))
        if heads != list(cfg["Checkpoints"]):
            raise ValueError("class_mapping.json and config.json name different heads")
        probes = discover_heads()
        model = SharedTrunkClassifiers(
            encoder["vision_config"], heads,
            shared_layers=cfg["SharedTrunk"]["shared_layers"],
            dropout=cfg["SharedTrunk"]["dropout_rate"],
            with_frozen_encoder=bool(probes),
        )
        frozen = None
        if probes:
            entry = cfg["FrozenEncoder"]
            frozen = load_state_dict(os.path.join(MODEL_DIRECTORY, entry["path"]), entry["state_dict_key"])
        model.load_heads({
            head: load_state_dict(os.path.join(MODEL_DIRECTORY, cfg["Checkpoints"][head]["path"]))
            for head in heads
        }, frozen)
        model.eval()
        model.to("cuda" if torch.cuda.is_available() else "cpu")
        CustomPredictionService.probes = probes
        CustomPredictionService._registry = head_registry(probes)
        CustomPredictionService.models["classifiers"] = model
        CustomPredictionService.is_initialized = True
        print(f"DeepECG-CLIP-DINOv3 loaded: {len(heads)} fine-tuned heads, {len(probes)} probe heads, "
              f"{len(CustomPredictionService._registry)} outputs. CUDA: {torch.cuda.is_available()}")

    def stop_model(self):
        CustomPredictionService.models.pop("classifiers", None)
        CustomPredictionService.probes = []
        CustomPredictionService.is_initialized = False
        if torch.cuda.is_available():
            torch.cuda.empty_cache()

    @classmethod
    def registry(cls) -> list[HeadSpec]:
        """The outputs; without a loaded model (render-report) the head metadata is read from disk."""
        if not hasattr(cls, "_registry"):
            cls._registry = head_registry(discover_heads(with_weights=False))
        return cls._registry

    # -- inputs ------------------------------------------------------------

    def _decode_dicoms(self, request: PredictRequest) -> list[pydicom.Dataset]:
        dicoms: list[pydicom.Dataset] = []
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

    def _select_page(self, dicoms: list[pydicom.Dataset]) -> Optional[EcgPage]:
        """The page of the best readable ECG object of the study (waveform, then PDF, then image;
        earliest acquisition first). One ECG is scored per request."""
        for kind, dicom in order_candidates(dicoms):
            try:
                return ecg_page(kind, dicom)
            except EcgInputError as e:
                print(f"skipped a {kind} object: {e}")
        return None

    def _selected_heads(self, request: PredictRequest) -> list[HeadSpec]:
        """All outputs, or those named in additionalMetadata.heads (output ids or head keys). An
        output that applies only when another is positive brings that output along."""
        registry = self.registry()
        wanted = (request.additionalMetadata or {}).get("heads")
        if wanted is None:
            return list(registry)
        if not isinstance(wanted, list) or not all(isinstance(w, str) for w in wanted):
            raise ValueError("additionalMetadata.heads must be a list of output ids or head keys")
        known = {s.id for s in registry} | {s.head for s in registry}
        unknown = sorted(set(wanted) - known)
        if unknown:
            raise ValueError(f"Unknown head(s): {', '.join(unknown)}")
        chosen = {s.id for s in registry if s.id in wanted or s.head in wanted}
        chosen |= {s.applies_when for s in registry if s.id in chosen and s.applies_when}
        return [s for s in registry if s.id in chosen]

    def _run_inference(self, dicoms: list[pydicom.Dataset], heads: list[HeadSpec]) -> Optional[tuple[dict, str]]:
        page = self._select_page(dicoms)
        if page is None:
            return None
        tensor = preprocess_ecg_image(page.image, CustomPredictionService.preprocessing)
        model = CustomPredictionService.models["classifiers"]
        device = next(model.parameters()).device
        probes = [p for p in CustomPredictionService.probes if any(h.head == p.key for h in heads)]
        with torch.no_grad():
            logits, features = model(tensor.unsqueeze(0).to(device), frozen_features=bool(probes))
            outputs = {head: value.detach().cpu() for head, value in logits.items()}
            for probe in probes:
                outputs[probe.key] = probe(features)
        return outputs, page.source

    # -- post-processing -------------------------------------------------------

    def _postprocess(self, outputs: dict[str, torch.Tensor]) -> dict[str, float]:
        """{output id: probability rounded to DECIMALS}: sigmoid of each fine-tuned logit; probe rows as
        computed. Flags, text and the report all read the rounded value the JSON stores, so a stored result
        holds everything needed to draw its report again. At 6 decimals a flag can differ from the unrounded
        rule only for a probability within 5e-7 of its cutoff; at 4 decimals (1.1.0) the HCM cutoff, 0.0027,
        sat 27 grid steps above 0 and every probability in [0.0027415, 0.00275) was reported negative."""
        result: dict[str, float] = {}
        probes = {p.key: p for p in CustomPredictionService.probes}
        for key, value in outputs.items():
            if key in probes:
                row = value.detach().reshape(-1)
                for output, probability in zip(probes[key].outputs, row.tolist()):
                    result[output] = round(float(probability), DECIMALS)
                continue
            logit = value.detach().float().reshape(-1)
            if logit.numel() != 1:
                raise ValueError(f"Expected one output for {key}, received {logit.numel()}")
            result[key] = round(float(torch.sigmoid(logit[0])), DECIMALS)
        return result

    @staticmethod
    def _cutoffs(spec: HeadSpec, source: str) -> Optional[Cutoffs]:
        return None if spec.calibration is None else spec.calibration[source]

    @classmethod
    def _threshold(cls, spec: HeadSpec, source: str) -> Optional[float]:
        """The output's positive cutoff for this input: its calibrated 'present' cutoff, else its own."""
        cutoffs = cls._cutoffs(spec, source)
        return spec.threshold if cutoffs is None else cutoffs.present

    def _positive(self, spec: HeadSpec, preds: dict[str, float], source: str = "waveform") -> Optional[bool]:
        if spec.applies_when and not self._positive(self._spec(spec.applies_when), preds, source):
            return None
        threshold = self._threshold(spec, source)
        if threshold is None:
            return None   # a probability-only output (DeepECG_Docker thresholds.json without cutoffs)
        return bool(preds[spec.id] >= threshold)

    def _call(self, spec: HeadSpec, preds: dict[str, float], source: str) -> Optional[str]:
        """present / possible / not called for a calibrated output; None otherwise."""
        cutoffs = self._cutoffs(spec, source)
        if cutoffs is None:
            return None
        value = preds[spec.id]
        if value >= cutoffs.present:
            return "present"
        return "possible" if cutoffs.possible is not None and value >= cutoffs.possible else "not called"

    @classmethod
    def _show_probability(cls, spec: HeadSpec, value: float, source: str = "waveform") -> str:
        """A probability as the report shows it: 3 decimals, or every stored decimal when the output's cutoff
        is below LOW_THRESHOLD (HCM: 0.0027), so a reader can see which side of the cutoff it lies."""
        cutoffs = cls._cutoffs(spec, source)
        lowest = (spec.threshold if cutoffs is None
                  else cutoffs.present if cutoffs.possible is None else cutoffs.possible)
        low = lowest is not None and lowest < LOW_THRESHOLD
        return f"{value:.{DECIMALS if low else 3}f}"

    @staticmethod
    def _show_cutoff(value: float) -> str:
        """A cutoff as the report shows it; a low one gets one decimal more than a probability, so a shown
        probability never equals a shown cutoff it lies below."""
        low = value < LOW_THRESHOLD
        return f"{value:.{DECIMALS + 1 if low else 4}f}"

    @classmethod
    def _show_threshold(cls, spec: HeadSpec, source: str = "waveform") -> str:
        return cls._show_cutoff(cls._threshold(spec, source))

    def _spec(self, head_id: str) -> HeadSpec:
        return next(s for s in self.registry() if s.id == head_id)

    def _head_entry(self, spec: HeadSpec, preds: dict[str, float], source: str) -> dict:
        applicable = spec.applies_when is None or bool(self._positive(self._spec(spec.applies_when), preds, source))
        cutoffs = self._cutoffs(spec, source)
        entry = {
            "id": spec.id,
            "head": spec.head,
            "label": spec.label,
            "description": spec.description,
            "task": spec.task,
            "kind": spec.kind,
            "probability": preds[spec.id],
            "threshold": self._threshold(spec, source),
            "positive": self._positive(spec, preds, source),
            "applicable": applicable,
            "applicableWhen": spec.applies_when,
            "called": self._call(spec, preds, source),
            "possibleThreshold": None if cutoffs is None else cutoffs.possible,
            "thresholdSet": None if cutoffs is None else cutoffs.set,
            "calibration": spec.calibration_status,
        }
        if self.legacy:
            for field in CALL_FIELDS:
                del entry[field]
        return entry

    def _format_predictions(self, preds: dict[str, float], source: str, heads: list[HeadSpec]) -> dict:
        return {
            "heads": [self._head_entry(spec, preds, source) for spec in heads],
            "input": {"source": source, "description": SOURCE_LABELS[source]["en"]},
            "notes": LEGACY_THRESHOLD_NOTE if self.legacy else THRESHOLD_NOTE,
        }

    def _diagnosis_text(self, preds: dict[str, float], source: str, heads: list[HeadSpec]) -> str:
        parts = []
        ids = {s.id for s in heads}
        if PRIMARY_HEAD in ids:
            aco = preds[PRIMARY_HEAD]
            positive = self._positive(self._spec(PRIMARY_HEAD), preds, source)
            parts.append(f"{'occlusion suspected' if positive else 'occlusion not suspected'} (ACO probability "
                         f"{aco:.3f}, threshold {self._spec(PRIMARY_HEAD).threshold:.4f})")
        others = [s for s in heads if s.id != PRIMARY_HEAD]
        flagged = [s for s in others if self._positive(s, preds, source)]
        if others:
            parts.append("other positive outputs: " + (", ".join(
                f"{s.label} ({self._show_probability(s, preds[s.id], source)})" for s in flagged) if flagged else "none")
                + f" of {len(others)}")
        possible = [s for s in others if self._call(s, preds, source) == "possible"]
        if possible:
            parts.append("possible: " + ", ".join(
                f"{s.label} ({self._show_probability(s, preds[s.id], source)})" for s in possible))
        return f"DeepECG-CLIP-DINOv3: {'; '.join(parts)}; input: {source} | research use only, not a clinical diagnosis"

    def _recommendations(self, preds: dict[str, float], source: str, heads: list[HeadSpec]) -> dict[str, object]:
        ids = {s.id for s in heads}
        if PRIMARY_HEAD in ids:
            aco = preds[PRIMARY_HEAD]
            if self._positive(self._spec(PRIMARY_HEAD), preds, source):
                en = (f"<strong>Acute coronary occlusion suspected (probability {aco:.3f}).</strong> "
                      "The model output is above the research threshold. Correlate with symptoms, "
                      "serial ECGs and troponin. Research use only: do not change management on the basis "
                      "of this output.")
                fr = (f"<strong>Occlusion coronarienne aiguë suspectée (probabilité {aco:.3f}).</strong> "
                      "La sortie du modèle dépasse le seuil de recherche. Corréler avec les symptômes, "
                      "les ECG sériés et la troponine. Usage en recherche seulement : ne pas modifier la prise "
                      "en charge sur la base de ce résultat.")
            else:
                en = (f"<strong>Acute coronary occlusion not suspected (probability {aco:.3f}).</strong> "
                      "The model output is below the research threshold. This does not exclude an acute "
                      "coronary syndrome or an occlusion; interpret the ECG clinically. Research use only.")
                fr = (f"<strong>Occlusion coronarienne aiguë non suspectée (probabilité {aco:.3f}).</strong> "
                      "La sortie du modèle est sous le seuil de recherche. Cela n'exclut pas un syndrome "
                      "coronarien aigu ni une occlusion ; interpréter l'ECG cliniquement. Usage en recherche "
                      "seulement.")
        else:
            en = ("Research outputs of the DeepECG-CLIP DINOv3 ECG model; see each output's probability "
                  "and threshold. Research use only.")
            fr = ("Sorties de recherche du modèle ECG DeepECG-CLIP DINOv3 ; voir la probabilité et le seuil "
                  "de chaque sortie. Usage en recherche seulement.")
        if source == "image":
            en += " The ECG was read from an image, not the original signal; reliability is lower."
            fr += " L'ECG a été lu à partir d'une image et non du signal original ; la fiabilité est moindre."
        return {"en": en, "fr": fr, "presentable": True}

    def _json_result(self, preds: dict[str, float], source: str, heads: list[HeadSpec]) -> dict:
        return {
            "diagnosis": self._diagnosis_text(preds, source, heads),
            "predictions": self._format_predictions(preds, source, heads),
            "modelRecommendations": self._recommendations(preds, source, heads),
        }

    # -- HTML report -------------------------------------------------------------

    @staticmethod
    def _escape(text: str) -> str:
        return (str(text).replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;")
                .replace('"', "&quot;"))

    def _render_html(self, preds: dict[str, float], source: str, heads: list[HeadSpec]) -> str:
        recs = self._recommendations(preds, source, heads)
        rows = []
        for spec in heads:
            positive = self._positive(spec, preds, source)
            call = self._call(spec, preds, source)
            cutoffs = self._cutoffs(spec, source)
            if call is not None:
                result = " / ".join(CALL_LABELS[call])
                css = {"present": "flag-pos", "possible": "flag-possible", "not called": "flag-neg"}[call]
            elif spec.calibration_status == "too few to calibrate":
                result = "Probability only (too few to calibrate) / Probabilité seulement (trop peu pour étalonner)"
                css = "flag-neg"
            elif positive is None and self._threshold(spec, source) is None:
                result = "Probability only / Probabilité seulement"
                css = "flag-neg"
            elif positive is None:
                result = "Not applicable / Sans objet"
                css = "flag-neg"
            else:
                result = "Positive / Positif" if positive else "Negative / Négatif"
                css = "flag-pos" if positive else "flag-neg"
            if cutoffs is not None:
                possible = "&mdash;" if cutoffs.possible is None else self._show_cutoff(cutoffs.possible)
                threshold = f"{self._show_cutoff(cutoffs.present)} / {possible}"
            elif self._threshold(spec, source) is None:
                threshold = "&mdash;"
            else:
                threshold = self._show_threshold(spec, source)
            rows.append(f'<tr><td>{self._escape(spec.label)}</td><td>{self._show_probability(spec, preds[spec.id], source)}</td>'
                        f'<td>{threshold}</td><td class="{css}">{result}</td></tr>')
        headline = ""
        if PRIMARY_HEAD in {s.id for s in heads}:
            positive = self._positive(self._spec(PRIMARY_HEAD), preds, source)
            status = ("Occlusion suspected / Occlusion suspectée" if positive
                      else "Occlusion not suspected / Occlusion non suspectée")
            headline = (f'<div class="score"><strong>{preds[PRIMARY_HEAD]:.3f}</strong>'
                        '<span lang="en">ACO probability (model output)</span>'
                        '<span class="translation" lang="fr">Probabilité d\'OCA (sortie du modèle)</span>'
                        f'<div class="{"flag-pos" if positive else "flag-neg"}">{status}</div></div>')
        source_en, source_fr = SOURCE_LABELS[source]["en"], SOURCE_LABELS[source]["fr"]
        table = "\n ".join(rows)
        return f"""<!DOCTYPE html>
<html><head><meta charset=\"utf-8\"><title>DeepECG-CLIP-DINOv3 Report</title>
<style>
 body{{font-family:Segoe UI,Arial,sans-serif;background:#f8f9fa;color:#23303f;padding:24px;}}
 .card{{max-width:900px;margin:0 auto;background:#fff;border-radius:12px;padding:28px;box-shadow:0 4px 12px rgba(0,0,0,.09);}}
 h1{{margin:0 0 6px;font-size:24px}} h2{{font-size:17px;margin:24px 0 8px}}
 .subtitle{{color:#687482;margin-bottom:18px}} .score{{background:#eef5ff;border-radius:8px;padding:18px;margin-bottom:16px}}
 .score strong{{font-size:40px;display:block}} table{{width:100%;border-collapse:collapse}}
 th,td{{padding:9px;border-bottom:1px solid #e3e7eb;text-align:left}} th{{background:#f4f6f8}}
 .flag-pos{{color:#b03a2e;font-weight:600}} .flag-neg{{color:#1e8449;font-weight:600}}
 .flag-possible{{color:#b9770e;font-weight:600}}
 .rec{{background:#eaf4ff;border-left:4px solid #3498db;padding:14px 18px;border-radius:6px;margin-top:20px}}
 .rec p{{margin:8px 0}} .translation{{display:block;color:#526171;font-size:.94em;margin-top:2px}}
 .warn{{background:#fff4e5;border-left:4px solid #e67e22;padding:14px 18px;border-radius:6px;margin-top:16px}}
 .warn p{{margin:8px 0}} .source{{color:#526171;font-size:.94em;margin-top:12px}}
</style></head><body><div class=\"card\">
 <h1>DeepECG-CLIP-DINOv3</h1>
 <div class=\"subtitle\"><span lang=\"en\">Research outputs from the 12-lead ECG</span>
 <span class=\"translation\" lang=\"fr\">Sorties de recherche dérivées de l'ECG 12 dérivations</span></div>
 {headline}
 <table><tr><th>Output / Sortie</th><th>Probability / Probabilité</th><th>Threshold / Seuil</th><th>Result / Résultat</th></tr>
 {table}</table>
 <div class=\"source\"><span lang=\"en\">Input: {source_en}</span><span class=\"translation\" lang=\"fr\">Entrée : {source_fr}</span></div>
 <div class=\"rec\"><h2>Research recommendation / Recommandation de recherche</h2>
 <p lang=\"en\">{recs["en"]}</p><p lang=\"fr\">{recs["fr"]}</p></div>
 <div class=\"warn\"><p lang=\"en\"><strong>Research use only — not for clinical decision-making.</strong>
 The probabilities are model outputs, not calibrated risks; thresholds are validation Youden points (F1-max
 points for the 77 ECG patterns; a possible band only for the patterns the threshold set lists). On the
 held-out Montreal Heart Institute ACS test set (9,021 ECGs, 589 occlusions) the ACO output reached an AUROC of
 0.92 with a sensitivity of 0.83 and a specificity of 0.87 at its threshold. No external validation and no
 calibration analysis yet. No regulatory clearance.</p>
 <p lang=\"fr\"><strong>Usage en recherche seulement — non destiné à la prise de décision clinique.</strong>
 Les probabilités sont des sorties du modèle et non des risques étalonnés ; les seuils sont des points de Youden de
 validation (points F1-max pour les 77 anomalies ECG ; zone « possible » seulement pour les anomalies listées). Sur l'ensemble de test SCA de l'Institut de Cardiologie de Montréal (9 021 ECG, 589 occlusions), la
 sortie OCA a obtenu une ASC de 0,92, une sensibilité de 0,83 et une spécificité de 0,87 à son seuil. Pas encore
 de validation externe ni d'analyse d'étalonnage. Aucune autorisation réglementaire.</p></div>
</div></body></html>"""

    # -- report of a stored result ---------------------------------------------

    @classmethod
    def report_html(cls, result) -> str:
        """The HTML report of a stored JSON-mode result, identical to what HTML-mode predict returns for the
        same prediction. No model, no weights, no GPU. Predict rounds every probability to DECIMALS before
        anything reads it, so the stored probabilities are the values the report was drawn from: the whole
        result is regenerated from them by the predict code and must equal the stored one, or ResultError is
        raised. Nothing stored is copied into the page.

        A result of a version <= 1.5.1 (head entries without ``called``) is regenerated by the rules of those
        versions: the 77 patterns probability only, the other outputs unchanged."""
        result = unwrap(result)
        if not result["predictions"]:
            if difference(NO_ECG_RESULT, result) is not None:
                fail("predictions", "is empty but the result is not the no-ECG answer")
            return NO_ECG_HTML
        service = cls()
        heads, preds, source = service._stored_inputs(result["predictions"])
        if service.legacy:
            heads = [dataclasses.replace(h, calibration=None, calibration_status=None) for h in heads]
        regenerated = JsonPredictionResponse(**service._json_result(preds, source, heads)).model_dump()
        where = difference(regenerated, result)
        if where is not None:
            fail(where, "is not what this model writes for these predictions")
        return service._render_html(preds, source, heads)

    def _stored_inputs(self, predictions: dict) -> tuple[list[HeadSpec], dict[str, float], str]:
        source = member(member(predictions, "input", "predictions"), "source", "predictions.input")
        if source not in SOURCE_LABELS:
            fail("predictions.input.source", "is not an input this model reads")
        entries = member(predictions, "heads", "predictions")
        if not isinstance(entries, list) or not entries:
            fail("predictions.heads", "must be a non-empty list")
        by_id = {s.id: s for s in self.registry()}
        stored: dict[str, float] = {}
        self.legacy = all(isinstance(e, dict) and "called" not in e for e in entries)
        for k, entry in enumerate(entries):
            head_id = member(entry, "id", f"predictions.heads[{k}]")
            if head_id not in by_id or head_id in stored:
                fail(f"predictions.heads[{k}].id", "is not a head of this model, or is repeated")
            stored[head_id] = number(member(entry, "probability", f"predictions.heads[{k}]"),
                                     f"predictions.heads[{k}].probability", 0.0, 1.0, DECIMALS)
        heads = [s for s in self.registry() if s.id in stored]
        if [s.id for s in heads] != list(stored):
            fail("predictions.heads", "are not in the order this model writes them")
        return heads, stored, source

    # -- handlers ------------------------------------------------------------------

    async def _handle_json_output(self, request: PredictRequest):
        heads = self._selected_heads(request)
        outputs = self._run_inference(self._decode_dicoms(request), heads)
        if outputs is None:
            return json.loads(json.dumps(NO_ECG_RESULT))
        raw, source = outputs
        return self._json_result(self._postprocess(raw), source, heads)

    async def _handle_html_output(self, request: PredictRequest):
        heads = self._selected_heads(request)
        outputs = self._run_inference(self._decode_dicoms(request), heads)
        if outputs is None:
            html = NO_ECG_HTML
        else:
            raw, source = outputs
            html = self._render_html(self._postprocess(raw), source, heads)
        return {"htmlBase64": base64.b64encode(html.encode("utf-8")).decode("utf-8")}
